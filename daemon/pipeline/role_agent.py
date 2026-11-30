"""Explicit per-role backend adapters (#191).

run.sh and the intake calls route a stage to its configured backend through
this module. Supported locally:

- ``pi``    — native; the legacy argv is used verbatim (no wrapper).
- ``codex`` — ``codex exec --json [-m model] [-c model_reasoning_effort=...]``
              (plus ``--sandbox read-only`` for read-only intake stages).
- ``claude``— ``claude -p --output-format stream-json --verbose [--model ...]
              [--effort ...]`` (plus ``--permission-mode plan`` and an explicit
              read-only tool allowlist for intake stages).
- ``acp``   — only through the explicitly configured bridge command from the
              daemon config (``backends.acp.bridge``); the bridge is expected
              to speak the canonical pi event stream. There is never a
              fallback to pi.

Non-pi backends must normalize their completed assistant output and errors
into the canonical pi ``message_end`` NDJSON stream the legacy shell consumes:

    {"type":"message_end","message":{"role":"assistant",
     "stopReason":"stop","content":[{"type":"text","text":"..."}}]}

    {"type":"message_end","message":{"role":"assistant",
     "stopReason":"error","errorMessage":"..."}}}
"""
import json
import subprocess
import sys

CLAUDE_READONLY_TOOLS = 'Read,Grep,Glob'
PI_TOOLS = 'read,grep,find,ls'


def build_command(entry, bridge=None, readonly=False, prompt=None):
    """Backend argv for an explicit role entry; None only for an unconfigured
    entry. ``entry`` is {backend, model, thinking} with model/thinking possibly
    empty (= backend default). ``bridge`` is required for acp; without it acp
    is unavailable and the caller must not run anything. ``--`` precedes the
    positional prompt so option-like prompts are never parsed as arguments."""
    backend = entry.get('backend') or 'pi'
    model = entry.get('model') or ''
    thinking = entry.get('thinking') or ''
    argv = None
    if backend == 'pi':
        # Explicit pi routing: actual pi command with model/thinking (the
        # unset legacy branch keeps the old AGENT_CLI argv byte-for-byte).
        argv = ['pi', '-p', '--mode', 'json']
        if readonly:
            argv += ['--tools', PI_TOOLS]
        argv += ['--no-session', '--no-extensions', '--no-skills',
                 '--no-context-files', '--no-mcp']
        if model:
            argv += ['--model', model]
        if thinking:
            argv += ['--thinking', thinking]
    elif backend == 'codex':
        argv = ['codex', 'exec', '--json']
        if model:
            argv += ['-m', model]
        if thinking:
            argv += ['-c', f'model_reasoning_effort={thinking}']
        if readonly:
            argv += ['--sandbox', 'read-only']
        argv += ['--']
    elif backend == 'claude':
        argv = ['claude', '-p', '--output-format', 'stream-json', '--verbose']
        if model:
            argv += ['--model', model]
        if thinking:
            argv += ['--effort', thinking]
        if readonly:
            argv += ['--permission-mode', 'plan', '--tools', CLAUDE_READONLY_TOOLS]
        argv += ['--']
    elif backend == 'acp':
        if not bridge:
            return None  # no configured bridge: acp stays unavailable
        argv = list(bridge) if isinstance(bridge, list) else [bridge]
        if model:
            argv += ['--model', model]
        if thinking:
            argv += ['--thinking', thinking]
        argv += ['--']
    if argv is not None and prompt is not None:
        argv.append(prompt)
    return argv


def _norm_int(value):
    """Non-negative int (bool excluded); None keeps absent/invalid absent."""
    if isinstance(value, int) and not isinstance(value, bool) and value >= 0:
        return value
    return None


