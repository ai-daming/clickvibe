"""One Wave worker/orchestrator agent invocation (#197).

Pi is the native path: ``pi -p --mode json --session-id <id> "@<prompt-file>"``
executed from the exact chunk cwd (fixed per-run ``--session-dir``), so repo
``AGENTS.md`` loads automatically and a stable ``--session-id`` resumes the
same session deterministically on rerun/hotfix (no ``--resume`` picker, no
most-recent-session reliance; this pi version has no ``--prompt-file`` — the
``@file`` reference inside the positional prompt is the native file-input
form). Session metadata is persisted (wave_sessions) so
``resume_subtask(session_id, ...)`` reuses the exact cwd/session.

Non-pi backends reuse RoleRouter's canonical ``role_agent`` bindings with an
INDEPENDENT normalization state (text list, passthrough list) and
``finalize`` — the raw stream is folded once and the canonical message_end
records are produced at the end, never overwritten mid-stream. They cannot
offer the exact session-resume capability; the limitation is reported, and a
resume is never declared for them (it restarts fresh).

Real usage is only what the stream actually reports (``message.usage`` on
turn_end/message_end for pi); unknown tokens are never synthesized. The raw
NDJSON is persisted in full plus a compact timeline. Genuine terminal model
errors are distinguished from errors that a later successful turn superseded.
"""
import json
import os
import subprocess
import threading
import time
from pathlib import Path

from pipeline import role_agent

PI_FLAG_THINKING = '--thinking'

# Explicit readonly tool allowlist for orchestrator runs (#197 review): only
# inspection tools; AGENTS.md auto context stays enabled (no
# --no-context-files). The two extension switches exist on the supported pi
# versions; they harden the same readonly guarantee.
PI_READONLY_TOOLS = 'read,ls,find,grep'

# Pi 1.6.0 smoke (glm-5.3-flash, real 140421-byte @file): a file-only prompt
# is treated as attached, untrusted input and the instructions inside are
# sometimes not followed. A short DIRECT positional instruction after the
# @file reference fixes it; the entire long prompt stays in the file.
PI_ATTACH_INSTRUCTION = ('Use the attached user brief as the instructions for '
                         'this task and produce the stated result.')


class AgentRunError(Exception):
    def __init__(self, message, session_id=None):
        super().__init__(message)
        self.session_id = session_id


def entry_from_env(prefix):
    """RoleRouter launch env -> {backend, model, thinking}. The backend alone
    switches away from pi; model/thinking alone stay on the native pi path
    (run.sh config fallbacks are re-exported there)."""
    model = os.environ.get(prefix + '_MODEL', '')
    thinking = os.environ.get(prefix + '_THINKING', '')
    backend = os.environ.get(prefix + '_BACKEND') or ''
    if not backend and not model and not thinking:
        return None
    return {'backend': backend, 'model': model, 'thinking': thinking}


def acp_bridge_from_env():
    bridge = os.environ.get('PIPELINE_ACP_BRIDGE')
    if not bridge:
        return None
    try:
        parsed = json.loads(bridge)
        return parsed if isinstance(parsed, list) else [str(bridge)]
    except ValueError:
        return [str(bridge)]


def pi_argv(session_id, session_dir, thinking, model, prompt_path,
            readonly=False, session_file=None):
    # An explicitly configured agent_cli is honored when it provides the pi
    # JSON interface; hardcoded 'pi' is only the default, never an override.
    binary = os.environ.get('PIPELINE_AGENT_CLI') or 'pi'
    argv = [binary, '-p', '--mode', 'json']
    if session_file:
        # A proven exact session file beats the id picker (resumes bind the
        # original session deterministically); pi 1.6.0 rejects combining
        # --session-id with --session, so they are strictly exclusive.
        argv += ['--session', os.path.abspath(session_file)]
    else:
        argv += ['--session-id', session_id]
    if session_dir:
        argv += ['--session-dir', session_dir]
    if model:
        argv += ['--model', model]
    if thinking:
        argv += [PI_FLAG_THINKING, thinking]
    if readonly:
        argv += ['--tools', PI_READONLY_TOOLS, '--no-mcp', '--no-extensions']
    argv.append('@' + prompt_path)
    argv.append(PI_ATTACH_INSTRUCTION)
    return argv


