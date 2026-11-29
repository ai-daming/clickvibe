"""Repo-level RoleRouter (#191 config half).

Per-role backend/model/thinking routing for the four pipeline roles
``intake / orchestrator / worker / reviewer`` with a
global → node → canonical-repo inheritance chain:

- **global**: service-config stanzas ``role_models`` and ``merge_policy``
  (shared deployment defaults); absent roles fall back to the legacy project
  settings (``agent_cli`` / ``spec_model`` / ``coding_model`` /
  ``review_model``), mapped Spec→orchestrator, coding→worker, review→reviewer,
  intent/summary→intake.
- **node**: service-config stanzas ``node_role_models`` and
  ``node_merge_policy`` (override for this node; the policy sits between
  repo and global in the merge-policy chain repo > node > global > legacy
  > default).
- **repo**: durable SQLite overrides written through
  ``PUT /api/v1/repos/{owner}/{repo}/config`` (full replacement: a role entry
  that is ``null`` or omitted clears the repo override for that role and the
  chain falls back to node → global). Settings survive daemon restarts and are
  hot at the next execution launch (Spec/loop/intake calls resolve the
  effective entry at launch time; a running process is never reconfigured).

Only **explicitly** configured roles (node/global/repo layers) change the
launch argv; a role that is only covered by legacy settings keeps the exact
legacy execution path. Effective ``model`` is always a string — ``""`` means
backend default without inventing a model.

The backend catalog reports only what the node can actually use
(``GET /api/v1/node/info`` ``backends``): pi models come from a bounded
cached ``pi --list-models`` discovery; codex/claude availability is the
executable plus the explicitly configured model IDs (reported as settings,
not probed); acp requires the explicitly configured bridge; dsh is not
supported by the standalone daemon and is always reported unavailable
regardless of any forwarding flag.

Reservations for the follow-up chunk: repo ``auto_discovery.poll_seconds``
is persisted and surfaced but discovery polling cadence remains the global
setting; non-``pi`` role routing executes through ``pipeline/role_agent.py``.
"""
import hashlib
import json
import sqlite3
import threading
from contextlib import closing
from pathlib import Path

from pipeline.backend_catalog import (BACKENDS, RoleConfigError,
                                      BackendCatalog)

__all__ = ['BACKENDS', 'RoleConfigError', 'RepoConfigChanged', 'BackendCatalog',
           'RoleRouter', 'repo_config_etag']


ROLES = ('intake', 'orchestrator', 'worker', 'reviewer')
MERGE_POLICIES = ('auto-if-green', 'manual')
# run.sh stage -> role (legacy mapping, frozen per contract)
STAGE_ROLES = {'spec': 'orchestrator', 'coding': 'worker', 'review': 'reviewer'}
DEFAULT_THINKING = 'medium'
DEFAULT_MERGE_POLICY = 'manual'


class RepoConfigChanged(Exception):
    """If-Match precondition failed: the stored raw overrides document changed
    under the caller's ETag. The API maps this to 412 ``conflict``; nothing was
    written."""


def repo_config_etag(document):
    """Strong quoted ETag of the raw repo-tier overrides document: lowercase
    64-hex SHA-256 of the canonical sorted JSON (compact separators). An
    absent document hashes canonically as ``{}``."""
    canonical = json.dumps(document if document else {}, ensure_ascii=False,
                           sort_keys=True, separators=(',', ':'))
    return '"%s"' % hashlib.sha256(canonical.encode('utf-8')).hexdigest()

# run.sh reads these env overrides (env wins over the project config file),
# so repo-level settings reach the real pipeline process at launch time.
STAGE_ENV_MODEL = {'spec': 'PIPELINE_SPEC_MODEL', 'coding': 'PIPELINE_CODING_MODEL',
                   'review': 'PIPELINE_REVIEW_MODEL'}
STAGE_ENV_BACKEND = {'spec': 'PIPELINE_SPEC_BACKEND', 'coding': 'PIPELINE_CODING_BACKEND',
                     'review': 'PIPELINE_REVIEW_BACKEND'}