def _canonical_usage(input_tokens=None, output_tokens=None, cache_read=None,
                     cache_write=None, cost_usd=None):
    """Provider usage → canonical usage dict; absent/invalid fields stay
    absent (no fake zeros). cost_usd is kept only when explicitly supplied
    (a real 0.0 is preserved)."""
    usage = {}
    for key, value in (('input_tokens', input_tokens),
                       ('output_tokens', output_tokens),
                       ('cacheRead', cache_read),
                       ('cacheWrite', cache_write)):
        number = _norm_int(value)
        if number is not None:
            usage[key] = number
    if isinstance(cost_usd, (int, float)) and not isinstance(cost_usd, bool):
        usage['cost_usd'] = cost_usd
    return usage or None


def _attach_usage(record, state):
    """Attach normalized usage/model to the emitted canonical message."""
    message = record.get('message') or {}
    if state.get('usage'):
        message['usage'] = state['usage']
    if state.get('model'):
        message['model'] = state['model']
    record['message'] = message
    return record


def message_end(text):
    return {'type': 'message_end',
            'message': {'role': 'assistant', 'stopReason': 'stop',
                        'content': [{'type': 'text', 'text': text}]}}


def error_end(message):
    return {'type': 'message_end',
            'message': {'role': 'assistant', 'stopReason': 'error',
                        'errorMessage': message or '模型服务返回错误'}}


def _codex_text(item):
    if not isinstance(item, dict):
        return ''
    if item.get('item_type') == 'agent_message':
        return item.get('text') or ''
    if item.get('type') == 'agent_message':
        return item.get('text') or ''
    return ''


def normalize_codex(line, state):
    """Fold one codex exec --json event; only the LAST agent_message is the
    final answer (intermediate prose must not corrupt an intake JSON)."""
    event = json.loads(line)
    if event.get('type') == 'item.completed':
        text = _codex_text(event.get('item'))
        if text:
            state['text'] = [text]
    elif event.get('type') in ('turn.completed', 'thread.turn.completed',
                               'turn.failed'):
        usage = event.get('usage')
        if isinstance(usage, dict):
            normalized = _canonical_usage(
                input_tokens=usage.get('input_tokens'),
                output_tokens=usage.get('output_tokens'),
                cache_read=usage.get('cached_input_tokens'))
            if normalized:
                state['usage'] = normalized
        model = event.get('model')
        if not model and isinstance(event.get('thread'), dict):
            model = event['thread'].get('model')
        if isinstance(model, str) and model:
            state['model'] = model
        if event.get('type') == 'turn.failed':
            state['error'] = str(event.get('error') or 'codex turn failed')
    elif event.get('type') in ('error', 'thread.error'):
        message = event.get('message') or event.get('error') or 'codex reported an error'
        state['error'] = str(message)


def normalize_claude(line, state):
    event = json.loads(line)
    if event.get('type') == 'assistant':
        message = event.get('message') or {}
        if isinstance(message.get('model'), str) and message.get('model'):
            state['model'] = message['model']
        for block in message.get('content') or []:
            if block.get('type') == 'text' and block.get('text'):
                state['text'].append(block['text'])
    elif event.get('type') == 'result':
        usage = event.get('usage')
        if isinstance(usage, dict):
            normalized = _canonical_usage(
                input_tokens=usage.get('input_tokens'),
                output_tokens=usage.get('output_tokens'),
                cache_read=usage.get('cache_read_input_tokens'),
                cache_write=usage.get('cache_creation_input_tokens'),
                cost_usd=event.get('total_cost_usd'))
            if normalized:
                state['usage'] = normalized
        if event.get('is_error'):
            state['error'] = str(event.get('result') or event.get('subtype') or
                                 'claude reported an error')
        else:
            # The final result is preferred over intermediate assistant prose.
            state['result'] = event.get('result') or '\n'.join(state['text'])


def normalize_passthrough(line, state):
    """ACP bridge output is already canonical pi stream; keep validated dicts."""
    event = json.loads(line)
    if event.get('type') == 'message_end':
        state['passthrough'].append(event)


def normalize_line(backend, line, state):
    if backend == 'codex':
        normalize_codex(line, state)
    elif backend == 'claude':
        normalize_claude(line, state)
    else:
        normalize_passthrough(line, state)


