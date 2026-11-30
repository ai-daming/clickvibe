"""Review runtime primitives (#198): protocol, frozen identity, detached
exact-head review checkout, deterministic validation.

Shared by the Wave gate (``review_gate``) and the final PR reviewer so both
consume the same protocol source, the same strict output validation, the
same runtime test execution and the same report storage.

Key properties:
- Protocol lives with the APPLICATION (``parents[2]/skills/clickvibe-pr-
  analyze``): a generic target repo never has to carry ClickVibe skills.
- The reviewer reads a detached checkout at the exact candidate; the target
  working branch is never reviewed in place; the checkout must be clean
  with the exact HEAD before and after the model call.
- The full diff is saved to a file the detached model reads; approval is
  never based on a silently truncated inline diff.
- Model-claimed tests are NEVER evidence: only bounded, deterministic,
  recognized-runner commands whose referenced paths are tracked at the
  exact head are executed (argv list, no shell), and their real exit/output
  is recorded.
- Source line budget is measured per changed file at the exact head blob
  (``git diff --name-only`` + HEAD blob length), never aggregated.
"""
import hashlib
import json
import os
import re
import shlex
import sqlite3
import subprocess
from contextlib import closing
from pathlib import Path

from pipeline.wave_journal import WaveHoldError, _git

EDITABLE_SOURCE_BUDGET = 600
# Source budget subjects are editable SOURCE files with known code
# extensions; long changed docs/Markdown/JSON/YAML fixtures are not blocked
# by the AGENTS source policy (genuine changed source is never relaxed).
CODE_EXTS = {'.py', '.ts', '.tsx', '.js', '.mjs', '.cjs', '.jsx', '.go',
             '.rs', '.java', '.kt', '.swift', '.c', '.h', '.cc', '.cpp',
             '.hpp', '.sh', '.rb', '.php', '.sql'}
DIFF_INLINE_LIMIT = 40000
TEST_TIMEOUT = 600
VERDICTS = ('APPROVE', 'CHANGES_REQUIRED', 'WAIT')
SEVERITIES = ('CRITICAL', 'WARNING', 'INFORMATIONAL')
ACTIONABLE = ('CRITICAL', 'WARNING')
BREAKER_STATES = ('NORMAL', 'DESIGN_TRIPPED', 'EVIDENCE_TRIPPED', 'RELEASED')
APPROVAL_BREAKERS = ('NORMAL', 'RELEASED')
SCOPES = ('NOT_REQUIRED', 'INCOMPLETE', 'COMPLETE')
VERDICT_RE = re.compile(r'^PIPELINE_VERDICT:\s*(APPROVE|CHANGES_REQUIRED|WAIT)\s*$',
                        re.MULTILINE)
# Recognized test runners only, invoked as argv (no shell expansion), never
# bare discovery/full-suite invocations without explicit targeted arguments.
# Valid exact forms (selector must map to a path tracked at the head):
#   python3 -m unittest tests.test_delivery      (dotted module -> tracked file)
#   python3 -m pytest tests/test_delivery.py | pytest tests/test_delivery.py
#   go test ./pkg/dir                            (explicit package dir, tracked)
#   node --test tests/x.test.ts                  (exact tracked test file)
# Rejected: bare `python -m unittest` (no target), `pytest` bare, `go test
# ./...`, package `test` macros (unscoped even with an appended path),
# non-test scripts (`pnpm run build`), `make`,
# arbitrary `-m` modules (`timeit`), `-c`/shell-ish args, PR-provided scripts.
TEST_RUNNERS = {'pytest', 'python', 'python3', 'go', 'node', 'npm', 'pnpm', 'yarn'}
PYTHON_TEST_MODULES = {'unittest', 'pytest'}
PKG_SCRIPTS = {'npm': {'test'}, 'pnpm': {'test'}, 'yarn': {'test'}}
REQUIRED_CMD_RE = re.compile(r'`([^`]+)`')


def _file_hash(path):
    path = Path(path)
    if not path.is_file():
        return 'missing'
    return hashlib.sha1(path.read_bytes()).hexdigest()


