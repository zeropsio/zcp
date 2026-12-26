const { test } = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');

// The release's real github-script step, run on finite API answers.
const workflow = readFileSync(join(__dirname, '../workflows/release.yml'), 'utf8');
const digest = 'b'.repeat(64);
const script = workflow.split('Require green Tests of this commit\n        uses: actions/github-script@v7')[1]
  .split('          script: |\n')[1].split('\n\n')[0].split('\n').map(line => line.slice(12)).join('\n');
const step = new (Object.getPrototypeOf(async function () {}).constructor)('github', 'context', 'core', 'process', 'require', script);

const sha = 'a'.repeat(40);
const repo = { owner: 'zeropsio', repo: 'zcp' };
const run = (id, status, conclusion, more = {}) => ({ id, status, conclusion, head_sha: sha, head_branch: 'main',
  event: 'push', head_repository: { full_name: 'zeropsio/zcp' }, html_url: `https://github.com/zeropsio/zcp/actions/runs/${id}`, ...more });

const corpus = (id, attempt, tested) => ({ name: `knowledge-v1-${sha}-${id}-${attempt}-${tested}` });

// listed: what each listing answers in turn (the last repeats); corpora: a run's archives, by run id.
async function release({ listed, corpora = {} }) {
  const lists = [...listed];
  const infos = [];
  let clock = 0;
  const github = {
    rest: { actions: { listWorkflowRuns: 'runs', listWorkflowRunArtifacts: 'artifacts' } },
    paginate: async (method, params) => {
      if (method === 'artifacts') return corpora[params.run_id] ?? [corpus(params.run_id, 1, digest)];
      assert.equal(params.workflow_id, 'tests.yml');
      assert.equal(params.head_sha, sha);
      return lists.length > 1 ? lists.shift() : lists[0];
    },
  };
  const { requireTests } = require('./tests-proof.cjs');
  const req = (name) => name === './.github/scripts/tests-proof.cjs'
    ? { requireTests: (g, r, s, d) => requireTests(g, r, s, d, { wait: async ms => { clock += ms; }, now: () => clock }) }
    : require(name);
  await step(github, { repo, sha }, { info: line => infos.push(line) }, { env: { CORPUS_DIGEST: digest } }, req);
  return infos;
}

test('a green Tests run of the commit lets the release go on', async () => {
  const infos = await release({ listed: [[run(7, 'completed', 'success')]] });
  assert.match(infos[0], /are green on the corpus b+: .*runs\/7/);
});

test('green Tests of another corpus, or of none, refuse the release and name the run', async () => {
  for (const archives of [[corpus(16, 1, 'c'.repeat(64))], []]) {
    await assert.rejects(release({ listed: [[run(16, 'completed', 'success')]], corpora: { 16: archives } }),
      /did not test the knowledge corpus b+ of this release: .*runs\/16/);
  }
});

test('An attempt started after the green one was read does not change its corpus', async () => {
  await release({ listed: [[run(18, 'completed', 'success', { run_attempt: 1 })]],
    corpora: { 18: [corpus(18, 1, digest), corpus(18, 2, 'c'.repeat(64))] } });
});

test('Tests whose failed jobs were re-run count with the corpus of the attempt that prepared it', async () => {
  const listed = [[run(17, 'completed', 'success', { run_attempt: 2 })]];
  await release({ listed });
  await assert.rejects(release({ listed, corpora: { 17: [corpus(17, 1, digest), corpus(17, 2, 'c'.repeat(64))] } }),
    /did not test the knowledge corpus/);
});

test('a red Tests run of the commit refuses the release and names the run', async () => {
  await assert.rejects(release({ listed: [[run(8, 'completed', 'failure')]] }),
    { message: `Tests of ${sha} ended failure: https://github.com/zeropsio/zcp/actions/runs/8` });
});

test('a running Tests run is waited for and its verdict decides', async () => {
  await release({ listed: [[run(9, 'in_progress', null)], [run(9, 'in_progress', null)], [run(9, 'completed', 'success')]] });
  await assert.rejects(release({ listed: [[run(9, 'queued', null)], [run(9, 'completed', 'cancelled')]] }), /ended cancelled/);
});

test('a dispatch that fails beside the push run that passes lets the release go on', async () => {
  const dispatch = (status, conclusion) => run(14, status, conclusion, { event: 'workflow_dispatch' });
  await release({ listed: [[dispatch('in_progress', null), run(15, 'in_progress', null)],
    [dispatch('completed', 'failure'), run(15, 'in_progress', null)], [dispatch('completed', 'failure'), run(15, 'completed', 'success')]] });
});

test('a run past the bound, or no run of the commit on main, refuses the release', async () => {
  await assert.rejects(release({ listed: [[run(10, 'in_progress', null)]] }), /still run after 20 minutes: .*runs\/10/);
  const branch = run(11, 'completed', 'success', { head_branch: 'f/x', event: 'workflow_dispatch' });
  await assert.rejects(release({ listed: [[branch]] }), /No Tests run of a+ on main within 20 minutes/);
});

test('a green rerun beside an older red attempt lets the release go on', async () => {
  await release({ listed: [[run(12, 'completed', 'failure'), run(13, 'completed', 'success')]] });
});
