#!/usr/bin/env node
// Conventional-commit linter. No dependencies: only Node's built-in fetch and the git CLI.
//
//   node scripts/commit-lint/lint.mjs --edit <file>   local commit-msg hook
//   node scripts/commit-lint/lint.mjs                 GitLab CI merge request pipeline
//
// Test CI mode locally by setting CI=true and the CI_MERGE_REQUEST_* variables.
import { execFileSync } from 'node:child_process';
import { readFileSync, realpathSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

const HELP_URL =
  'https://gitlab.com/gitlab-org/gitlab-vscode-extension/-/blob/main/docs/developer/commits.md';
const TYPES = ['build', 'chore', 'ci', 'docs', 'feat', 'fix', 'perf', 'refactor', 'revert', 'style', 'test'];
const MAX_LINE = 100;
const IGNORED = [/^[Rr]evert .*/, /^(?:fixup|squash)!/, /^Merge branch/, /^\d+\.\d+\.\d+/];
// commitlint's built-in ignores (@commitlint/is-ignored), which the old local hook applied and CI disabled.
// `git merge` runs the commit-msg hook too, so these keep merge commits and `--fixup=amend:` working locally.
const DEFAULT_IGNORED = [
  /^((Merge pull request)|(Merge (.*?) into (.*?)|(Merge branch (.*?)))(?:\r?\n|$))/,
  /^(Merge tag (.*?))(?:\r?\n|$)/,
  /^(R|r)evert (.*)/,
  /^(R|r)eapply (.*)/,
  /^(amend|fixup|squash)!/,
  /^(Merged (.*?)(in|into) (.*)|Merged PR (.*): (.*))/,
  /^Merge remote-tracking branch(\s*)(.*)/,
  /^Automatic merge(.*)/,
  /^Auto-merged (.*?) into (.*)/,
];
// Approximates semver.valid() on the header once a `chore:` prefix and a skip-ci marker are removed.
const isSemverHeader = (msg) =>
  /^v?\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$/.test(
    msg
      .split('\n')[0]
      .replace(/^chore(\([^)]+\))?:/, '')
      .replace(/\[(skip|ci)(-|\s)(ci|skip)\]/i, '')
      .replace(/\((skip|ci)(-|\s)(ci|skip)\)/i, '')
      .trim(),
  );

const git = (...args) => execFileSync('git', args, { encoding: 'utf8' }).trim();

