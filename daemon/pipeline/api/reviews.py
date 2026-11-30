"""Compact sanitized review-report projection (#198).

Reads the ``review_reports`` table written by the review pipeline and
projects it into the public API shapes:

- a Task-level ``review`` history (Wave scope before any PR; stale Wave/PR
  rounds stay queryable and marked ``historical``),
- an accurate ``pr.review`` metadata block (rounds / verdict / evidence)
  built ONLY from trusted evidence: the exact validated current PR number
  and a valid 40-hex head from either the exact ready #191 candidate at the
  current task revision, or current-revision reports. A prior revision's
  head is never taken as current.

Sanitization contract: only whitelisted keys with typed values survive from
the structured report ``data``. ``unroutable``/``hotfix`` are projected as
lists of sanitized children only — generic nested diagnostic dictionaries
are never passed through. Public Markdown is rendered from the sanitized
projection (with the exact reviewing SHA); the raw JSON/Markdown archives
stay operator-local. Legacy databases without the table, or old task rows
without reports, project nothing.

Gate logic (#191 manual candidates, conditional actions) is untouched: this
module is display-only evidence and never grants an action; an exact ready
candidate stays authoritative over historical records.
"""
import json
import re

# Whitelisted top-level keys of a structured report.
REPORT_KEYS = ('approved', 'findings', 'checks', 'tests', 'contract_acceptance',
               'post_review_drift', 'hold_reason', 'unroutable', 'hotfix')
FINDING_KEYS = ('severity', 'files', 'summary', 'location', 'contract_anchor')
STATUS_KEYS = ('command', 'status', 'exit')
HOTFIX_KEYS = ('session_id', 'chunk', 'resumed', 'head', 'round')
UNROUTABLE_KEYS = ('finding', 'file', 'reason', 'detail')
SCALAR = (str, bool, int, float)

# Legacy store verdict -> contract enum (PullRequest.review.verdict).
VERDICT_FOR_STORE = {'APPROVE': 'approve', 'CHANGES_REQUIRED': 'request_changes',
                     'WAIT': 'unmerged'}

SHA_RE = re.compile(r'^[0-9a-f]{40}$', re.IGNORECASE)


def valid_sha(value):
    return isinstance(value, str) and bool(SHA_RE.fullmatch(value))


def valid_pr_number(value):
    """Accept text/int PR numbers that parse to a positive integer."""
    try:
        number = int(str(value).strip().lstrip('#'))
    except (TypeError, ValueError):
        return None
    return number if number > 0 else None


def contract_verdict(value):
    """Normalize a stored verdict to the contract enum (fallback: lowercase)."""
    if not isinstance(value, str) or not value:
        return None
    return VERDICT_FOR_STORE.get(value.upper(), value.lower())


def safe_report_url(value):
    """Only canonical http/https URLs are public evidence."""
    return value if isinstance(value, str) and value.startswith(('http://', 'https://')) else None


def relative_path(value):
    """Paths are public only in relative form; absolute worktree/artifact
    paths are dropped from the projection."""
    return value if isinstance(value, str) and value and not value.startswith('/') \
        and not value.startswith('\\') and ':' not in value[:3] else None


def _flat_scalars(value):
    """Keep only flat scalar-keyed dicts; nested diagnostics stay local."""
    if not isinstance(value, dict):
        return None
    flat = {k: v for k, v in value.items()
            if isinstance(k, str) and isinstance(v, SCALAR)}
    return flat or None