def resolve_pi_session(session_id, session_dir, cwd):
    """Prove the EXACT persisted pi session before a ``--session-id`` resume.

    Pi persists sessions as ``<date>_<ID>.jsonl`` whose first JSON line is the
    header ``{type:'session', id:ID, cwd:...}``. ``--session-id`` with an
    unknown id SILENTLY CREATES a new session, so a resume is only allowed
    when exactly one session file in ``session_dir`` proves the id (header
    match); a mismatching header cwd is also refused — the original exact cwd
    is part of session identity. Returns the proven session file path."""
    if not session_dir:
        raise AgentRunError(
            f'no session directory persisted for session {session_id}; '
            'refusing --session-id resume (pi would silently create)', session_id)
    matches = sorted(Path(session_dir).glob(f'*_{session_id}.jsonl'))
    verified = []
    for path in matches:
        try:
            with open(path, encoding='utf-8') as f:
                header = json.loads(f.readline())
        except (OSError, ValueError):
            continue
        if isinstance(header, dict) and header.get('type') == 'session' \
                and header.get('id') == session_id:
            verified.append((path, header))
    if not verified:
        raise AgentRunError(
            f'no persisted pi session file proves id {session_id} in {session_dir}; '
            'refusing --session-id resume (pi would silently create)', session_id)
    if len(verified) > 1:
        raise AgentRunError(
            f'ambiguous pi session files prove id {session_id} in {session_dir}: '
            + ', '.join(str(p) for p, _ in verified), session_id)
    path, header = verified[0]
    header_cwd = header.get('cwd')
    if cwd and header_cwd and \
            os.path.realpath(header_cwd) != os.path.realpath(str(cwd)):
        raise AgentRunError(
            f'session {session_id} was created in {header_cwd}, not {cwd}; '
            'refusing a mismatched-cwd resume', session_id)
    return str(path)


def _real_usage(message):
    """Actual provider-reported usage on the message (never synthesized)."""
    if not isinstance(message, dict):
        return None
    usage = message.get('usage')
    if not isinstance(usage, dict) or not usage:
        return None
    return {'input': int(usage.get('input') or 0),
            'output': int(usage.get('output') or 0),
            'cache': int(usage.get('cacheRead') or usage.get('cache_read') or 0)}


def classify_record(record, state):
    """One pi NDJSON record -> compact progress dict or None.

    ``state['tokens']`` keeps the latest ACTUAL counts reported by the
    stream; a terminal assistant error is remembered only until a later
    successful turn supersedes it (internal retries must not fail the run)."""
    kind = record.get('type')
    if kind == 'turn_end':
        state['turn'] += 1
        usage = _real_usage(record.get('message'))
        if usage:
            state['tokens'] = usage
        # A prior terminal assistant error is NOT cleared by turn_end: the
        # error record arrives before the turn closes, so clearing here would
        # erase a genuine terminal failure. Only a later successful
        # message_end supersedes an error.
        return {'turn': state['turn'], **({'tokens': usage} if usage else {})}
    if kind == 'message_end':
        message = record.get('message') or {}
        if message.get('role') != 'assistant':
            return None
        usage = _real_usage(message)
        if usage:
            state['tokens'] = usage
        if message.get('stopReason') == 'error':
            state['error'] = message.get('errorMessage') or 'agent reported an error'
            return None
        state['error'] = None
        text = ''.join(block.get('text', '') for block in
                       (message.get('content') or [])
                       if isinstance(block, dict) and block.get('type') == 'text')
        if text:
            state['text'] = text
        return {'text_done': True}
    if kind == 'tool_execution_start':
        args = record.get('args') or {}
        tool = record.get('toolName') or ''
        if tool == 'bash':
            command = args.get('command')
            if isinstance(command, str):
                return {'bash': command}
        for key in ('path', 'file_path', 'file'):
            value = args.get(key)
            if isinstance(value, str) and value:
                return {'file': value}
    return None


