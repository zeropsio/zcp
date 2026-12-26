// A release requires the green Tests run (tests.yml) of the commit it tags. Every push to main
// keeps its own Tests run (its concurrency group is the commit's), so the commit's run exists: the
// release waits for it, bounded, and refuses any other verdict, naming the run. Each poll reads
// the commit's whole set of runs again, and one green run among them is enough: a red dispatch
// beside a green push run does not refuse. The verdict is read from each run's own fields, never
// from the listing's status filter, which can lag.
// The run must have tested the corpus that the release embeds: CI and Tests each pull their own.
const { CORPUS } = require('./select-corpus.cjs');

const POLL_MS = 15000;
const WAIT_MS = 20 * 60 * 1000; // a Tests run's shards time out at 15 minutes

function isMainTestsRun(run, repo, sha) {
  return run.head_sha === sha && ['push', 'workflow_dispatch'].includes(run.event) &&
    run.head_branch === 'main' && run.head_repository?.full_name === `${repo.owner}/${repo.repo}`;
}

// testedDigest reads the corpus digest of the last preparation up to the run's attempt: a re-run of
// failed jobs alone tests the archive of an earlier attempt.
async function testedDigest(github, repo, run) {
  const artifacts = await github.paginate(github.rest.actions.listWorkflowRunArtifacts, {
    ...repo, run_id: run.id, per_page: 100,
  });
  const corpora = artifacts.map(item => CORPUS.exec(item.name))
    .filter(match => match && match[1] === run.head_sha && match[2] === String(run.id) &&
      Number(match[3]) <= (run.run_attempt ?? 1));
  return corpora.sort((a, b) => b[3] - a[3])[0]?.[4];
}

// requireTests resolves the green run that tested the corpus with this digest, or throws the
// refusal: no run, a run still unfinished at the bound, or no such green run among the ended ones.
async function requireTests(github, repo, sha, digest, { wait = ms => new Promise(resolve => setTimeout(resolve, ms)),
  now = () => Date.now(), bound = WAIT_MS } = {}) {
  const deadline = now() + bound;
  for (;;) {
    const runs = (await github.paginate(github.rest.actions.listWorkflowRuns, {
      ...repo, workflow_id: 'tests.yml', head_sha: sha, per_page: 100,
    })).filter(item => isMainTestsRun(item, repo, sha));
    const green = runs.filter(item => item.status === 'completed' && item.conclusion === 'success');
    for (const run of green) {
      if (await testedDigest(github, repo, run) === digest) return run;
    }
    const going = runs.find(item => item.status !== 'completed');
    if (!going && green.length) {
      throw new Error(`Tests of ${sha} did not test the knowledge corpus ${digest} of this release: ` +
        `${green[0].html_url}. Release a newer commit of main, or re-run all jobs of these Tests and then of this release`);
    }
    if (!going && runs.length) throw new Error(`Tests of ${sha} ended ${runs[0].conclusion}: ${runs[0].html_url}`);
    if (now() >= deadline) {
      throw new Error(going
        ? `Tests of ${sha} still run after ${bound / 60000} minutes: ${going.html_url}`
        : `No Tests run of ${sha} on main within ${bound / 60000} minutes`);
    }
    await wait(POLL_MS);
  }
}

module.exports = { requireTests };