def legacy_contract_fingerprint(work):
    """The legacy shell ``contract_fingerprint``: sha1 over the per-file
    sha1 lines of the CONTRACT_READY decision-package tuple, in run.sh
    order. Distinct from the #197 store fingerprint (sha256 of contract.md
    alone); BOTH are frozen and rechecked."""
    names = ['contract.md', 'decision-package.md', 'decision-package.json',
             'decision-package.answers.md']
    lines = [_file_hash(Path(work) / name) for name in names]
    conversation = Path(work) / 'channel-conversation.md'
    if conversation.is_file():
        lines.append(_file_hash(conversation))
    return hashlib.sha1(('\n'.join(lines) + '\n').encode('utf-8')).hexdigest()


def db_identity(db_path, job_id, required=False):
    """Actual database task/job identity (task_id, revisions, state). On the
    normal daemon path (a job id exists) a missing row, a superseded
    revision or an unreadable store is a HARD hold — never a silent None
    that compares equal. Only bare fixtures (no job id) get None."""
    if not db_path or not job_id:
        if required:
            raise WaveHoldError('review requires the daemon task/job context')
        return None
    try:
        with closing(sqlite3.connect(str(db_path))) as db:
            db.row_factory = sqlite3.Row
            row = db.execute(
                'SELECT j.id AS job_id, j.task_id AS task_id, '
                'j.revision AS job_revision, j.state AS job_state, '
                't.revision AS task_revision FROM jobs j '
                'JOIN tasks t ON t.id=j.task_id WHERE j.id=?',
                (int(job_id),)).fetchone()
    except (sqlite3.Error, ValueError) as exc:
        raise WaveHoldError(
            f'task/job identity unavailable: {exc}; refusing to review on an '
            'unverifiable revision')
    if row is None:
        raise WaveHoldError(
            f'job {job_id} has no current task row; refusing review on an '
            'unknown revision')
    identity = dict(row)
    if identity['job_revision'] != identity['task_revision']:
        raise WaveHoldError(
            f'task was superseded (job revision {identity["job_revision"]} '
            f'vs task {identity["task_revision"]}); refusing stale review')
    if identity['job_state'] not in ('idle', 'running'):
        raise WaveHoldError(
            f'job {job_id} is {identity["job_state"]!r}; refusing review '
            'outside an active task run')
    return identity


def context_drift(before, after):
    keys = ('wave', 'head', 'diff_base', 'run_base', 'contract_fingerprint',
            'legacy_contract_fingerprint', 'coding_base', 'remote_base',
            'job_identity', 'worktree_scope')
    return [key for key in keys if (before or {}).get(key) !=
            (after or {}).get(key)]


def app_skill_dir():
    """Canonical review skill protocol, shipped with the application — the
    reviewed target repo never needs to carry it."""
    return Path(__file__).resolve().parents[2] / 'skills' / 'clickvibe-pr-analyze'


def read_protocol():
    directory = app_skill_dir()
    parts = []
    for name in ('SKILL.md', 'references/circuit-breaker.md',
                 'references/checklist.md'):
        path = directory / name
        if not path.is_file():
            raise WaveHoldError(f'review skill protocol missing: {path}')
        parts.append(f'### {name}\n\n' + path.read_text(encoding='utf-8'))
    return '\n\n'.join(parts)


def remote_base(repo, branch):
    """Fresh remote observation of the named target base ref (never a
    cached local ref); unavailable is recorded as None, a CHANGED value is
    drift."""
    result = subprocess.run(['git', '-C', str(repo), 'ls-remote', 'origin',
                             f'refs/heads/{branch}'],
                            capture_output=True, text=True, timeout=60)
    if result.returncode != 0 or not result.stdout.strip():
        return None
    return result.stdout.split()[0]


