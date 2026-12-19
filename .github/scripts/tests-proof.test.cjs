const { test } = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');

// The release's real github-script step, run on finite API answers.
const workflow = readFileSync(join(__dirname, '../workflows/release.yml'), 'utf8');
const script = workflow.split('Require green Tests of this commit\n        uses: actions/github-script@v7')[1]
  .split('          script: |\n')[1].split('\n\n')[0].split('\n').map(line => line.slice(12)).join('\n');
const step = new (Object.getPrototypeOf(async function () {}).constructor)('github', 'context', 'core', 'require', script);

const sha = 'a'.repeat(40);
const repo = { owner: 'zeropsio', repo: 'zcp' };
const run = (id, status, conclusion, more = {}) => ({ id, status, conclusion, head_sha: sha, head_branch: 'main',
  event: 'push', head_repository: { full_name: 'zeropsio/zcp' }, html_url: `https://github.com/zeropsio/zcp/actions/runs/${id}`, ...more });

// listed: what each listing answers in turn (the last repeats).
async function release({ listed }) {
  const lists = [...listed];
  const infos = [];
  let clock = 0;
  const github = {
    rest: { actions: { listWorkflowRuns: 'runs' } },
    paginate: async (method, params) => {
      assert.equal(method, 'runs');
      assert.equal(params.workflow_id, 'tests.yml');
      assert.equal(params.head_sha, sha);
      return lists.length > 1 ? lists.shift() : lists[0];
    },
  };
  const { requireTests } = require('./tests-proof.cjs');
  const req = (name) => name === './.github/scripts/tests-proof.cjs'
    ? { requireTests: (g, r, s) => requireTests(g, r, s, { wait: async ms => { clock += ms; }, now: () => clock }) }
    : require(name);
  await step(github, { repo, sha }, { info: line => infos.push(line) }, req);
  return infos;
}

test('a green Tests run of the commit lets the release go on', async () => {
  const infos = await release({ listed: [[run(7, 'completed', 'success')]] });
  assert.match(infos[0], /are green: .*runs\/7/);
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
