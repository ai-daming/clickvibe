"""Structured Wave plan parsing and validation (#197).

The orchestrator must return one JSON object:

    {
      "contract": "<fingerprint text of the accepted contract>",
      "waves": [
        {"index": 1, "chunks": [
          {"id": "w1-schema", "title": "...",
           "files": ["daemon/pipeline/x.py"], "max_lines": 200,
           "thinking": "low", "barrier": true,
           "instructions": "..."},
          ...]},
        ...
      ]
    }

Validation is strict and deterministic — the executor refuses to guess:

- chunk ids unique across the whole plan (stable resume identity)
- ≤ 2 files per chunk, ≤ 400 declared lines
- ``thinking`` ∈ {low, medium, high}
- files are normalized repo-relative paths (no absolute, no ``..``, unique
  inside a wave — parallel chunks must not share path ownership)
- wave 1 must carry the contract/signature/schema barrier: at least one
  chunk flagged ``barrier: true``
"""
import re

THINKING_LEVELS = ('low', 'medium', 'high')
MAX_FILES_PER_CHUNK = 2
MAX_LINES_PER_CHUNK = 400


class WavePlanError(Exception):
    """Plan rejected; the message names the exact rule that failed."""


def _require(condition, message):
    if not condition:
        raise WavePlanError(message)


def normalize_path(raw):
    """Normalized repo-relative path or None (never guess)."""
    if not isinstance(raw, str) or not raw.strip():
        return None
    if '\\' in raw:
        return None  # backslash paths are never valid repo-relative declarations
    path = raw.strip()
    if path.startswith('/') or re.match(r'^[A-Za-z]:', path):
        return None
    parts = []
    for part in path.split('/'):
        if part in ('', '.'):
            continue
        if part == '..':
            return None
        parts.append(part)
    return '/'.join(parts) or None


def parse_chunk(raw, wave_index, seen_ids):
    where = f'wave {wave_index} chunk'
    _require(isinstance(raw, dict), f'{where} must be an object')
    chunk_id = raw.get('id')
    _require(isinstance(chunk_id, str) and re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._-]*', chunk_id or ''),
             f'{where} id must be [A-Za-z0-9][A-Za-z0-9._-]*')
    _require(chunk_id not in seen_ids, f'duplicate chunk id {chunk_id!r}')
    seen_ids.add(chunk_id)
    title = raw.get('title') or chunk_id
    _require(isinstance(title, str), f'{where} {chunk_id} title must be a string')
    files_raw = raw.get('files')
    _require(isinstance(files_raw, list) and files_raw,
             f'chunk {chunk_id} must declare a non-empty files list')
    files = []
    for item in files_raw:
        path = normalize_path(item)
        _require(path is not None,
                 f'chunk {chunk_id} file {item!r} is not a normalized repo-relative path')
        _require(path not in files, f'chunk {chunk_id} lists {path} twice')
        files.append(path)
    _require(len(files) <= MAX_FILES_PER_CHUNK,
             f'chunk {chunk_id} declares {len(files)} files; max {MAX_FILES_PER_CHUNK}')
    max_lines = raw.get('max_lines')
    _require(type(max_lines) is int and 0 < max_lines <= MAX_LINES_PER_CHUNK,
             f'chunk {chunk_id} max_lines must be 1..{MAX_LINES_PER_CHUNK}')
    thinking = raw.get('thinking')
    _require(thinking in THINKING_LEVELS,
             f'chunk {chunk_id} thinking must be one of {list(THINKING_LEVELS)}')
    instructions = raw.get('instructions')
    _require(isinstance(instructions, str) and instructions.strip(),
             f'chunk {chunk_id} must carry non-empty instructions')
    barrier = raw.get('barrier') is True
    expects_no_change = raw.get('expects_no_change') is True
    return {'id': chunk_id, 'title': title, 'files': files, 'max_lines': max_lines,
            'thinking': thinking, 'instructions': instructions, 'barrier': barrier,
            'expects_no_change': expects_no_change}


def parse_wave(raw, index, seen_ids):
    _require(isinstance(raw, dict), f'wave {index} must be an object')
    declared = raw.get('index')
    _require(declared is None or declared == index,
             f'wave index mismatch: expected {index}, got {declared!r}')
    chunks_raw = raw.get('chunks')
    _require(isinstance(chunks_raw, list) and chunks_raw,
             f'wave {index} must contain a non-empty chunks list')
    owner = {}
    chunks = []
    for item in chunks_raw:
        chunk = parse_chunk(item, index, seen_ids)
        for path in chunk['files']:
            previous = owner.get(path)
            _require(previous is None,
                     f'wave {index}: path {path} is owned by both {previous} '
                     f'and {chunk["id"]}; parallel chunks must not overlap')
            owner[path] = chunk['id']
        chunks.append(chunk)
    return {'index': index, 'chunks': chunks}


def parse_plan(document):
    """Validate a plan document; returns the normalized plan dict."""
    _require(isinstance(document, dict), 'plan must be a JSON object')
    contract = document.get('contract')
    _require(isinstance(contract, str) and contract.strip(),
             'plan must carry the accepted contract text (fingerprint barrier)')
    waves_raw = document.get('waves')
    _require(isinstance(waves_raw, list) and waves_raw, 'plan must contain a waves list')
    seen_ids = set()
    waves = [parse_wave(item, i + 1, seen_ids) for i, item in enumerate(waves_raw)]
    _require(any(chunk['barrier'] for chunk in waves[0]['chunks']),
             'wave 1 must contain a barrier chunk (contract/signature/schema stubs)')
    return {'contract': contract, 'waves': waves}


def extract_plan(text):
    """Extract the outermost JSON object from assistant text (no guessing:
    raises WavePlanError when no complete object is present)."""
    start = text.find('{')
    if start < 0:
        raise WavePlanError('assistant text contains no JSON object')
    depth = 0
    in_string = False
    escape = False
    for i in range(start, len(text)):
        char = text[i]
        if in_string:
            if escape:
                escape = False
            elif char == '\\':
                escape = True
            elif char == '"':
                in_string = False
            continue
        if char == '"':
            in_string = True
        elif char == '{':
            depth += 1
        elif char == '}':
            depth -= 1
            if depth == 0:
                import json
                try:
                    return parse_plan(json.loads(text[start:i + 1]))
                except ValueError as exc:
                    raise WavePlanError(f'plan JSON is invalid: {exc}') from exc
    raise WavePlanError('plan JSON object is truncated')