def sanitize_report(data):
    """Whitelist-project the structured report body; None when nothing safe."""
    if not isinstance(data, dict):
        return None
    out = {}
    approved = data.get('approved')
    if isinstance(approved, bool):
        out['approved'] = approved
    findings_value = data.get('findings')
    findings = []
    for item in findings_value if isinstance(findings_value, list) else []:
        if not isinstance(item, dict):
            continue
        finding = {k: item[k] for k in FINDING_KEYS
                   if isinstance(item.get(k), (str, int)) and item[k] != ''}
        finding.pop('files', None)
        files_value = item.get('files')
        if isinstance(files_value, list):
            relative = [relative_path(f) for f in files_value if isinstance(f, str)]
            relative = [f for f in relative if f]
            if relative:
                finding['files'] = relative
        if finding:
            findings.append(finding)
    if findings:
        out['findings'] = findings
    for key in ('checks', 'tests'):
        value = data.get(key)
        entries = [{k: item[k] for k in STATUS_KEYS if isinstance(item.get(k), (str, int, float))}
                   for item in (value if isinstance(value, list) else [])
                   if isinstance(item, dict)]
        entries = [entry for entry in entries if entry]
        if entries:
            out[key] = entries
    for key in ('contract_acceptance', 'post_review_drift'):
        value = data.get(key)
        # contract_acceptance is a plain string; post_review_drift a list of
        # strings — both projected verbatim. Legacy flat scalar-keyed dicts
        # (old seeded rows) are kept as flat maps; nested diagnostics stay local.
        if isinstance(value, str) and value.strip():
            out[key] = value
        elif isinstance(value, list) and value:
            kept = [v for v in value if isinstance(v, SCALAR) and v != '']
            if kept:
                out[key] = kept
        else:
            flat = _flat_scalars(value)
            if flat is not None:
                out[key] = flat
    if isinstance(data.get('hold_reason'), str) and data['hold_reason']:
        out['hold_reason'] = data['hold_reason']
    for key, allowed in (('unroutable', UNROUTABLE_KEYS), ('hotfix', HOTFIX_KEYS)):
        value = data.get(key)
        actions = value if isinstance(value, list) else \
            (value.get('actions') if isinstance(value, dict) else None)
        # The store's hotfix body is the journal dict {intent,...,actions:[...]}
        # or a legacy bare action list; only the sanitized ACTION list is
        # published — the raw journal body stays operator-local.
        if not isinstance(actions, list):
            continue
        children = []
        for item in actions:
            if not isinstance(item, dict):
                continue
            child = {k: item[k] for k in allowed if isinstance(item.get(k), SCALAR)}
            if child:
                children.append(child)
        if children:
            out[key] = children
    return out or None


def render_public_markdown(sanitized, meta):
    """Deterministic public Markdown from the sanitized projection, so the
    archived report text stays comparable with the structured report while
    raw operator-local archives (worktree/attempt paths) never leave the
    node. Includes the exact reviewing SHA and relative findings."""
    lines = [f"## {meta['title']}",
             f"- verdict: {meta['verdict']} (round {meta['round']})"]
    if meta.get('head'):
        lines.append(f"- reviewed head: `{meta['head']}`")
    if meta.get('wave') is not None:
        lines.append(f"- wave: {meta['wave']}")
    if sanitized.get('approved') is True:
        lines.append('- approved: yes')
    if sanitized.get('hold_reason'):
        lines.append(f"- hold reason: {sanitized['hold_reason']}")
    for finding in sanitized.get('findings', []):
        location = f"（{finding['location']}）" if finding.get('location') else ''
        files = f" files: {', '.join(finding['files'])}" if finding.get('files') else ''
        lines.append(f"- [{finding.get('severity', '?')}] {finding.get('summary', '')}"
                     f"{location}{files}" + (f" anchor: {finding['contract_anchor']}"
                                             if finding.get('contract_anchor') else ''))
    for label in ('checks', 'tests'):
        for entry in sanitized.get(label, []):
            exit_note = f" (exit {entry['exit']})" if isinstance(entry.get('exit'), (int, float)) else ''
            lines.append(f"- {label}: `{entry.get('command', '')}` → {entry.get('status', '?')}{exit_note}")
    acceptance = sanitized.get('contract_acceptance')
    if isinstance(acceptance, str) and acceptance.strip():
        lines.append(f"- 契约验收: {acceptance}")
    for action in sanitized.get('hotfix', []):
        lines.append(f"- 热修: chunk `{action.get('chunk', '?')}` session "
                     f"`{action.get('session_id', '?')}` resumed="
                     f"{action.get('resumed')}"
                     + (f" head `{action['head']}`" if action.get('head') else ''))
    for entry in sanitized.get('unroutable', []):
        lines.append(f"- 无法路由: {entry.get('file', '?')} — {entry.get('reason', '?')}")
    return '\n'.join(lines)