STAGE_ENV_THINKING = {'spec': 'PIPELINE_SPEC_THINKING', 'coding': 'PIPELINE_CODING_THINKING',
                      'review': 'PIPELINE_REVIEW_THINKING'}
LEGACY_MODEL_FIELDS = {'orchestrator': 'spec_model', 'worker': 'coding_model',
                       'reviewer': 'review_model', 'intake': 'spec_model'}


def repo_project_map(config):
    """canonical repo (casefolded keys) -> project settings, first wins."""
    mapping = {}
    for cfg in (config.get('projects') or {}).values():
        for repo in (cfg.get('repositories') or ([cfg['repo']] if cfg.get('repo') else [])):
            mapping.setdefault(repo.casefold(), cfg)
    return mapping


# ---------------------------------------------------------------- input model

def _entry_fields(value, where):
    if not isinstance(value, dict):
        raise RoleConfigError(f'{where} must be an object or null')
    allowed = {'backend', 'model', 'thinking'}
    unknown = set(value) - allowed
    if unknown:
        raise RoleConfigError(f'{where} has unknown fields: {sorted(unknown)}')
    entry = {}
    for field in allowed:
        if field not in value:
            continue
        item = value[field]
        if field == 'backend':
            if item not in BACKENDS:
                raise RoleConfigError(f'{where}.backend must be one of {list(BACKENDS)}')
            entry[field] = item
        elif not isinstance(item, str):
            raise RoleConfigError(f'{where}.{field} must be a string')
        else:
            # "" is allowed for model: backend default without inventing one.
            entry[field] = item.strip()
    if not entry:
        raise RoleConfigError(f'{where} must set at least one of backend/model/thinking')
    return entry


def parse_role_layers(stanza, where):
    """Validate a global/node ``role_models`` stanza into {role: entry}."""
    if stanza is None:
        return {}
    if not isinstance(stanza, dict):
        raise RoleConfigError(f'{where} must be an object')
    layers = {}
    for role, value in stanza.items():
        if role not in ROLES:
            raise RoleConfigError(f'{where} has unknown role {role!r}')
        layers[role] = _entry_fields(value, f'{where}.{role}')
    return layers


def parse_upsert(body):
    """Strict RepoConfigUpsert parsing. Returns only the fields present, so
    storage is exactly what the client sent (full-replacement semantics).
    Empty ``concurrency``/``auto_discovery`` objects compose from the node
    defaults (slots from workers, discovery from project + poll interval)."""
    if not isinstance(body, dict):
        raise RoleConfigError('configuration must be an object')
    unknown = set(body) - {'role_models', 'merge_policy', 'auto_discovery', 'concurrency'}
    if unknown:
        raise RoleConfigError(f'unknown fields: {sorted(unknown)}')
    doc = {}
    if 'role_models' in body:
        raw = body['role_models']
        if not isinstance(raw, dict):
            raise RoleConfigError('role_models must be an object')
        entries = {}
        for role, value in raw.items():
            if role not in ROLES:
                raise RoleConfigError(f'role_models has unknown role {role!r}')
            entries[role] = None if value is None else _entry_fields(value, f'role_models.{role}')
        doc['role_models'] = entries
    if 'merge_policy' in body:
        if body['merge_policy'] not in MERGE_POLICIES:
            raise RoleConfigError(f'merge_policy must be one of {list(MERGE_POLICIES)}')
        doc['merge_policy'] = body['merge_policy']
    if 'auto_discovery' in body:
        raw = body['auto_discovery']
        if not isinstance(raw, dict):
            raise RoleConfigError('auto_discovery must be an object')
        unknown = set(raw) - {'enabled', 'poll_seconds'}
        if unknown:
            raise RoleConfigError(f'auto_discovery has unknown fields: {sorted(unknown)}')
        entry = {}
        if 'enabled' in raw:
            if not isinstance(raw['enabled'], bool):
                raise RoleConfigError('auto_discovery.enabled must be a boolean')
            entry['enabled'] = raw['enabled']
        if 'poll_seconds' in raw:
            if type(raw['poll_seconds']) is not int or raw['poll_seconds'] < 10:
                raise RoleConfigError('auto_discovery.poll_seconds must be an integer >= 10')
            entry['poll_seconds'] = raw['poll_seconds']
        if entry:
            doc['auto_discovery'] = entry
    if 'concurrency' in body:
        raw = body['concurrency']
        if not isinstance(raw, dict) or set(raw) - {'slots'}:
            raise RoleConfigError('concurrency must be an object with optional slots')
        if raw.get('slots') is not None and (type(raw['slots']) is not int or raw['slots'] < 1):
            raise RoleConfigError('concurrency.slots must be a positive integer')
        doc['concurrency'] = ({'slots': raw['slots']} if raw.get('slots') is not None else {})
    return doc


