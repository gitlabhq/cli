// Run with: node --test scripts/commit-lint/lint.test.mjs
// Expected results were verified against the former commitlint setup, except that the "!" breaking-change
// marker is now accepted.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { createServer } from 'node:http';
import { copyFileSync, mkdirSync, mkdtempSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { lintMessage, lintCi } from './lint.mjs';

const summary = (msg) => lintMessage(msg).map((p) => `${p.level}:${p.rule}`).sort();
const long = 'x'.repeat(101);

const cases = [
  ['feat: add thing', []],
  ['fix(cli): bug', []],
  ['chore(deps): bump', []],
  ['feat(Any Scope/x): y', []],
  ['Feat: x', ['error:type-case', 'error:type-enum']],
  ['foo: x', ['error:type-enum']],
  ['feat: x.', ['error:subject-full-stop']],
  ['feat:', ['error:subject-empty', 'error:type-empty']],
  ['feat!: breaking', []],
  ['feat(cli)!: breaking', []],
  ['foo!: x', ['error:type-enum']],
  ['feat!!: x', ['error:subject-empty', 'error:type-empty']],
  ['feat(cli)! : x', ['error:subject-empty', 'error:type-empty']],
  ['feat!:', ['error:subject-empty', 'error:type-empty']],
  ['just text', ['error:subject-empty', 'error:type-empty']],
  ['feat: x ', ['error:header-trim']],
  [`feat: ${'a'.repeat(95)}`, ['error:header-max-length']],
  [`feat: ${'a'.repeat(94)}`, []],
  ['feat: x\nbody', ['error:body-leading-blank']],
  ['feat: x\n\nbody', []],
  ['feat: x\n\n \nbody', []], // whitespace-only lines: only the line after the header must be empty
  ['feat: x\n \n\nbody', ['error:body-leading-blank']],
  ['feat: x\n \n\nCloses #1', ['error:body-leading-blank']],
  ['feat: x\n\r', []],
  ['feat: x\n\nbody\nCloses #1', ['error:footer-leading-blank']],
  ['feat: x\n\nbody\n\nCloses #1', []],
  ['feat: x\nCloses #1', ['error:footer-leading-blank']],
  ['feat: x\n\nBREAKING CHANGE: y', []],
  ['feat: x\n\nbody\nRelated to #5 here', []], // not a footer token
  [`feat: x\n\n${long}`, ['warning:body-max-line-length']],
  [`feat: x\n\n${long}\n${long}`, ['warning:body-max-line-length']], // one problem per rule, not per line
  [`feat: x\n\nbody\n\nCloses #1\n${long}\n${long}`, ['error:footer-max-line-length']],
  [`feat: x\n\nsee https://e.com/${long}`, []], // URLs are exempt
  [`feat: x\n\nbody\n\nCloses #1\n${long}`, ['error:footer-max-line-length']],
  ['Revert "feat: x"', []],
  ['fixup! whatever', []],
  ['squash! whatever', []],
  ['Merge branch main', []],
  ['1.2.3', []],
  ['', []],
  ['feat: x\r\n\r\nbody\r\n', []],
];
for (const [msg, expected] of cases) {
  test(`message ${JSON.stringify(msg).slice(0, 50)}`, () => assert.deepEqual(summary(msg), expected.sort()));
}

const defaultIgnored = [
  "Merge remote-tracking branch 'origin/main' into feat-x",
  'Merge tag v1.2.3',
  'Merge feat-x into main',
  'Merge pull request #1 from a/b',
  'amend! feat: x',
  'Reapply "feat: x"',
  'Automatic merge from main',
  'Auto-merged a into b',
  'Merged PR 1: x',
  'v1.2.3',
  'chore:1.2.3 [skip ci]',
];
for (const msg of defaultIgnored) {
  test(`defaultIgnores: ${msg}`, () => {
    assert.deepEqual(lintMessage(msg, { defaultIgnores: true }), []);
    assert.notDeepEqual(lintMessage(msg), []);
  });
}

const sh = (cwd, ...args) => execFileSync('git', args, { cwd, encoding: 'utf8' }).trim();

function makeMrRepo(messages) {
  const dir = mkdtempSync(join(tmpdir(), 'lint-test-'));
  sh(dir, 'init', '-q', '-b', 'main');
  sh(dir, 'config', 'user.email', 't@t');
  sh(dir, 'config', 'user.name', 't');
  sh(dir, 'config', 'commit.gpgsign', 'false');
  sh(dir, 'commit', '-q', '--allow-empty', '-m', 'not conventional base');
  const base = sh(dir, 'rev-parse', 'HEAD');
  sh(dir, 'checkout', '-q', '-b', 'mr');
  for (const m of messages) {
    writeFileSync(join(dir, 'f'), m);
    sh(dir, 'add', '.');
    sh(dir, 'commit', '-q', '-m', m);
  }
  sh(dir, 'checkout', '-q', 'main');
  sh(dir, 'commit', '-q', '--allow-empty', '-m', 'also not conventional');
  const target = sh(dir, 'rev-parse', 'HEAD');
  sh(dir, 'merge', '-q', '--no-ff', '-m', 'Merge branch mr', 'mr');
  return { dir, base, target };
}

async function inRepo(dir, env, fn) {
  const saved = { cwd: process.cwd(), env: { ...process.env } };
  process.chdir(dir);
  Object.assign(process.env, env);
  try {
    return await fn();
  } finally {
    process.chdir(saved.cwd);
    for (const k of Object.keys(env)) k in saved.env ? (process.env[k] = saved.env[k]) : delete process.env[k];
  }
}

test('CI: lints only the MR commits of the merge result, not base/target', async () => {
  const { dir, base, target } = makeMrRepo(['feat: good', 'bad message']);
  const results = await inRepo(
    dir,
    { CI_MERGE_REQUEST_DIFF_BASE_SHA: base, CI_MERGE_REQUEST_TARGET_BRANCH_SHA: target, CI_MERGE_REQUEST_EVENT_TYPE: 'merged_result', CI_MERGE_REQUEST_SQUASH_ON_MERGE: 'false' },
    lintCi,
  );
  assert.equal(results.length, 2);
  assert.deepEqual(results.map((r) => r.problems.length > 0), [false, true]);
});

test('CI: detached pipeline lints HEAD back to the base', async () => {
  const { dir, base } = makeMrRepo(['feat: good']);
  sh(dir, 'checkout', '-q', 'mr');
  const results = await inRepo(dir, { CI_MERGE_REQUEST_DIFF_BASE_SHA: base, CI_MERGE_REQUEST_EVENT_TYPE: 'detached', CI_MERGE_REQUEST_SQUASH_ON_MERGE: 'false' }, lintCi);
  assert.equal(results.length, 1);
  assert.equal(results[0].problems.length, 0);
});

test('CI: keeps leading whitespace of a commit title', async () => {
  const { dir, base, target } = makeMrRepo([' feat: indented']);
  const results = await inRepo(
    dir,
    { CI_MERGE_REQUEST_DIFF_BASE_SHA: base, CI_MERGE_REQUEST_TARGET_BRANCH_SHA: target, CI_MERGE_REQUEST_EVENT_TYPE: 'merged_result', CI_MERGE_REQUEST_SQUASH_ON_MERGE: 'false' },
    lintCi,
  );
  assert.ok(results[0].problems.some((p) => p.rule === 'header-trim'));
});

async function withApi(title, fn) {
  const server = createServer((req, res) => {
    res.setHeader('content-type', 'application/json');
    if (title === null) return void res.writeHead(500).end('{}');
    if (req.url !== '/projects/1/merge_requests/2') return void res.writeHead(404).end('{}');
    res.end(JSON.stringify({ title }));
  });
  await new Promise((r) => server.listen(0, r));
  try {
    return await fn(`http://127.0.0.1:${server.address().port}`);
  } finally {
    server.close();
  }
}

const squashEnv = (api, extra = {}) => ({
  // CI_PROJECT_ID differs in MRs from forks; the MR lives in CI_MERGE_REQUEST_PROJECT_ID.
  CI_API_V4_URL: api, CI_PROJECT_ID: '99', CI_MERGE_REQUEST_PROJECT_ID: '1', CI_MERGE_REQUEST_IID: '2', CI_MERGE_REQUEST_SQUASH_ON_MERGE: 'true',
  CI_MERGE_REQUEST_EVENT_TYPE: 'merged_result', CI_MERGE_REQUEST_DIFF_BASE_SHA: 'HEAD', CI_MERGE_REQUEST_TITLE: 'feat: from env', ...extra,
});

test('CI squash: lints the title fetched from the API and strips "Draft: "', async () => {
  await withApi('Draft: bad title', async (api) => {
    const r = await inRepo(process.cwd(), squashEnv(api), lintCi);
    assert.equal(r.length, 1);
    assert.equal(r[0].title, 'bad title');
    assert.ok(r[0].problems.length > 0);
  });
  await withApi('Draft: feat: good title', async (api) => {
    const r = await inRepo(process.cwd(), squashEnv(api), lintCi);
    assert.equal(r[0].problems.length, 0);
  });
});

test('CI squash: falls back to CI_MERGE_REQUEST_TITLE when the API fails', async () => {
  await withApi(null, async (api) => {
    const r = await inRepo(process.cwd(), squashEnv(api), lintCi);
    assert.equal(r[0].title, 'feat: from env');
    assert.equal(r[0].problems.length, 0);
  });
});

test('CI squash: merge train pipelines lint commits, not the title', async () => {
  const { dir, base, target } = makeMrRepo(['feat: good']);
  await withApi('bad title', async (api) => {
    const r = await inRepo(dir, squashEnv(api, { CI_MERGE_REQUEST_EVENT_TYPE: 'merge_train', CI_MERGE_REQUEST_DIFF_BASE_SHA: base, CI_MERGE_REQUEST_TARGET_BRANCH_SHA: target }), lintCi);
    assert.equal(r.length, 1);
    assert.equal(r[0].problems.length, 0);
  });
});

test('CI: throws when neither parent of the merge commit is the target branch tip', async () => {
  const { dir, base } = makeMrRepo(['feat: good']);
  await assert.rejects(
    inRepo(dir, { CI_MERGE_REQUEST_DIFF_BASE_SHA: base, CI_MERGE_REQUEST_TARGET_BRANCH_SHA: base, CI_MERGE_REQUEST_EVENT_TYPE: 'merged_result', CI_MERGE_REQUEST_SQUASH_ON_MERGE: 'false' }, lintCi),
    /Neither parent of HEAD/,
  );
});

const script = fileURLToPath(new URL('./lint.mjs', import.meta.url));

function runEdit(scriptPath, text) {
  const dir = mkdtempSync(join(tmpdir(), 'lint-edit-'));
  writeFileSync(join(dir, 'MSG'), text);
  try {
    execFileSync('node', [scriptPath, '--edit', join(dir, 'MSG')], { stdio: 'pipe' });
    return 0;
  } catch (e) {
    return e.status;
  }
}

test('CLI: --edit exits non-zero for a bad message and zero for a good one', () => {
  assert.equal(runEdit(script, 'feat: fine\n\n# Please enter the commit message\n'), 0);
  assert.equal(runEdit(script, 'nope\n'), 1);
});

test('CLI: --edit applies the commitlint default ignores', () => {
  assert.equal(runEdit(script, "Merge remote-tracking branch 'origin/main' into feat-x\n"), 0);
});

test('CLI: --edit prints the help URL only when there are problems', () => {
  const dir = mkdtempSync(join(tmpdir(), 'lint-help-'));
  const stderr = (text) => {
    writeFileSync(join(dir, 'MSG'), text);
    return spawnSync('node', [script, '--edit', join(dir, 'MSG')], { encoding: 'utf8' }).stderr;
  };
  assert.equal(stderr('feat: fine\n'), '');
  assert.match(stderr('nope\n'), /Commit message help/);
});

test('CLI: --edit ignores the diff below the scissors line of `git commit -v`', () => {
  const diff = ['# ------------------------ >8 ------------------------', '# Do not modify or remove the line above.', 'diff --git a/x b/x', '-image: foo', `+${long}`];
  assert.equal(runEdit(script, ['feat: fine', '', ...diff, ''].join('\n')), 0);
});

test('CLI: runs when invoked through a symlink or a path with a space', () => {
  const root = mkdtempSync(join(tmpdir(), 'lint-path-'));
  const real = join(root, 'with space');
  mkdirSync(real);
  copyFileSync(script, join(real, 'lint.mjs'));
  symlinkSync(real, join(root, 'link'));
  for (const p of [join(real, 'lint.mjs'), join(root, 'link', 'lint.mjs')]) {
    assert.equal(runEdit(p, 'nope\n'), 1, p);
  }
});