class TaskReviews:
    """Read-only projection of review_reports rows for one node."""

    def __init__(self, store):
        self.store = store

    @staticmethod
    def _has_table(db):
        return bool(db.execute("SELECT 1 FROM sqlite_master WHERE type='table' "
                               "AND name='review_reports'").fetchone())

    # -- signature stamp ---------------------------------------------------

    def stamp(self, db, task_id):
        """Monotonic signature stamp of the task's latest report version.

        Uses the newest row id + its updated_at/version string (repair report
        updates are monotonic), so any new or repaired report changes the
        observed task signature and the published ``task.updated`` SSE event
        prompts DSH to refetch the selected detail. None when no table/rows —
        legacy databases never change their signature because of this."""
        if not self._has_table(db):
            return None
        row = db.execute('SELECT id,updated_at FROM review_reports WHERE task_id=? '
                         'ORDER BY id DESC LIMIT 1', (task_id,)).fetchone()
        if row is None:
            return None
        return f"{row['id']}:{row['updated_at']}"

    # -- trusted current PR resolution ---------------------------------------

    def current_pr(self, db, row, candidate=None):
        """Resolve the trusted current {'number','head','base','contract'} pair.

        Order of authority:
        1. The exact ready #191 candidate whose recorded task revision equals
           the current one and whose pr/head validate (exact match wins over
           any guessed report head).
        2. ``tasks.pr`` / latest trustworthy final evidence number, whose
           head comes ONLY from a current-revision report with a valid SHA.
           A prior revision's head is never taken as current.
        Returns None when nothing is trustworthy — malformed/nonpositive
        numbers and invalid SHAs are rejected, and no PR is invented."""
        if candidate and candidate.get('state') == 'ready_to_merge' \
                and (candidate.get('task_revision') is None
                     or candidate.get('task_revision') == row['revision']):
            number = valid_pr_number(candidate.get('pr'))
            if number is not None and valid_sha(candidate.get('head')):
                return {'number': number, 'head': candidate['head'],
                        'base': candidate.get('base'), 'candidate': True,
                        'contract': candidate.get('contract_digest')}
        number = valid_pr_number(row.get('pr'))
        if number is None or not self._has_table(db):
            return None
        rows = [r for r in db.execute(
            'SELECT pr,head,base,contract,task_revision FROM review_reports '
            'WHERE task_id=? AND scope=? ORDER BY id DESC', (row['id'], 'pr')).fetchall()
            if valid_pr_number(r['pr']) == number and valid_sha(r['head'])
            and r['task_revision'] == row['revision']]
        if not rows:
            return None  # only stale/prior-revision evidence: no current PR
        latest = rows[0]
        return {'number': number, 'head': latest['head'], 'base': latest['base'],
                'candidate': False, 'contract': latest['contract']}

    # -- projection ----------------------------------------------------------

    def history(self, db, task_id, reports=False, current_pr=None, revision=None):
        """Task-level review history; Wave entries first (insertion order),
        then PR rounds. PR entries not matching the trusted current PR, and
        Wave rounds from an older head/task revision, are marked
        ``historical`` — history, never current approval; a canceled/drifted
        latest round keeps its real verdict and never renders green."""
        if not self._has_table(db):
            return []
        rows = db.execute('SELECT * FROM review_reports WHERE task_id=? ORDER BY id',
                          (task_id,)).fetchall()
        trusted_ids = set()
        current_wave_ids = set()
        if current_pr is not None:
            for row in rows:
                if self._trusted(row, current_pr, revision):
                    trusted_ids.add(row['id'])
        waves = {}
        for row in rows:
            if row['scope'] != 'wave':
                continue
            key = row['wave'] if row['wave'] is not None else -1
            waves.setdefault(key, []).append(row)
        for group in waves.values():
            current = next((r for r in reversed(group)
                            if r['task_revision'] == revision and valid_sha(r['head'])), None)
            if current is not None:
                current_wave_ids.add(current['id'])
        entries = []
        for row in rows:
            scope = row['scope'] if row['scope'] in ('wave', 'pr') else None
            if scope is None:
                continue
            try:
                data = json.loads(row['data']) if row['data'] else None
            except ValueError:
                data = None
            sanitized = sanitize_report(data)
            entry = {
                'scope': scope,
                'round': int(row['round'] or 0),
                'verdict': self._verdict(row, sanitized),
                'updated_at': row['updated_at'],
            }
            if scope == 'wave' and row['wave'] is not None:
                entry['wave'] = int(row['wave'])
            if scope == 'pr':
                number = valid_pr_number(row['pr'])
                if number is not None:
                    entry['pr'] = number
            if valid_sha(row['head']):
                entry['head'] = row['head']
            if row['base']:
                entry['base'] = row['base']
            if row['contract']:
                entry['contract'] = row['contract']
            if row['task_revision'] is not None:
                entry['task_revision'] = int(row['task_revision'])
            if scope == 'pr':
                if row['id'] not in trusted_ids:
                    entry['historical'] = True
            elif row['id'] not in current_wave_ids:
                entry['historical'] = True
            if reports:
                if sanitized is not None:
                    entry['report'] = sanitized
                # Public Markdown is generated from the sanitized projection;
                # the raw archive text stays operator-local.
                entry['markdown'] = render_public_markdown(sanitized or {}, {
                    'title': f"Wave {row['wave']} 审查" if scope == 'wave'
                             else f"PR #{valid_pr_number(row['pr'])} 第 {entry['round']} 轮审查",
                    'verdict': entry['verdict'],
                    'round': entry['round'],
                    'head': entry.get('head'),
                    'wave': entry.get('wave'),
                })
            entries.append(entry)
        return entries

    def pr_review(self, db, task_id, current_pr, revision):
        """Contract ``pr.review`` metadata from trusted evidence only.

        ``rounds`` counts the current PR's review attempts (distinct rounds
        through corrective distinct heads at the current revision);
        ``verdict`` comes ONLY from the latest trusted exact head/revision
        record, and ``approve`` additionally requires the structured report
        to carry ``approved: true`` with no drift/hold. Historical rounds
        stay queryable with ``historical: true``. Legacy ``report_url`` is
        preserved only when a safe canonical http/https URL. Returns None
        without trusted evidence — no verdict is ever invented."""
        if current_pr is None or not self._has_table(db):
            return None
        rows = [row for row in db.execute(
            'SELECT * FROM review_reports WHERE task_id=? AND scope=? ORDER BY id DESC',
            (task_id, 'pr')).fetchall()
            if valid_pr_number(row['pr']) == current_pr['number']]
        trusted = [row for row in rows if self._trusted(row, current_pr, revision)]
        if not trusted:
            return None
        # Rounds counts the current PR's review attempts at the current task
        # revision, through the corrective distinct heads; the verdict comes
        # ONLY from the newest record on the exact current head.
        rounds = len({row['round'] for row in rows
                      if valid_sha(row['head']) and revision is not None
                      and row['task_revision'] == revision})
        verdict = self._verdict(trusted[0], sanitize_report(
            json.loads(trusted[0]['data']) if trusted[0]['data'] else None))
        evidence = []
        for row in rows:  # newest first
            try:
                data = json.loads(row['data']) if row['data'] else {}
            except ValueError:
                data = {}
            item = {'sha': row['head'] if valid_sha(row['head']) else '',
                    'verdict': self._verdict(row, sanitize_report(data or None)),
                    'round': int(row['round'] or 0)}
            if row['id'] not in {r['id'] for r in trusted}:
                item['historical'] = True
            summary = data.get('summary') if isinstance(data, dict) else None
            if not isinstance(summary, str):
                findings = data.get('findings') if isinstance(data, dict) else None
                first = findings[0] if isinstance(findings, list) and findings \
                    and isinstance(findings[0], dict) else None
                summary = first and first.get('summary')
            if isinstance(summary, str) and summary:
                item['summary'] = summary[:200]
            report_url = safe_report_url(data.get('report_url')) if isinstance(data, dict) else None
            if report_url:
                item['report_url'] = report_url
            evidence.append(item)
        return {'rounds': rounds, 'verdict': verdict, 'evidence': evidence}

    @staticmethod
    def _verdict(row, sanitized):
        """Contract verdict from a stored row; a stored APPROVE is only
        published as ``approve`` when the structured report truth confirms it
        (approved true, no drift, no hold) — otherwise it downgrades to
        ``request_changes`` instead of rendering green."""
        verdict = contract_verdict(row['verdict'])
        if verdict == 'approve':
            truth = sanitized or {}
            drift = truth.get('post_review_drift')
            if truth.get('approved') is not True or drift or truth.get('hold_reason'):
                return 'request_changes'
        return verdict or 'unmerged'

    @staticmethod
    def _trusted(row, current_pr, revision):
        """Current (non-historical) evidence: exact PR number, valid SHA,
        current task revision and the exact current head. Older corrective
        heads stay queryable as history; they never carry the verdict."""
        if row['scope'] != 'pr' or valid_pr_number(row['pr']) != current_pr['number']:
            return False
        if not valid_sha(row['head']):
            return False
        if revision is not None and row['task_revision'] is not None \
                and row['task_revision'] != revision:
            return False
        if current_pr.get('head') and row['head'] != current_pr['head']:
            return False
        return True
