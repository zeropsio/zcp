// The witness range of a push starts at the newest first-parent ancestor whose witness check
// passed in a CI run of the same branch, never at the event's before-SHA: a newer push cancels
// an older run, and a commit whose check was cancelled, skipped or red stays inside the next
// range until a later run proves it. A failed or unreadable lookup widens the range to the
// last release, never shrinks it.
const WITNESS_STEP = 'Witness lines';

async function passedWitness(github, repo, sha, branch) {
  const runs = await github.paginate(github.rest.actions.listWorkflowRuns, {
    ...repo, workflow_id: 'ci.yml', head_sha: sha, per_page: 100,
  });
  for (const run of runs) {
    if (run.head_sha !== sha || run.head_branch !== branch || !['push', 'workflow_dispatch'].includes(run.event) ||
      run.head_repository?.full_name !== `${repo.owner}/${repo.repo}`) continue;
    const jobs = await github.paginate(github.rest.actions.listJobsForWorkflowRun, {
      ...repo, run_id: run.id, filter: 'all', per_page: 100,
    });
    if (jobs.some(job => job.steps?.some(step => step.name === WITNESS_STEP && step.conclusion === 'success'))) return true;
  }
  return false;
}

// ancestors: first-parent commits newest first, from HEAD's parent down to (not including) the
// last release; fallback: that release's commit.
async function witnessBase(github, repo, { ancestors, fallback, branch, warn }) {
  try {
    for (const sha of ancestors) {
      if (await passedWitness(github, repo, sha, branch)) return sha;
    }
  } catch (error) {
    warn(`Witness range widened to the last release ${fallback}: ${error.message}`);
  }
  return fallback;
}

module.exports = { witnessBase };
