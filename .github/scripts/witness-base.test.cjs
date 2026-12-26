const { test } = require('node:test');
const assert = require('node:assert/strict');
const { witnessRange } = require('./witness-base.cjs');

const repo = { owner: 'zeropsio', repo: 'zcp' };
const [A, P, Q, R, bound] = ['a', 'p', 'q', 'r', 'z'].map(c => c.repeat(40));
const witness = conclusion => ({ name: 'witness', steps: [{ name: 'Witness lines', conclusion }] });
const runOf = (id, sha, extra = {}) => ({ id, head_sha: sha, head_branch: 'main', event: 'push',
  head_repository: { full_name: 'zeropsio/zcp' }, status: 'completed', conclusion: 'success', ...extra });
const releaseOf = (sha, conclusion) => ({ id: 0, head_sha: sha, head_branch: 'v1.0.0', event: 'push',
  head_repository: { full_name: 'zeropsio/zcp' }, status: 'completed', conclusion });

// unreadable: the commits whose CI runs cannot be listed; a run whose jobs are an Error answers it.
// activity: the branch's pushes as [before, after], or the Error their listing answers.
function api({ runs = [], releases = [], jobs = {}, unreadable = [], activity = [], error }) {
  const reads = [];
  const github = { rest: { actions: { listWorkflowRuns: 'runs', listJobsForWorkflowRun: 'jobs' } },
    paginate: async (method, params) => {
      if (method === 'GET /repos/{owner}/{repo}/activity') {
        assert.equal(params.ref, 'refs/heads/main');
        if (error || activity instanceof Error) throw new Error((error ?? activity).message);
        return activity.map(([before, after]) => ({ before, after }));
      }
      if (error && reads.length >= (error.after ?? 0)) throw new Error(error.message);
      reads.push(method === 'runs' ? params.workflow_id : method);
      if (method === 'runs' && params.workflow_id === 'release.yml') {
        assert.equal(params.status, 'success');
        return releases.filter(run => run.head_sha === params.head_sha && run.conclusion === 'success');
      }
      if (method === 'runs') {
        assert.equal(params.workflow_id, 'ci.yml');
        if (unreadable.includes(params.head_sha)) throw new Error('HTTP 502');
        return runs.filter(run => run.head_sha === params.head_sha);
      }
      assert.equal(params.filter, 'all', 'every attempt of a run counts');
      if (jobs[params.run_id] instanceof Error) throw jobs[params.run_id];
      return jobs[params.run_id] ?? [];
    } };
  return { github, reads };
}

async function range(options, { ancestors = [A, P, Q, bound], tags = [] } = {}) {
  const warnings = [];
  const { github, reads } = api(options);
  const result = await witnessRange(github, repo, { ancestors, tags, branch: 'main', warn: line => warnings.push(line) });
  return { ...result, warnings, reads };
}

test('B does not prove A: a push cancelled before its witness check stays in the next range', async () => {
  const result = await range({
    runs: [runOf(1, A, { conclusion: 'cancelled' }), runOf(2, P)],
    jobs: { 1: [{ name: 'witness', steps: [] }], 2: [witness('success')] },
  });
  assert.deepEqual([result.base, result.pushes], [P, [A]], 'A is inside the range and its push tip a via');
});

for (const conclusion of ['failure', 'skipped', 'cancelled']) {
  test(`A commit whose witness check ended ${conclusion} stays in the next range`, async () => {
    const result = await range({ runs: [runOf(1, A, { conclusion: 'failure' }), runOf(2, P)],
      jobs: { 1: [witness(conclusion)], 2: [witness('success')] } });
    assert.deepEqual([result.base, result.pushes], [P, [A]]);
  });
}

test('A witness check that passed before its run was cancelled proves its range', async () => {
  const result = await range({ runs: [runOf(1, A, { conclusion: 'cancelled' })], jobs: { 1: [witness('success')] } });
  assert.deepEqual([result.base, result.pushes], [A, []]);
  assert.deepEqual(result.reads, ['ci.yml', 'jobs'], 'the walk stops at the first proven ancestor');
});