def render_prompt(scope_label, frozen, contract_text, agents_text, diff_path,
                  diff_stat, budget):
    frozen_lines = '\n'.join(
        f'- {key}: `{json.dumps(frozen.get(key), ensure_ascii=False)}`'
        for key in ('head', 'diff_base', 'run_base', 'contract_fingerprint',
                    'legacy_contract_fingerprint', 'coding_base', 'remote_base',
                    'job_identity', 'worktree_scope'))
    return (
        f'# {scope_label} 逐行 Diff 审查（#198 强模型门禁）\n\n'
        '**身份：Review Agent**。你是只读审查者：当前目录就是候选提交的独立 '
        'detached 检出，不允许修改任何文件、不允许执行写入命令。仓库 '
        'AGENTS.md 的硬红线逐条执行。\n\n'
        f'{frozen_lines}\n\n'
        '## 审查要求\n\n'
        '1. 完整 Diff 已保存在只读文件：`' + str(diff_path) + '`（'
        f'{diff_stat or "空"}）。逐行审查该文件全文；不得基于截断或想象的内容'
        '给出结论，超出内联摘录的部分必须用 read 工具读取该文件。\n'
        '2. 按 skill 协议执行五遍审查并做熔断预检；每个发现给出确切文件'
        '（精确仓库相对路径，区分大小写）、位置、契约锚点与 Fact/Inference '
        '分离的证据。\n'
        '3. 测试证据必须真实：从契约明确指定的命令与本仓库已跟踪的测试入口中'
        '选择**相关且必要**的测试命令写入 tests（识别的运行器 + 明确目标参数，'
        '禁止全量发现/任意脚本）；无法执行时 status=unavailable。若确无相关'
        '自动化测试，必须在 no_tests_reason 说明理由（docs-only 或无测试基建）。\n'
        '4. CRITICAL 与 WARNING 均为可行动缺陷（按文件路由热修）；APPROVE 时'
        'findings 不得含任何可行动项。\n\n'
        f'## 源码行数预算\n\n每个在本候选中新增/修改的源文件在 HEAD 的完整行数 '
        f'≤ {budget}（策略红线）。\n\n'
        '## 输出契约（机器解析，必须严格遵守）\n\n'
        '正文中给出一个 ```json 围栏块：\n'
        '{"verdict": "APPROVE|CHANGES_REQUIRED|WAIT", "findings": '
        '[{"severity": "CRITICAL|WARNING|INFORMATIONAL", "files": '
        '["精确仓库相对路径"], "summary": "...", "location": "path:line", '
        '"contract_anchor": "..."}], "tests": [{"command": "<运行器 argv 字符串>", '
        '"exit": 0, "status": "passed|failed|unavailable", "artifact": '
        '"..."}], "no_tests_reason": "无相关自动化测试时的理由或省略", '
        '"contract_acceptance": "逐条验收项核对结果", "scope_audit": '
        '"NOT_REQUIRED|INCOMPLETE|COMPLETE", "breaker": "NORMAL|DESIGN_'
        'TRIPPED|EVIDENCE_TRIPPED|RELEASED", "notes": "..."}\n'
        '最后一行必须是：PIPELINE_VERDICT: APPROVE|CHANGES_REQUIRED|WAIT，'
        '且必须与 JSON verdict 一致。\n\n'
        f'## 协议\n\n{read_protocol()}\n\n'
        f'## 目标仓库 AGENTS.md\n\n{agents_text}\n\n'
        f'## 契约\n\n{contract_text}\n\n'
        f'## Diff --stat（{frozen.get("diff_base")}..{frozen.get("head")}）\n\n'
        f'{diff_stat or "（空 diff）"}\n')


def create_review_worktree(repo, root, head, label):
    """Detached exact-head checkout for the reviewer; the target working
    branch is never reviewed in place. Returns the worktree path."""
    worktree = Path(root) / f'{label}-wt'
    if not (worktree / '.git').exists():
        _git(repo, 'worktree', 'add', '--detach', str(worktree), head)
    return worktree


def verify_detached(worktree, head):
    """The review checkout must exist, be at the exact head and be clean —
    before and after the model call."""
    worktree = Path(worktree)
    if not (worktree / '.git').exists():
        raise WaveHoldError(f'review checkout {worktree} lost its git dir')
    current = _git(worktree, 'rev-parse', 'HEAD').stdout.strip()
    if current != head:
        raise WaveHoldError(
            f'review checkout head moved ({head} -> {current}); holding')
    dirty = _git(worktree, 'status', '--porcelain').stdout.strip()
    if dirty:
        raise WaveHoldError(
            f'review checkout {worktree} is dirty; refusing to review a '
            f'mutated scene: {dirty[:300]}')


def save_full_diff(repo, base, head, path):
    """Full diff bytes (never silently truncated); a git failure holds."""
    result = subprocess.run(['git', '-C', str(repo), 'diff', base, head],
                            capture_output=True, text=True)
    if result.returncode != 0:
        raise WaveHoldError(
            f'git diff {base} {head} failed: {result.stderr.strip()}; holding')
    Path(path).write_text(result.stdout, encoding='utf-8')
    stat = subprocess.run(['git', '-C', str(repo), 'diff', '--stat', base, head],
                          capture_output=True, text=True)
    return result.stdout, stat.stdout.strip()