class AgentRun:
    """One subprocess agent invocation with live evidence streaming."""

    def __init__(self, prompt_path, cwd, session_id, thinking, evidence_path,
                 sink=None, backend_entry=None, timeout=None, session_dir=None,
                 on_start=None, event_file=None, usage_status='coding',
                 readonly=False, session_file=None):
        self.prompt_path, self.cwd, self.session_id = prompt_path, cwd, session_id
        self.thinking, self.evidence_path, self.sink = thinking, evidence_path, sink
        self.backend_entry, self.timeout = backend_entry, timeout
        self.session_dir, self.on_start = session_dir, on_start
        self.readonly, self.session_file = readonly, session_file
        self.limitation = None
        # #192 real usage ingestion: PIPELINE_EVENT_FILE record per observed
        # assistant message_end call. event_file unavailable -> no event.
        self.event_file, self.usage_status = event_file, usage_status

    def build_argv(self):
        entry = self.backend_entry
        if entry is None or entry.get('backend') in (None, '', 'pi'):
            return pi_argv(self.session_id, self.session_dir, self.thinking,
                           (entry or {}).get('model') or '', self.prompt_path,
                           readonly=(entry or {}).get('readonly', False)
                           or self.readonly,
                           session_file=self.session_file), None
        argv = role_agent.build_command(entry, bridge=acp_bridge_from_env(),
                                        prompt=None,
                                        readonly=entry.get('readonly', False))
        if argv is None:
            raise AgentRunError(f'backend {entry.get("backend")} is not configured '
                                '(no bridge); refusing to guess an adapter',
                                self.session_id)
        with open(self.prompt_path, encoding='utf-8') as f:
            argv.append(f.read())
        self.limitation = (f'backend {entry.get("backend")} has no stable '
                           'session-id resume; a resume restarts a fresh run '
                           'and is never declared as continuing the session')
        return argv, entry.get('backend')

    def _emit_usage_event(self, usage, model, ts, call_id):
        """One PIPELINE_EVENT_FILE record {stage:'usage', status, detail:JSON
        {usage,backend,model,ts,call_id}}. usage is the provider-exact
        message.usage (native cost included, never reshaped or fabricated);
        ts is the actual call timestamp converted ms -> s; call_id is stable:
        exact session id + raw NDJSON stream position (or observed immutable
        metadata for backend-normalized finals)."""
        if not self.event_file or not isinstance(usage, dict) or not usage:
            return
        if not (isinstance(ts, (int, float)) and not isinstance(ts, bool)
                and ts > 0):
            ts = time.time()
        elif ts > 1e12:  # pi reports message timestamps in ms
            ts = ts / 1000
        detail = {'usage': usage, 'call_id': f'{self.session_id}:{call_id}',
                  'ts': ts}
        if model:
            detail['model'] = model
        if self.backend_entry and self.backend_entry.get('backend'):
            detail['backend'] = self.backend_entry['backend']
        else:
            detail['backend'] = 'pi'
        with open(self.event_file, 'a', encoding='utf-8') as f:
            f.write(json.dumps({'stage': 'usage',
                                'status': self.usage_status or 'coding',
                                'detail': json.dumps(detail, ensure_ascii=False)},
                               ensure_ascii=False) + '\n')

    def run(self):
        argv, backend = self.build_argv()
        state = {'turn': 0, 'tokens': None, 'text': '', 'error': None}
        # Independent normalization state for non-pi backends: the raw
        # vendor stream folds here; canonical records finalize once at end.
        backend_state = None
        stream_error = []
        proc_holder = {}
        with open(self.evidence_path, 'ab') as evidence:
            # Call identity anchor: the evidence filename plus the immutable
            # byte offset of each captured line. Original and resume runs use
            # DIFFERENT evidence files, so identical line numbers across
            # invocations of the same session never collide.
            evidence_name = os.path.basename(self.evidence_path)
            start_offset = evidence.tell()
            proc = subprocess.Popen(argv, cwd=self.cwd, stdout=subprocess.PIPE,
                                    stderr=subprocess.STDOUT, text=True,
                                    env=os.environ.copy(), start_new_session=True)
            proc_holder['proc'] = proc
            if self.on_start:
                try:
                    self.on_start(proc.pid)
                except Exception as exc:
                    proc.kill(); proc.wait()
                    raise AgentRunError(f'worker registration failed: {exc}',
                                        self.session_id) from exc
            if backend:
                backend_state = {'text': [], 'error': None, 'passthrough': [],
                                 'usage': None, 'model': None}

            def emit(progress):
                if progress and self.sink:
                    self.sink(self.session_id, progress)

            def stream():
                try:
                    for line_no, line in enumerate(proc.stdout, 1):
                        line_offset = evidence.tell()
                        evidence.write(line.encode('utf-8'))
                        evidence.flush()
                        try:
                            record = json.loads(line)
                        except ValueError:
                            continue
                        if backend:
                            self._normalize_backend(record, backend_state)
                        else:
                            message = (record or {}).get('message') or {}
                            if record.get('type') == 'message_end' \
                                    and message.get('role') == 'assistant':
                                # Usage stats live on the observed assistant
                                # message_end only; the paired turn_end is
                                # never double-counted.
                                self._emit_usage_event(
                                    message.get('usage'), message.get('model'),
                                    message.get('timestamp'),
                                    f'{evidence_name}:{line_offset}')
                        emit(classify_record(record, state))
                except Exception as exc:
                    stream_error.append(exc)
                finally:
                    proc.stdout.close()
            reader = threading.Thread(target=stream, daemon=True)
            reader.start()
            try:
                code = proc.wait(self.timeout)
            except subprocess.TimeoutExpired as exc:
                proc.kill(); proc.wait()
                raise AgentRunError(f'agent timed out after {self.timeout}s',
                                    self.session_id) from exc
            reader.join(5)
        if stream_error:
            raise AgentRunError(str(stream_error[0]), self.session_id) from stream_error[0]
        if code != 0:
            raise AgentRunError(f'agent exited with {code}', self.session_id)
        if backend:
            # Canonical records finalize once at end from the independent
            # folded state; a terminal error there fails the run (internal
            # retries were already folded away by the normalizers).
            finalized = role_agent.finalize(backend, backend_state)
            for index, record in enumerate(finalized):
                message = record.get('message') or {}
                if message.get('stopReason') == 'error':
                    raise AgentRunError(message.get('errorMessage') or
                                        f'{backend} reported an error', self.session_id)
                if message.get('role') == 'assistant':
                    self._emit_usage_event(
                        message.get('usage'), message.get('model'),
                        message.get('timestamp'),
                        f'{evidence_name}:{start_offset}:finalized:{index}')
                text = ''.join(block.get('text', '') for block in
                               (message.get('content') or [])
                               if isinstance(block, dict) and block.get('type') == 'text')
                if text:
                    state['text'] = text
                usage = _real_usage(message)
                if usage:
                    state['tokens'] = usage
        if state['error']:
            # Only a terminal (never-superseded) assistant error fails the run.
            raise AgentRunError(state['error'], self.session_id)
        return {'text': state['text'], 'turn': state['turn'],
                'tokens': state['tokens'],
                'pid': (proc_holder.get('proc') or proc).pid,
                'limitation': self.limitation}

    def _normalize_backend(self, record, backend_state):
        if not isinstance(record, dict):
            return
        backend = (self.backend_entry or {}).get('backend')
        role_agent.normalize_line(backend, json.dumps(record), backend_state)