# ---------------------------------------------------------------- persistence

class RepoConfigStore:
    """Durable repo-level overrides in the daemon SQLite database."""

    def __init__(self, db_path, busy_timeout_ms=2000):
        self.path = str(db_path)
        self.busy_timeout_ms = busy_timeout_ms
        with closing(self._connect()) as db:
            db.execute('''CREATE TABLE IF NOT EXISTS repo_configs (
                repo_key TEXT PRIMARY KEY, document TEXT NOT NULL,
                updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')))''')

    def _connect(self):
        db = sqlite3.connect(self.path, timeout=self.busy_timeout_ms / 1000, isolation_level=None)
        db.execute(f'PRAGMA busy_timeout={self.busy_timeout_ms}')
        return db

    def get(self, repo_key):
        with closing(self._connect()) as db:
            row = db.execute('SELECT document FROM repo_configs WHERE repo_key=?',
                             (repo_key,)).fetchone()
        return json.loads(row[0]) if row else {}

    def put(self, repo_key, document, if_match=None):
        """Serialized full replacement; raises sqlite3.OperationalError on a
        concurrent writer so the API can surface 409 conflict.

        With ``if_match`` (quoted strong ETag from repo_config_etag), the
        current raw document is SELECTed on the SAME connection under the
        existing BEGIN IMMEDIATE lock and compared by canonical hash (absent
        document counts as ``{}``); a mismatch raises RepoConfigChanged and
        rolls back without writing. A legacy no-header PUT (if_match=None)
        stays an unconditional full replacement."""
        with closing(self._connect()) as db:
            db.execute('BEGIN IMMEDIATE')
            try:
                if if_match is not None:
                    row = db.execute('SELECT document FROM repo_configs WHERE repo_key=?',
                                     (repo_key,)).fetchone()
                    current = json.loads(row[0]) if row else {}
                    if repo_config_etag(current) != if_match:
                        raise RepoConfigChanged(
                            'etag mismatch; refetch the config and retry')
                db.execute('''INSERT INTO repo_configs(repo_key,document) VALUES(?,?)
                              ON CONFLICT(repo_key) DO UPDATE
                              SET document=excluded.document,
                                  updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now')''',
                            (repo_key, json.dumps(document, ensure_ascii=False)))
                db.execute('COMMIT')
            except Exception:
                db.execute('ROLLBACK')
                raise


# ------------------------------------------------------- backend availability
# BackendCatalog, BACKENDS and RoleConfigError now live in
# pipeline/backend_catalog.py and are re-exported above for callers/tests.
# ------------------------------------------------------------------- resolver