def source_budget(repo, base, head, limit=EDITABLE_SOURCE_BUDGET):
    """Per changed file: complete line count of its blob at the exact head
    (``git diff --name-only`` + HEAD blob length). Deleted files are
    skipped; any present file over the limit fails. Not an aggregate."""
    raw = _git(repo, 'diff', '--name-only', '--no-renames', '-z', base,
               head).stdout
    files = []
    ok = True
    for name in raw.split('\0'):
        if not name:
            continue
        if Path(name).suffix.lower() not in CODE_EXTS:
            continue  # docs/fixtures are not editable-source budget subjects
        blob = subprocess.run(['git', '-C', str(repo), 'show',
                               f'{head}:{name}'], capture_output=True)
        if blob.returncode != 0:
            continue  # deleted at head
        lines = blob.stdout.count(b'\n') + (
            1 if blob.stdout and not blob.stdout.endswith(b'\n') else 0)
        files.append({'file': name, 'lines': lines, 'status':
                      'passed' if lines <= limit else 'failed'})
        if lines > limit:
            ok = False
    return ok, files


def parse_review(text):
    verdict = None
    for match in VERDICT_RE.finditer(text or ''):
        verdict = match.group(1)
    report = None
    for block in re.findall(r'```json\s*(.*?)```', text or '', re.S):
        try:
            data = json.loads(block.strip())
        except ValueError:
            continue
        if isinstance(data, dict):
            report = data
    error = validate_review(report) if report is not None else \
        'no structured JSON review block found'
    if report is not None and not error and \
            report.get('verdict') != verdict:
        error = (f'structured verdict {report.get("verdict")!r} mismatches '
                 f'final text verdict {verdict!r}')
    return {'verdict': verdict, 'report': report, 'error': error}


def validate_review(data):
    """Strict structural validation; any defect is malformed evidence
    (diagnostic report + hold, never approve on an unknown shape)."""
    if data.get('verdict') not in VERDICTS:
        return 'missing or unknown verdict in the JSON review block'
    if not isinstance(data.get('findings'), list):
        return 'findings must be a list'
    for finding in data['findings']:
        if not isinstance(finding, dict):
            return 'each finding must be an object'
        if finding.get('severity') not in SEVERITIES:
            return 'finding severity must be CRITICAL|WARNING|INFORMATIONAL'
        files = finding.get('files')
        if not isinstance(files, list) or not files:
            return 'finding files must be a non-empty list'
        if not all(isinstance(f, str) and f.strip() for f in files):
            return 'finding files must be path strings'
        if not isinstance(finding.get('summary'), str) or not finding['summary']:
            return 'finding summary required'
    if not isinstance(data.get('tests'), list):
        return 'tests must be a list (record unavailable/failed explicitly)'
    for test in data['tests']:
        if not isinstance(test, dict):
            return 'each test entry must be an object'
        if not isinstance(test.get('command'), str) or not test['command']:
            return 'test entry missing command'
        if test.get('status') not in ('passed', 'failed', 'unavailable'):
            return 'test status must be passed|failed|unavailable'
        if not isinstance(test.get('exit'), int) or \
                isinstance(test.get('exit'), bool):
            return 'test exit must be an integer'
    if not isinstance(data.get('contract_acceptance'), str) or \
            not data['contract_acceptance'].strip():
        return 'contract_acceptance summary required'
    if data.get('scope_audit') not in SCOPES:
        return 'scope_audit must be NOT_REQUIRED|INCOMPLETE|COMPLETE'
    if data.get('breaker') not in BREAKER_STATES:
        return 'breaker state must be reported explicitly'
    reason = data.get('no_tests_reason')
    if reason is not None and (not isinstance(reason, str) or not reason.strip()):
        return 'no_tests_reason must be a non-empty string when present'
    return None


def _tracked_at(repo, head, path):
    return subprocess.run(['git', '-C', str(repo), 'cat-file', '-e',
                           f'{head}:{path}'], capture_output=True).returncode == 0


def _dotted_module_path(token):
    """`tests.test_delivery` -> `tests/test_delivery.py` (tracked-file
    equivalent of an exact dotted Python selector); None otherwise."""
    if not re.fullmatch(r'[A-Za-z0-9_]+(\.[A-Za-z0-9_]+)+', token):
        return None
    return token.replace('.', '/') + '.py'


