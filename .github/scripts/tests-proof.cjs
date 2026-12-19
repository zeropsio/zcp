// A release requires the green Tests run (tests.yml) of the commit it tags. Every push to main
// keeps its own Tests run (its concurrency group is the commit's), so the commit's run exists: the
// release waits for it, bounded, and refuses any other verdict, naming the run. Each poll reads
// the commit's whole set of runs again, and one green run among them is enough: a red dispatch
// beside a green push run does not refuse. The verdict is read from each run's own fields, never
// from the listing's status filter, which can lag.
const POLL_MS = 15000;
const WAIT_MS = 20 * 60 * 1000; // a Tests run's shards time out at 15 minutes

function isMainTestsRun(run, repo, sha) {
  return run.head_sha === sha && ['push', 'workflow_dispatch'].includes(run.event) &&
    run.head_branch === 'main' && run.head_repository?.full_name === `${repo.owner}/${repo.repo}`;
}

// requireTests resolves the green run, or throws the refusal: no run, a run still unfinished at
// the bound, or every run ended other than green.
async function requireTests(github, repo, sha, { wait = ms => new Promise(resolve => setTimeout(resolve, ms)),
  now = () => Date.now(), bound = WAIT_MS } = {}) {
  const deadline = now() + bound;
  for (;;) {
    const runs = (await github.paginate(github.rest.actions.listWorkflowRuns, {
      ...repo, workflow_id: 'tests.yml', head_sha: sha, per_page: 100,
    })).filter(item => isMainTestsRun(item, repo, sha));
    const green = runs.find(item => item.status === 'completed' && item.conclusion === 'success');
    if (green) return green;
    const going = runs.find(item => item.status !== 'completed');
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