class RoleRouter:
    """Effective role settings with provenance + repo override persistence."""

    def __init__(self, db_path, config, poll_interval_seconds=300, workers=2):
        config = config or {}
        self.global_layer = parse_role_layers(config.get('role_models'), 'role_models')
        self.node_layer = parse_role_layers(config.get('node_role_models'), 'node_role_models')
        if config.get('merge_policy') is not None and \
                config['merge_policy'] not in MERGE_POLICIES:
            raise RoleConfigError('merge_policy must be one of ' + repr(list(MERGE_POLICIES)))
        self.global_policy = config.get('merge_policy')
        if config.get('node_merge_policy') is not None and \
                config['node_merge_policy'] not in MERGE_POLICIES:
            raise RoleConfigError('node_merge_policy must be one of ' + repr(list(MERGE_POLICIES)))
        self.node_policy = config.get('node_merge_policy')
        self.catalog = BackendCatalog(config.get('backends'))
        self.store = RepoConfigStore(db_path)
        self.poll_interval_seconds = poll_interval_seconds
        self.workers = workers
        self._repos = {}           # casefolded -> canonical
        self._repo_project = repo_project_map(config)
        self._legacy_cache = {}
        self._legacy_lock = threading.Lock()

    # -- repo registry -------------------------------------------------------

    def set_repos(self, repos, repo_project=None):
        """Hosted repos, case-insensitive; optional canonical repo -> project map
        for legacy fallback settings (defaults to the configured projects)."""
        seen = {}
        for repo in repos:
            if repo and repo.casefold() not in seen:
                seen[repo.casefold()] = repo
        self._repos = seen
        if repo_project is not None:
            self._repo_project = dict(repo_project)

    def resolve_repo(self, owner, repo):
        """Case-insensitive hosted repo resolution; None when not hosted."""
        return self._repos.get(f'{owner}/{repo}'.casefold())

    def _project_for(self, canonical):
        return self._repo_project.get(canonical.casefold())

    # -- legacy fallback -----------------------------------------------------

    def _legacy(self, canonical):
        """Legacy project settings (agent_cli + *_model + merge_policy)."""
        project = self._project_for(canonical)
        if not project:
            return {}
        path = project.get('config')
        if not path:
            return {}
        try:
            mtime = Path(path).stat().st_mtime
        except OSError:
            return {}
        with self._legacy_lock:
            cached = self._legacy_cache.get(path)
            if cached and cached[0] == mtime:
                return cached[1]
        try:
            settings = json.loads(Path(path).read_text(encoding='utf-8'))
        except (OSError, ValueError):
            settings = {}
        cli = settings.get('agent_cli')
        backend = cli if cli in BACKENDS else 'pi'
        entries = {}
        for role, field in LEGACY_MODEL_FIELDS.items():
            model = settings.get(field)
            entry = {'backend': backend, 'model': '', 'thinking': DEFAULT_THINKING}
            if isinstance(model, str) and model.strip():
                entry['model'] = model.strip()
            entries[role] = entry
        result = {'entries': entries,
                  'merge_policy': settings.get('merge_policy'),
                  'agent_cli': cli}
        with self._legacy_lock:
            self._legacy_cache[path] = (mtime, result)
        return result

    # -- effective resolution ------------------------------------------------

    def _override(self, canonical):
        return self.store.get(canonical.casefold())

    def _resolve_entry(self, canonical, role, override, explicit_only=False):
        """{backend, model, thinking, source} or None when nothing configured.

        Fields inherit from less specific layers down to the legacy project
        settings (source 'global'), so an explicit thinking-only node override
        still runs the legacy codex backend with its legacy model. Source
        provenance is the most specific layer that set at least one field.
        ``explicit_only`` returns the entry only when at least one explicit
        layer (global/node/repo) configured this role; a purely legacy role
        gets None and keeps its exact legacy execution path."""
        repo = (override.get('role_models') or {}).get(role)
        node = self.node_layer.get(role)
        glob = self.global_layer.get(role)
        legacy = (self._legacy(canonical).get('entries') or {}).get(role)
        merged, source = {}, 'global'
        explicit = False
        for layer, name in ((legacy, 'global'), (glob, 'global'), (node, 'node'), (repo, 'repo')):
            if layer:
                merged.update(layer)
                source = name
                if layer is not legacy:
                    explicit = True
        if not merged or (explicit_only and not explicit):
            return None
        return {'backend': merged.get('backend', 'pi'),
                'model': merged.get('model', ''),
                'thinking': merged.get('thinking', DEFAULT_THINKING),
                'source': source}

    def role_entry(self, canonical, role, override=None):
        """Effective entry for one role (used for display and API output)."""
        override = override if override is not None else self._override(canonical)
        return self._resolve_entry(canonical, role, override)

    def explicit_entry(self, canonical, role, override=None):
        """Entry configured only through the explicit node/global/repo layers.
        None means: keep the exact legacy execution path for this role."""
        override = override if override is not None else self._override(canonical)
        return self._resolve_entry(canonical, role, override, explicit_only=True)

    def merge_policy(self, canonical, override=None):
        """Repo override → node policy → global policy → legacy project file
        policy → 'manual'."""
        override = override if override is not None else self._override(canonical)
        if override.get('merge_policy'):
            return override['merge_policy']
        if self.node_policy:
            return self.node_policy
        if self.global_policy:
            return self.global_policy
        legacy = self._legacy(canonical).get('merge_policy')
        if legacy in MERGE_POLICIES:
            return legacy
        return DEFAULT_MERGE_POLICY

    def auto_discovery(self, canonical, override=None):
        """Effective (enabled, poll_seconds). Poll cadence stays the global
        setting; only ``enabled`` is consumed by the discovery worker."""
        override = override if override is not None else self._override(canonical)
        auto = override.get('auto_discovery')
        project = self._project_for(canonical)
        discovery = (project or {}).get('auto_discovery')
        enabled = bool(discovery)
        poll = max(10, int(self.poll_interval_seconds))
        if auto is not None:
            enabled = auto.get('enabled', enabled)
            poll = auto.get('poll_seconds', poll)
        elif auto is None and isinstance(discovery, dict) and \
                isinstance(discovery.get('poll_seconds'), int):
            poll = max(10, discovery['poll_seconds'])
        return {'enabled': enabled, 'poll_seconds': poll}

    def auto_discovery_enabled(self, repo):
        """Per-repo consumption hook for the discovery worker."""
        canonical = self._repos.get(str(repo).casefold())
        if canonical is None:
            return False
        return self.auto_discovery(canonical)['enabled']

    def slot_caps(self):
        """Repo -> slot overrides for the scheduler (explicit overrides only;
        repos without an override use the node-wide worker limit)."""
        caps = {}
        for casefolded, canonical in self._repos.items():
            slots = (self._override(canonical).get('concurrency') or {}).get('slots')
            if slots:
                caps[casefolded] = slots
        return caps

    def effective(self, canonical, override=None):
        """Contract-shaped RepoConfig with provenance for every role."""
        override = override if override is not None else self._override(canonical)
        entries = {}
        for role in ROLES:
            entry = self.role_entry(canonical, role, override=override)
            entries[role] = entry or {'backend': 'pi', 'model': '',
                                      'thinking': DEFAULT_THINKING, 'source': 'global'}
        return {'role_models': entries,
                'merge_policy': self.merge_policy(canonical, override=override),
                'auto_discovery': self.auto_discovery(canonical, override=override),
                'concurrency': {'slots': (override.get('concurrency') or {}).get('slots')
                                         or int(self.workers)}}

    def effective_with_overrides(self, canonical, document=None):
        """Contract RepoConfig computed from ONE actual raw snapshot
        ``document`` (repo-tier overrides), with that exact raw document
        exposed under ``overrides`` (response-only; never part of the PUT
        schema)."""
        document = document if document is not None else self.store.get(canonical.casefold())
        config = self.effective(canonical, override=document)
        config['overrides'] = document
        return config

    # -- API operations --------------------------------------------------------

    def get_config(self, owner, repo):
        canonical = self.resolve_repo(owner, repo)
        if canonical is None:
            return None
        # One actual snapshot binds the effective values and the raw overrides.
        return self.effective_with_overrides(canonical)

    def put_config(self, owner, repo, body, if_match=None):
        """Strict full replacement; returns (canonical, effective_config) or
        (None, None) for an unhosted repo. With ``if_match`` a stale document
        raises RepoConfigChanged (API maps to 412); sqlite3.OperationalError
        on a concurrent writer maps to 409. The response effective config is
        computed from the COMMITTED document."""
        canonical = self.resolve_repo(owner, repo)
        if canonical is None:
            return None, None
        document = parse_upsert(body)
        self.store.put(canonical.casefold(), document, if_match=if_match)
        # Response is computed from the EXACT document just committed — never a
        # store re-read, which could observe another accepted writer.
        return canonical, self.effective_with_overrides(canonical, document=document)

    # -- runtime launch hooks --------------------------------------------------

    def launch_env(self, canonical, stages):
        """Env overrides for the pipeline process launched for ``stages``.

        One SQLite snapshot per launch; only explicitly configured roles are
        routed (a legacy-only role keeps the exact legacy argv, including an
        arbitrary agent_cli path). A resolved acp role without a bridge is an
        error, never a fallback to pi. Merge policy env is emitted when the
        policy was explicitly set at repo, node or global level, so an
        explicit repo ``manual`` (or a node policy) reaches run.sh even when
        the default is manual.
        Returns {} without explicit routing. Resolution errors propagate."""
        if canonical not in self._repos.values() and canonical.casefold() not in self._repos:
            return {}
        override = self._override(canonical)  # one snapshot per launch
        env = {}
        for stage in stages:
            role = STAGE_ROLES.get(stage)
            if not role:
                continue
            entry = self.explicit_entry(canonical, role, override=override)
            if not entry:
                continue
            if entry['backend'] == 'acp':
                bridge=self.acp_bridge()
                if not bridge:
                    raise RoleConfigError(
                        f'role {role} routes to acp but no bridge is configured')
                env['PIPELINE_ACP_BRIDGE']=bridge
            elif entry['backend'] == 'dsh':
                # Explicit dsh is unsupported by the standalone daemon: reject
                # the launch loudly, never fall through to a legacy backend.
                raise RoleConfigError(
                    f'role {role} routes to dsh, which the standalone daemon cannot execute')
            env[STAGE_ENV_BACKEND[stage]] = entry['backend']
            env[STAGE_ENV_MODEL[stage]] = entry['model']
            env[STAGE_ENV_THINKING[stage]] = entry['thinking']
        if override.get('merge_policy') or self.node_policy or self.global_policy:
            env['PIPELINE_MERGE_POLICY'] = self.merge_policy(canonical, override=override)
        return env

    def routed_command(self, entry, readonly=False):
        """Wrapper argv (role_agent CLI) for an explicit entry; the wrapper
        executes the backend and normalizes its output into the canonical pi
        message_end stream (intake parsing relies on it). None keeps the
        pi-native legacy argv only for an unconfigured role; an explicitly
        configured pi role is routed so model/thinking apply. Explicit dsh is
        rejected (no real-model fallback)."""
        if not entry:
            return None
        backend = entry.get('backend')
        if backend is None:
            return None
        if backend == 'dsh':
            raise RoleConfigError('dsh role routing is unsupported in the standalone daemon')
        if backend == 'acp' and not self.acp_bridge():
            raise RoleConfigError('intake routes to acp but no bridge is configured')
        return self.role_agent_command(entry, readonly=readonly)

    def role_agent_command(self, entry, readonly=False):
        """role_agent CLI argv executing ``entry`` with normalized pi output."""
        import sys
        from pipeline import role_agent
        argv=[sys.executable,role_agent.__file__,'--backend',entry['backend']]
        if entry.get('model'): argv+=['--model',entry['model']]
        if entry.get('thinking'): argv+=['--thinking',entry['thinking']]
        if entry['backend']=='acp':
            argv+=['--bridge',self.acp_bridge()]
        if readonly: argv+=['--readonly']
        return argv

    def acp_bridge(self):
        """Explicitly configured acp bridge command, or None."""
        bridge = (self.catalog.options.get('acp') or {}).get('bridge')
        return bridge.strip() if bridge and bridge.strip() else None

    def intake_entry(self, canonical, override=None):
        """Explicit intake-role entry for intent/summary routing; None keeps
        the inherited legacy intake path."""
        return self.explicit_entry(canonical, 'intake', override=override)

    def repo_for_issue(self, settings, issue):
        """Canonical repo for a launch: explicit owner/repo in the issue ref,
        else the project default repository."""
        if '#' in issue and '/' in issue.rsplit('#', 1)[0]:
            return issue.rsplit('#', 1)[0]
        for key in ('default_repository', 'repo'):
            if settings.get(key):
                return settings[key]
        repos = settings.get('repositories') or []
        return repos[0] if repos else None
