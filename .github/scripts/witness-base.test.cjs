const { test } = require('node:test');
const assert = require('node:assert/strict');
const { witnessBase } = require('./witness-base.cjs');

const repo = { owner: 'zeropsio', repo: 'zcp' };
const [B, A, P, Q] = ['b', 'a', 'p', 'q'].map(c => c.repeat(40));
const release = 'r'.repeat(40);
const witness = conclusion => ({ name: 'witness', steps: [{ name: 'Witness lines', conclusion }] });
const runOf = (id, sha, extra = {}) => ({ id, head_sha: sha, head_branch: 'main', event: 'push',
  head_repository: { full_name: 'zeropsio/zcp' }, status: 'completed', conclusion: 'success', ...extra });

function api({ runs = [], jobs = {}, error }) {
  const reads = [];
  const github = { rest: { actions: { listWorkflowRuns: 'runs', listJobsForWorkflowRun: 'jobs' } },
    paginate: async (method, params) => {
      if (error) throw new Error(error);
      reads.push(method);
      if (method === 'runs') {
        assert.equal(params.workflow_id, 'ci.yml');
        return runs.filter(run => run.head_sha === params.head_sha);
      }
      assert.equal(params.filter, 'all', 'every attempt of a run counts');
      return jobs[params.run_id] ?? [];
    } };
  return { github, reads };
}

async function base(options, ancestors = [A, P, Q]) {
  const warnings = [];
  const { github, reads } = api(options);
  const sha = await witnessBase(github, repo, { ancestors, fallback: release, branch: 'main',
    warn: line => warnings.push(line) });
  return { sha, warnings, reads };
}

test('B does not prove A: a push cancelled before its witness check stays in the next range', async () => {
  const result = await base({
    runs: [runOf(1, A, { conclusion: 'cancelled' }), runOf(2, P)],
    jobs: { 1: [{ name: 'witness', steps: [] }], 2: [witness('success')] },
  });
  assert.equal(result.sha, P);
});

for (const conclusion of ['failure', 'skipped', 'cancelled']) {
  test(`A commit whose witness check ended ${conclusion} stays in the next range`, async () => {
    const result = await base({ runs: [runOf(1, A, { conclusion: 'failure' }), runOf(2, P)],
      jobs: { 1: [witness(conclusion)], 2: [witness('success')] } });
    assert.equal(result.sha, P);
  });
}

test('A witness check that passed before its run was cancelled proves its range', async () => {
  const result = await base({ runs: [runOf(1, A, { conclusion: 'cancelled' })], jobs: { 1: [witness('success')] } });
  assert.equal(result.sha, A);
  assert.deepEqual(result.reads, ['runs', 'jobs'], 'the walk stops at the first proven ancestor');
});

test('The lint job\'s witness step of runs before the witness job counts as proof', async () => {
  const result = await base({ runs: [runOf(1, A)],
    jobs: { 1: [{ name: 'lint', steps: [{ name: 'Witness lines', conclusion: 'success' }] }] } });
  assert.equal(result.sha, A);
});

for (const [scenario, run] of Object.entries({
  'a pull request': runOf(1, A, { event: 'pull_request' }),
  'another branch': runOf(1, A, { head_branch: 'f/other' }),
  'a fork': runOf(1, A, { head_repository: { full_name: 'fork/zcp' } }),
})) {
  test(`A witness that passed in ${scenario} proves no main range`, async () => {
    const result = await base({ runs: [run, runOf(2, P)], jobs: { 1: [witness('success')], 2: [witness('success')] } });
    assert.equal(result.sha, P);
  });
}

test('No proven ancestor since the last release widens the range to that release', async () => {
  const result = await base({ runs: [runOf(1, A, { conclusion: 'cancelled' })], jobs: { 1: [] } });
  assert.deepEqual([result.sha, result.warnings], [release, []]);
});

test('A parent that is the last release itself makes the range start there', async () => {
  assert.equal((await base({}, [])).sha, release);
});

test('An unreadable API widens the range to the last release and does not fail the run', async () => {
  const result = await base({ error: 'HTTP 502' });
  assert.equal(result.sha, release);
  assert.match(result.warnings[0], /widened to the last release .*HTTP 502/);
});