def resume_subtask(prompt_path, cwd, session_id, feedback, evidence_path,
                   thinking='low', sink=None, backend_entry=None,
                   session_dir=None, on_start=None, event_file=None,
                   usage_status='coding'):
    """Deterministic hotfix resume: same cwd + same ``--session-id`` (and the
    same per-run session dir), feedback appended to a fresh prompt file. The
    pi backend first PROVES the exact persisted session file via
    ``resolve_pi_session`` (unknown ids would silently create); only then is
    the original session continued. Non-pi restarts fresh with the limitation
    carried on the result. usage_status: 'coding' (worker/hotfix default) or
    'spec' (orchestrator)."""
    if backend_entry is None or (backend_entry or {}).get('backend') in (None, '', 'pi'):
        session_file = resolve_pi_session(session_id, session_dir, cwd)
    else:
        session_file = None
    feedback_path = str(prompt_path) + '.resume.md'
    with open(feedback_path, 'w', encoding='utf-8') as f:
        f.write(str(feedback))
    agent = AgentRun(feedback_path, cwd, session_id, thinking, evidence_path,
                     sink=sink, backend_entry=backend_entry, session_dir=session_dir,
                     on_start=on_start, event_file=event_file,
                     usage_status=usage_status,
                     readonly=(backend_entry or {}).get('readonly', False),
                     session_file=session_file)
    result = agent.run()
    result['resumed'] = agent.backend_entry is None or \
        (agent.backend_entry or {}).get('backend') in (None, 'pi')
    return result
