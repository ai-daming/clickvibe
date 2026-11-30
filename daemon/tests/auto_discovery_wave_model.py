#!/usr/bin/env python3
"""Deterministic spec/Wave model for test_auto_discovery_service.py.

Replaces the legacy `pi` stub on the fixture PATH. It handles exactly the
invocation shapes the real pipeline produces:

- legacy run.sh spec: `pi --mode json --session-id <scope>-spec "<prompt text>"`
  (inline prompt containing 你负责 issue; drives the Feishu question/answer loop)
- Wave engine: `pi -p --mode json --session-id <id> [--session-dir D]
  [--tools ... --no-mcp --no-extensions] @<prompt-file> <attach instruction>`
  with stable session ids: `wave-plan-*` (orchestrator), `wave-…-wN-<chunk>`
  (worker), `wave-review-*` / `pr-review-*` (readonly reviewers).

Everything is offline and deterministic; no model tokens are involved.
"""
import json
import os
import re
import sys
import time
from pathlib import Path

EXPECTED_FILE = 'schema.txt'
EXPECTED_CONTENT = 'schema\n'
REVIEW_COMMAND = 'python3 -m unittest tests.test_delivery'


def emit(text):
    message = {'role': 'assistant', 'stopReason': 'stop', 'provider': 'fixture',
               'model': 'fixture-model', 'timestamp': int(time.time() * 1000),
               'usage': {'input': 19, 'output': 4, 'cacheRead': 1},
               'content': [{'type': 'text', 'text': text}]}
    print(json.dumps({'type': 'message_end', 'message': message}), flush=True)
    print(json.dumps({'type': 'turn_end', 'message': message, 'toolResults': []}), flush=True)


def review_text():
    result = {'verdict': 'APPROVE', 'findings': [],
              'tests': [{'command': REVIEW_COMMAND, 'status': 'passed', 'exit': 0}],
              'contract_acceptance': 'AC1 已核对：schema.txt 由 Worker 按契约写入',
              'scope_audit': 'COMPLETE', 'breaker': 'NORMAL'}
    return ('**身份：Review Agent**\n```json\n' + json.dumps(result, ensure_ascii=False)
            + '\n```\nPIPELINE_VERDICT: APPROVE')


def persist_session(session, session_dir):
    assert session_dir, 'wave worker runs must carry --session-dir'
    directory = Path(session_dir)
    directory.mkdir(parents=True, exist_ok=True)
    (directory / f'fixture_{session}.jsonl').write_text(json.dumps(
        {'type': 'session', 'id': session, 'cwd': str(Path.cwd())}) + '\n',
        encoding='utf-8')


def main():
    args = sys.argv[1:]

    def value(flag):
        return args[args.index(flag) + 1] if flag in args else None

    if not any(arg.startswith('@') for arg in args):
        # legacy run.sh inline spec prompt (Feishu question/answer loop)
        if any('你负责 issue' in arg for arg in args):
            flag = os.environ.get('ANSWER_FLAG')
            if flag and Path(flag).exists():
                Path(os.environ['SPEC_CONTRACT']).write_text('导出历史记录\n', encoding='utf-8')
                emit('SPEC_RESULT: READY')
            else:
                Path(os.environ['SPEC_QUESTION']).write_text('历史记录也需要吗？', encoding='utf-8')
                emit('SPEC_RESULT: QUESTION')
            return
        raise SystemExit('fixture model: unexpected inline invocation')

    session = value('--session-id') or ''
    prompt = Path(next(arg[1:] for arg in args if arg.startswith('@'))).read_text(
        encoding='utf-8')

    if session.startswith('wave-plan'):
        plan = {'contract': 'contract', 'waves': [{'index': 1, 'chunks': [{
            'id': 'schema', 'title': 'schema barrier', 'files': [EXPECTED_FILE],
            'max_lines': 10, 'thinking': 'low', 'barrier': True,
            'instructions': f'写 {EXPECTED_FILE}，内容为 {EXPECTED_CONTENT.strip()}'}]}]}
        emit(json.dumps(plan, ensure_ascii=False))
        return

    if session.startswith(('wave-review', 'pr-review')):
        emit(review_text())
        return

    match = re.search(r'-w\d+-([A-Za-z0-9._-]+)$', session)
    assert match, f'unexpected wave session id: {session!r}'
    assert match.group(1) == 'schema' and EXPECTED_FILE in prompt, (session, prompt)
    Path(EXPECTED_FILE).write_text(EXPECTED_CONTENT, encoding='utf-8')
    persist_session(session, value('--session-dir'))
    emit('Worker 已按契约写入 schema.txt。')


main()