def finalize(backend, state):
    """The canonical message_end records for the completed stream."""
    if backend == 'codex':
        if state.get('error'):
            return [_attach_usage(error_end(state['error']), state)]
        text = '\n'.join(state['text']).strip()
        if not text:
            return [_attach_usage(
                error_end(f'{backend} did not produce a final assistant answer'),
                state)]
        return [_attach_usage(message_end(text), state)]
    if backend == 'claude':
        if state.get('error'):
            return [_attach_usage(error_end(state['error']), state)]
        text = (state.get('result') or '\n'.join(state['text']) or '').strip()
        if not text:
            return [_attach_usage(
                error_end(f'{backend} did not produce a final assistant answer'),
                state)]
        return [_attach_usage(message_end(text), state)]
    if state.get('passthrough'):
        return state['passthrough']
    return [error_end('bridge did not produce a canonical assistant message_end')]


def run_routed(argv_backend, cwd=None):
    """Run the routed backend subprocess and print the canonical NDJSON stream.

    ``argv_backend`` is (backend_argv, backend_name). Returns the child exit
    code; normalization failure or an empty final answer emits an error
    message_end and exits nonzero so the legacy shell reports a model error
    instead of silently continuing."""
    child_argv, backend = argv_backend
    state = {'text': [], 'error': None, 'passthrough': [],
             'usage': None, 'model': None}
    try:
        child = subprocess.Popen(child_argv, cwd=cwd, stdout=subprocess.PIPE,
                                 stderr=subprocess.DEVNULL, stdin=subprocess.DEVNULL, text=True)
    except OSError as exc:
        print(json.dumps(error_end(f'backend launch failed: {exc}'), ensure_ascii=False))
        return 1
    assert child.stdout is not None
    for line in child.stdout:
        line = line.strip()
        if not line:
            continue
        try:
            normalize_line(backend, line, state)
        except ValueError:
            continue  # non-JSON noise is ignored; errors must come as events
    child.stdout.close()
    code = child.wait()
    records = finalize(backend, state)
    for record in records:
        print(json.dumps(record, ensure_ascii=False))
    if code == 0 and records and records[-1].get('message', {}).get('stopReason') == 'error':
        return 1  # empty/error final answer: nonzero even when the child exited 0
    return code


def main(argv=None):
    args, positional = [], []
    raw = list(sys.argv[1:] if argv is None else argv)
    opts = {'--backend': 'backend', '--model': 'model', '--thinking': 'thinking',
            '--bridge': 'bridge', '--prompt-file': 'prompt_file'}
    values, prompt_file, readonly = {}, None, False
    index = 0
    while index < len(raw):
        token = raw[index]
        if token == '--readonly':
            readonly = True
        elif token in opts:
            index += 1
            if index >= len(raw):
                print('ERROR: missing value for ' + token, file=sys.stderr)
                return 2
            values[opts[token]] = raw[index]
        elif token == '--':
            positional.extend(raw[index + 1:])
            break
        else:
            positional.append(token)
        index += 1
    backend = values.get('backend') or 'pi'
    prompt_file = values.get('prompt_file')
    prompt = (' '.join(positional) if positional else None)
    if prompt is None and prompt_file:
        with open(prompt_file, encoding='utf-8') as handle:
            prompt = handle.read()
    entry = {'backend': backend, 'model': values.get('model') or '',
             'thinking': values.get('thinking') or ''}
    bridge = values.get('bridge')
    child_argv = build_command(entry, bridge=bridge, readonly=readonly, prompt=prompt)
    if child_argv is None:
        print(json.dumps(error_end(
            f'{backend} is not available: no explicit bridge configured'),
            ensure_ascii=False))
        return 1
    if backend == 'pi':
        # Native pi stream: run directly, no normalization layer.
        proc = subprocess.run(child_argv, check=False)
        return proc.returncode
    return run_routed((child_argv, backend))


if __name__ == '__main__':
    sys.exit(main())
