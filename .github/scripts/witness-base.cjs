// The witness range of a push starts at the newest first-parent ancestor proven by a witness
// check that passed in the dedicated witness job of a CI run of the same branch, or by a
// release that succeeded on it; never at the event's before-SHA: a newer push cancels an older
// run, and a commit whose check was cancelled, skipped or red stays inside the next range until
// a later run proves it. The tips earlier pushes ended on inside the range come back as pushes:
// a case one of them held needs a drop decision although neither end holds it.
// A commit whose runs cannot be read counts as an unproven push: it may be one, and the walk goes on.
const WITNESS_JOB = 'witness';
const WITNESS_STEP = 'Witness lines';

const own = (run, repo) => run.head_repository?.full_name === `${repo.owner}/${repo.repo}`;

// pushRuns lists the CI runs a push or dispatch of this branch started for sha.
async function pushRuns(github, repo, sha, branch) {
  const runs = await github.paginate(github.rest.actions.listWorkflowRuns, {
    ...repo, workflow_id: 'ci.yml', head_sha: sha, per_page: 100,
  });
  return runs.filter(run => run.head_sha === sha && run.head_branch === branch &&
    ['push', 'workflow_dispatch'].includes(run.event) && own(run, repo));
}

// pushTips lists the commits the branch's newest pushes started from and ended on: a push can lack a
// run in the listing. 300 pushes reach past the 200 commits of the walk.
async function pushTips(github, repo, branch) {
  let read = 0;
  const pushes = await github.paginate('GET /repos/{owner}/{repo}/activity', {
    ...repo, ref: `refs/heads/${branch}`, per_page: 100,
  }, (response, done) => {
    read += response.data.length;
    if (read >= 300) done();
    return response.data;
  });
  return new Set(pushes.flatMap(push => [push.before, push.after]));
}

async function witnessPassed(github, repo, run) {
  const jobs = await github.paginate(github.rest.actions.listJobsForWorkflowRun, {
    ...repo, run_id: run.id, filter: 'all', per_page: 100,
  });
  return jobs.some(job => job.name === WITNESS_JOB &&
    job.steps?.some(step => step.name === WITNESS_STEP && step.conclusion === 'success'));
}

// A release succeeds only on a commit whose range a witness check proved.
async function released(github, repo, sha) {
  const runs = await github.paginate(github.rest.actions.listWorkflowRuns, {
    ...repo, workflow_id: 'release.yml', head_sha: sha, event: 'push', status: 'success', per_page: 100,
  });
  return runs.some(run => run.head_sha === sha && run.conclusion === 'success' && own(run, repo));
}

// ancestors: first-parent commits newest first from HEAD's parent, the oldest one the bound of
// the walk; tags: the commits release tags point at.
async function witnessRange(github, repo, { ancestors, tags, branch, warn }) {
  const pushes = [];
  const tagged = new Set(tags);
  const walked = ancestors.slice(0, -1);
  let tips;
  try {
    tips = await pushTips(github, repo, branch);
  } catch (error) {
    warn(`Every commit of the witness range counts as a push, because the pushes of ${branch} cannot be read; if the check asks for a trailer nobody owes, re-run this job: ${error.message}`);
  }
  for (const sha of walked) {
    let push = true;
    try {
      if (tagged.has(sha) && await released(github, repo, sha)) return { base: sha, pushes };
      const runs = await pushRuns(github, repo, sha, branch);
      push = !tips || tips.has(sha) || runs.length > 0;
      for (const run of runs) {
        if (await witnessPassed(github, repo, run)) return { base: sha, pushes };
      }
    } catch (error) {
      warn(`${sha} stays in the witness range as a push, because its runs cannot be read: ${error.message}`);
    }
    if (push) pushes.push(sha);
  }
  warn(`No proven commit among the last ${walked.length}: the witness range starts at ${ancestors.at(-1)}`);
  return { base: ancestors.at(-1), pushes };
}

module.exports = { witnessRange };