def _safe_test_argv(repo, head, command):
    """A command becomes a bounded runtime command ONLY in a narrowly
    recognized, explicitly targeted form whose selector is tracked at the
    exact head: `node --test <tracked exact test file>`, pytest/unittest with
    exact tracked targets (EVERY non-flag argument verified), `go test` with
    an explicit tracked package dir. Bare/broad discovery (`python -m
    unittest` without a target, bare `pytest`, `go test ./...`, package
    `test`/`run test` macros — they may run repo-wide even when a path is
    appended, e.g. `pnpm test tests/x.test.ts` over an unscoped `node --test
    tests/*.test.ts` — `pnpm run build`, `make`, arbitrary `-m` modules,
    `-c`, shell metacharacters) is rejected.
    Returns (argv, None) or (None, rejection reason)."""
    try:
        argv = shlex.split(command)
    except ValueError:
        return None, 'unparseable command'
    if not argv or argv[0] not in TEST_RUNNERS or any(
            ch in command for ch in (';', '|', '&', '`', '$', '>', '<')):
        return None, 'runner not recognized or shell metacharacters present'
    runner, rest = argv[0], argv[1:]
    if runner in ('npm', 'pnpm', 'yarn'):
        # A package `test` macro is itself unverifiable (it may ignore an
        # appended path and run the whole suite); never accept one.
        return None, ('package test macros are unscoped; use '
                      '`node --test <tracked exact test file>`')
    if runner == 'node':
        if not rest or rest[0] != '--test' or len(rest) < 2:
            return None, 'only `node --test <tracked exact test file>` is accepted'
        for target in rest[1:]:
            if target.startswith('-') or '/' not in target or \
                    not _tracked_at(repo, head, target.lstrip('/')):
                return None, f'node --test target not tracked at head: {target!r}'
        return argv, None
    if runner == 'go':
        if len(rest) != 2 or rest[0] != 'test' or rest[1] in ('./...', '...'):
            return None, 'only `go test <explicit tracked package dir>` is accepted'
        if not _tracked_at(repo, head, rest[1].lstrip('./')):
            return None, f'go package dir not tracked at head: {rest[1]!r}'
        return argv, None
    if runner == 'pytest':
        selectors = [a for a in rest if not a.startswith('-')]
        if not selectors:
            return None, 'bare pytest (discovery) is rejected'
        for selector in selectors:  # EVERY target argument is verified
            if not _tracked_at(repo, head, selector.lstrip('/')):
                return None, f'pytest target not tracked at head: {selector!r}'
        return argv, None
    # python/python3: only `-m unittest <exact selector>` or `-m pytest
    # <exact target>`; any other module or flag form is rejected.
    if runner in ('python', 'python3'):
        if len(rest) >= 2 and rest[0] == '-m' and rest[1] in PYTHON_TEST_MODULES:
            selector = rest[2] if len(rest) > 2 else None
            if not selector:
                return None, f'`{runner} -m {rest[1]}` without an explicit target is rejected'
            if selector.startswith('tests.') or '/' in selector:
                path = _dotted_module_path(selector) or selector.lstrip('/')
                if not _tracked_at(repo, head, path):
                    return None, (f'test selector not tracked at head: '
                                  f'{selector!r}')
                return argv, None
            return None, f'non-test module `{selector}` is rejected'
        return None, 'only `python3 -m unittest|pytest <target>` is accepted'
    return None, 'runner not recognized'


def required_contract_commands(contract_text):
    """Explicit `backtick` commands in the accepted contract are REQUIRED
    test requirements (exact supported test syntax only)."""
    required = []
    for match in REQUIRED_CMD_RE.finditer(contract_text or ''):
        command = match.group(1).strip()
        if command.split() and command.split()[0] in TEST_RUNNERS:
            required.append(command)
    return required


def select_runtime_tests(repo, head, contract_text, model_tests):
    """Relevant bounded commands: the reviewer's recognized selections plus
    contract-named commands, all validated against the exact head. Returns
    (selected argv list, required-but-unavailable command strings)."""
    candidates = [t.get('command') for t in model_tests
                  if isinstance(t, dict) and isinstance(t.get('command'), str)]
    candidates.extend(required_contract_commands(contract_text))
    commands, seen, missing = [], set(), []
    for command in candidates:
        if not isinstance(command, str) or command in seen:
            continue
        seen.add(command)
        argv, reason = _safe_test_argv(repo, head, command)
        if argv:
            commands.append(argv)
        elif command in required_contract_commands(contract_text):
            missing.append(f'{command}: {reason}')
    return commands, missing