// Mirrors the parsing of conventional-commits-parser, which the previous commitlint setup used,
// plus the optional "!" breaking-change marker from Conventional Commits 1.0.0.
const HEADER_RE = /^(\w*)(?:\((.*)\))?!?: (.*)$/;
const NOTE_RE = /^(?:\*\s+)?(?:BREAKING CHANGE|BREAKING-CHANGE):\s*(.*)/i;
const FOOTER_TOKEN_RE = /^(?:BREAKING CHANGE|[\w-]+)(?::\s+|\s+#).+/i;
const URL_RE = /\b(?:https?):\/\/(?:www\.)?([-a-zA-Z0-9@:%_+.~#?&//=])+\b/;

/** Splits a message into header, body lines and footer lines. */
function parse(msg) {
  const [header, ...rest] = msg.split('\n');
  const body = [];
  const footer = [];
  let isBody = true;
  for (const line of rest) {
    if (isBody && (NOTE_RE.test(line) || FOOTER_TOKEN_RE.test(line))) isBody = false;
    (isBody ? body : footer).push(line);
  }
  return { header, rest, body, footer };
}

// Index (within the message) of the first non-blank line of `lines`, which sit at `start`.
const firstLine = (lines, start) => {
  const i = lines.findIndex((l) => l.trim());
  return i === -1 ? -1 : start + i;
};

/**
 * Returns [{level: 'error'|'warning', message, rule}] for one commit message.
 * Set defaultIgnores to also skip commitlint's built-in ignores, as the local hook did.
 */
export function lintMessage(raw, { defaultIgnores = false } = {}) {
  const msg = raw.replace(/\r\n/g, '\n').replace(/^\n+|\n+$/g, '');
  if (!msg.trim() || IGNORED.some((r) => r.test(msg))) return [];
  if (defaultIgnores && (DEFAULT_IGNORED.some((r) => r.test(msg)) || isSemverHeader(msg))) return [];

  const problems = [];
  const error = (message, rule) => problems.push({ level: 'error', message, rule });
  const warn = (message, rule) => problems.push({ level: 'warning', message, rule });

  const { header, body, footer } = parse(msg);
  const lines = msg.split('\n');
  const m = header.match(HEADER_RE);
  const type = m?.[1] ?? '';
  const subject = m?.[3] ?? '';

  if (!type) error('type may not be empty', 'type-empty');
  else {
    if (type !== type.toLowerCase()) error('type must be lower-case', 'type-case');
    if (!TYPES.includes(type)) error(`type must be one of [${TYPES.join(', ')}]`, 'type-enum');
  }
  if (!subject) error('subject may not be empty', 'subject-empty');
  if (subject.endsWith('.')) error('subject may not end with full stop', 'subject-full-stop');
  if (header !== header.trim()) error('header must not have leading or trailing whitespace', 'header-trim');
  if (header.length > MAX_LINE) {
    error(`header must not be longer than ${MAX_LINE} characters, current length is ${header.length}`, 'header-max-length');
  }

  // Like commitlint, a body made only of whitespace lines still counts, and only the line right after the header is checked.
  if (body.some((l) => /[^\r]/.test(l)) && lines[1] !== '') error('body must have a leading blank line', 'body-leading-blank');
  const footerAt = firstLine(footer, 1 + body.length);
  if (footerAt > 0 && lines[footerAt - 1] !== '') error('footer must have a leading blank line', 'footer-leading-blank');

  const tooLong = (l) => l.length > MAX_LINE && !URL_RE.test(l);
  if (body.some(tooLong)) warn(`body's lines must not be longer than ${MAX_LINE} characters`, 'body-max-line-length');
  if (footer.some(tooLong)) error(`footer's lines must not be longer than ${MAX_LINE} characters`, 'footer-max-line-length');
  return problems;
}

function report(results) {
  let errors = 0;
  for (const { title, problems } of results) {
    if (!problems.length) continue;
    console.error(`\n  input: ${title}`);
    for (const p of problems) {
      if (p.level === 'error') errors++;
      console.error(`  ${p.level === 'error' ? '✖' : '⚠'}  ${p.message}`);
    }
  }
  if (results.some((r) => r.problems.length)) console.error(`\n  Commit message help: ${HELP_URL}\n`);
  return errors;
}

async function fetchMrTitle() {
  const { CI_API_V4_URL, CI_MERGE_REQUEST_PROJECT_ID, CI_MERGE_REQUEST_IID, CI_MERGE_REQUEST_TITLE } = process.env;
  try {
    const res = await fetch(`${CI_API_V4_URL}/projects/${CI_MERGE_REQUEST_PROJECT_ID}/merge_requests/${CI_MERGE_REQUEST_IID}`);
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    return (await res.json()).title;
  } catch (e) {
    console.error(`WARN: could not fetch the MR title (${e.message}); using CI_MERGE_REQUEST_TITLE.`);
    return CI_MERGE_REQUEST_TITLE;
  }
}

function lastMrCommit() {
  const { CI_MERGE_REQUEST_EVENT_TYPE, CI_MERGE_REQUEST_TARGET_BRANCH_SHA } = process.env;
  if (CI_MERGE_REQUEST_EVENT_TYPE === 'detached') {
    console.log('WARNING: merge trains are not enabled, so invalid commits can still be added after this job.');
    return git('rev-parse', 'HEAD');
  }
  // HEAD is a merge commit; the parent that isn't the target branch tip is the MR's last commit.
  const [p1, p2] = [git('rev-parse', 'HEAD^1'), git('rev-parse', 'HEAD^2')];
  if (p1 === CI_MERGE_REQUEST_TARGET_BRANCH_SHA) return p2;
  if (p2 === CI_MERGE_REQUEST_TARGET_BRANCH_SHA) return p1;
  throw new Error(`Neither parent of HEAD matches CI_MERGE_REQUEST_TARGET_BRANCH_SHA (${CI_MERGE_REQUEST_TARGET_BRANCH_SHA})`);
}

export async function lintCi() {
  const { CI_MERGE_REQUEST_DIFF_BASE_SHA, CI_MERGE_REQUEST_SQUASH_ON_MERGE, CI_MERGE_REQUEST_EVENT_TYPE } = process.env;

  if (CI_MERGE_REQUEST_SQUASH_ON_MERGE === 'true' && CI_MERGE_REQUEST_EVENT_TYPE !== 'merge_train') {
    console.log('INFO: The MR is set to squash. Linting the MR title (used as the commit message by default).');
    // GitLab prefixes draft titles with "Draft: "; that isn't part of the squashed commit.
    const title = (await fetchMrTitle()).replace(/^Draft:\s*/i, '');
    return [{ title, problems: lintMessage(title) }];
  }

  console.log('INFO: Checking all commits that will be added by this MR.');
  const shas = git('rev-list', '--reverse', `${CI_MERGE_REQUEST_DIFF_BASE_SHA}..${lastMrCommit()}`).split('\n').filter(Boolean);
  return shas.map((sha) => {
    // Not git(): trimming would hide leading whitespace in the title, which header-trim must see.
    const body = execFileSync('git', ['log', '-1', '--format=%B', sha], { encoding: 'utf8' });
    return { title: `${sha.slice(0, 8)} ${body.split('\n')[0]}`, problems: lintMessage(body) };
  });
}

async function main() {
  const editIdx = process.argv.indexOf('--edit');
  let results;
  if (editIdx !== -1) {
    const lines = readFileSync(process.argv[editIdx + 1], 'utf8').split('\n');
    // `git commit -v` appends the staged diff below a scissors line.
    const scissors = lines.findIndex((l) => /^# -+ >8 -+\r?$/.test(l));
    const text = (scissors === -1 ? lines : lines.slice(0, scissors))
      .filter((l) => !l.startsWith('#'))
      .join('\n');
    results = [{ title: text.split('\n')[0], problems: lintMessage(text, { defaultIgnores: true }) }];
  } else {
    if (!process.env.CI) {
      console.error('CI mode can only run in GitLab CI. For a local message use: --edit <file>');
      process.exit(1);
    }
    results = await lintCi();
  }
  if (report(results) > 0) process.exit(1);
}

// argv[1] may be a symlinked, relative or Windows path; import.meta.url is a resolved, percent-encoded URL.
// argv[1] is missing or not a file when the module is imported from stdin or a REPL.
function isMain() {
  try {
    return realpathSync(process.argv[1]) === fileURLToPath(import.meta.url);
  } catch {
    return false;
  }
}

if (isMain()) {
  main().catch((e) => {
    console.error(e);
    process.exit(1);
  });
}