test('A push whose CI run is missing from the listing is still a push of the range', async () => {
  for (const activity of [[[P, A]], [[A, 'b'.repeat(40)]]]) {
    const result = await range({ runs: [runOf(2, P)], jobs: { 2: [witness('success')] }, activity });
    assert.deepEqual([result.base, result.pushes], [P, [A]]);
  }
});

test('Pushes that cannot be listed leave no commit of the range out', async () => {
  const result = await range({ runs: [runOf(2, P)], jobs: { 2: [witness('success')] }, activity: new Error('HTTP 502') });
  assert.deepEqual([result.base, result.pushes], [P, [A]]);
  assert.match(result.warnings[0], /pushes of main cannot be read.*HTTP 502/);
});

test('A commit inside a push, not its tip, is no via', async () => {
  const result = await range({ runs: [runOf(2, P)], jobs: { 2: [witness('success')] } });
  assert.deepEqual([result.base, result.pushes], [P, []]);
});

test('A cancelled push followed by a green run without the witness job stays in the range', async () => {
  const result = await range({
    runs: [runOf(1, A), runOf(2, P, { conclusion: 'cancelled' })],
    jobs: { 1: [{ name: 'lint', steps: [{ name: 'Witness lines', conclusion: 'success' }] }], 2: [] },
  });
  assert.deepEqual([result.base, result.pushes], [bound, [A, P]]);
  assert.match(result.warnings[0], /No proven commit among the last 3/);
});

for (const [scenario, run] of Object.entries({
  'a pull request': runOf(1, A, { event: 'pull_request' }),
  'another branch': runOf(1, A, { head_branch: 'f/other' }),
  'a fork': runOf(1, A, { head_repository: { full_name: 'fork/zcp' } }),
})) {
  test(`A witness that passed in ${scenario} proves no main range`, async () => {
    const result = await range({ runs: [run, runOf(2, P)], jobs: { 1: [witness('success')], 2: [witness('success')] } });
    assert.deepEqual([result.base, result.pushes], [P, []]);
  });
}

test('A tagged commit whose release succeeded proves its range', async () => {
  const result = await range({ releases: [releaseOf(P, 'success')] }, { tags: [P] });
  assert.equal(result.base, P);
});

test('A tagged parent whose witness and release failed stays in the range', async () => {
  const result = await range({
    runs: [runOf(1, A, { conclusion: 'failure' }), runOf(2, Q)],
    releases: [releaseOf(A, 'failure')],
    jobs: { 1: [witness('failure')], 2: [witness('success')] },
  }, { tags: [A] });
  assert.deepEqual([result.base, result.pushes], [Q, [A]]);
});

test('A parent with no history before it is the base', async () => {
  const result = await range({}, { ancestors: [P] });
  assert.deepEqual([result.base, result.pushes], [P, []]);
});

test('A cancelled push whose jobs cannot be read stays a push of the range', async () => {
  const result = await range({ runs: [runOf(1, A, { conclusion: 'cancelled' }), runOf(2, P)],
    jobs: { 1: new Error('HTTP 502'), 2: [witness('success')] } });
  assert.deepEqual([result.base, result.pushes], [P, [A]]);
  assert.match(result.warnings[0], /a+.*HTTP 502/);
});

test('A commit whose runs cannot be listed counts as a push, and the walk goes on', async () => {
  const result = await range({ runs: [runOf(1, A, { conclusion: 'cancelled' }), runOf(2, P)],
    unreadable: [A], jobs: { 2: [witness('success')] } });
  assert.deepEqual([result.base, result.pushes], [P, [A]]);
});

test('An unreadable API widens the range to the bound of the walk, every commit a push, and does not fail the run', async () => {
  const result = await range({ error: { message: 'HTTP 502' } }, { tags: [Q] });
  assert.deepEqual([result.base, result.pushes], [bound, [A, P, Q]], 'an unconfirmed tag proves nothing');
});

test('A tagged parent whose release lookup fails stays in the range as a push', async () => {
  const result = await range({ error: { message: 'HTTP 502', after: 3 }, runs: [runOf(1, A)], jobs: { 1: [] } },
    { ancestors: [A, P, Q, R, bound], tags: [A, P] });
  assert.deepEqual([result.base, result.pushes], [bound, [A, P, Q, R]]);
});