def run_runtime_tests(worktree, commands):
    """Deterministic execution in the detached exact-head checkout; every
    executed result is recorded with real exit/output."""
    results = []
    for argv in commands:
        try:
            proc = subprocess.run(argv, cwd=str(worktree), capture_output=True,
                                  text=True, timeout=TEST_TIMEOUT)
            results.append({'command': ' '.join(argv), 'exit': proc.returncode,
                            'status': 'passed' if proc.returncode == 0
                            else 'failed',
                            'output': (proc.stdout + proc.stderr)[-4000:]})
        except (subprocess.TimeoutExpired, OSError) as exc:
            results.append({'command': ' '.join(argv), 'exit': None,
                            'status': 'unavailable',
                            'output': str(exc)[:2000]})
    return results


def safe_findings(report):
    """Malformed findings values produce a normalized diagnostic entry —
    never a crash in the report writer."""
    findings = (report or {}).get('findings')
    if not isinstance(findings, list):
        findings = []
    return [{'severity': f.get('severity') if isinstance(f, dict) else None,
             'files': f.get('files') if isinstance(f, dict) else None,
             'summary': f.get('summary') if isinstance(f, dict) else None,
             'location': f.get('location') if isinstance(f, dict) else None,
             'contract_anchor': (f.get('contract_anchor')
                                 if isinstance(f, dict) else None)}
            for f in findings]


def safe_list(report, key):
    """Typed list getter: only real lists survive; anything else is []."""
    value = (report or {}).get(key)
    return value if isinstance(value, list) else []


def safe_str(report, key):
    """Typed string getter: only non-empty strings survive; else None."""
    value = (report or {}).get(key)
    return value if isinstance(value, str) and value.strip() else None


def repo_relative(path):
    """Exact repository-relative path (case preserved, no leading '/', no
    './', no backslashes, no '..')."""
    if not isinstance(path, str) or not path or path != path.strip():
        return False
    return not path.startswith(('/', './', '../')) and '\\' not in path \
        and '..' not in path.split('/') and '//' not in path


def repair_tree(runs_dir, repo, wave_index, round_no, parent, patches):
    """Assembly-mechanism rebuild (git apply --index on a detached worktree
    at the wave parent); scene kept as evidence; never ``_apply_wave`` on an
    adopted head."""
    run_dir = Path(runs_dir)
    assembly = run_dir / f'repair-w{wave_index}-r{round_no}'
    if (assembly / '.git').exists():
        import tempfile
        assembly = Path(tempfile.mkdtemp(
            prefix=f'repair-w{wave_index}-r{round_no}-', dir=str(run_dir)))
    _git(repo, 'worktree', 'add', '--detach', str(assembly), parent)
    for _, row in patches:
        proc = subprocess.run(['git', 'apply', '--index',
                               str(row['patch_path'])], cwd=str(assembly),
                              capture_output=True, text=True)
        if proc.returncode != 0:
            raise WaveHoldError(
                f'git apply --index {row["patch_path"]} failed: '
                f'{proc.stderr.strip()}; repair held without adoption')
    _git(assembly, 'commit', '-m', f'review repair tree r{round_no}')
    return _git(assembly, 'rev-parse', 'HEAD^{tree}').stdout.strip()


def hotfix_feedback(files, findings):
    """Low-thinking resume feedback for the EXACT owning worker session."""
    lines = ['# 审查热修（review hotfix）', '',
             '上一轮逐行 Diff 审查发现以下问题，请在同一会话中修复：', '']
    for index, finding in enumerate(findings, 1):
        lines.append(f"{index}. [{finding.get('severity')}] "
                     f"{finding.get('summary')}")
        lines.append(f"   文件: {', '.join(finding.get('files') or [])}")
        if finding.get('location'):
            lines.append(f"   location: {finding['location']}")
        if finding.get('contract_anchor'):
            lines.append(f"   契约锚点: {finding['contract_anchor']}")
    lines += ['', '只允许修改：' + ', '.join(files),
              '保持原有变更预算；仓库 AGENTS.md 红线继续生效；不要 git push。']
    return '\n'.join(lines)
