"""Backend availability catalog extracted from role_router (unchanged).

Reports only what the node can actually use (``GET /api/v1/node/info``
``backends``): pi models come from a bounded cached ``pi --list-models``
discovery; codex/claude availability is the executable plus the explicitly
configured model IDs (reported as settings, not probed); acp requires the
explicitly configured bridge; dsh is not supported by the standalone daemon
and is always reported unavailable regardless of any forwarding flag.
"""
import json
import shutil
import subprocess
import threading
import time

BACKENDS = ('pi', 'codex', 'claude', 'acp', 'dsh')
CATALOG_TTL = 30.0
PI_DISCOVERY_TIMEOUT = 5


class RoleConfigError(ValueError):
    """Strict contract violation in role configuration input."""


class BackendCatalog:
    """Actual backend/model availability, bounded and cached.

    - pi: executable + models discovered with a bounded cached
      ``pi --list-models`` probe. Discovery is always the source of truth
      (matching the host ``src/config/models.ts`` table parser); a configured
      pi model list may only restrict the discovered IDs, never invent them.
      A failed probe reports no models.
    - codex/claude: executable presence; the model list is the explicitly
      configured profile (settings, not a live discovery).
    - acp: available only with the explicitly configured bridge present.
    - dsh: never available in the standalone daemon — a forwarding flag alone
      is not a working adapter. Unavailable entries carry no models."""
    BINARY = {'pi': 'pi', 'codex': 'codex', 'claude': 'claude'}

    def __init__(self, stanza=None, run=subprocess.run, clock=time.monotonic):
        stanza = stanza or {}
        if not isinstance(stanza, dict):
            raise RoleConfigError('backends must be an object')
        unknown = set(stanza) - set(BACKENDS)
        if unknown:
            raise RoleConfigError(f'backends has unknown entries: {sorted(unknown)}')
        self.options = {}
        for name, value in stanza.items():
            if not isinstance(value, dict):
                raise RoleConfigError(f'backends.{name} must be an object')
            models = value.get('models', [])
            if not isinstance(models, list) or not all(isinstance(m, str) and m for m in models):
                raise RoleConfigError(f'backends.{name}.models must be a list of names')
            bridge = value.get('bridge')
            if bridge is not None and not (isinstance(bridge, str) and bridge.strip()):
                raise RoleConfigError(f'backends.{name}.bridge must be a command string')
            self.options[name] = {'models': list(models),
                                  'bridge': bridge,
                                  'forwarding': bool(value.get('forwarding'))}
        self._run, self._clock = run, clock
        self._lock = threading.Lock()
        self._snapshot = None
        self._at = 0.0

    def snapshot(self):
        with self._lock:
            if self._snapshot is None or self._clock() - self._at > CATALOG_TTL:
                self._snapshot = self._detect()
                self._at = self._clock()
            return [dict(entry) for entry in self._snapshot]

    def _detect(self):
        entries = []
        for name in BACKENDS:
            options = self.options.get(name, {})
            configured = list(options.get('models') or [])
            models, available = [], False
            if name in self.BINARY:
                available = shutil.which(self.BINARY[name]) is not None
                if available:
                    if name == 'pi':
                        # Actual pi discovery wins; a configured list may only
                        # restrict the discovered IDs (unverified overrides
                        # never appear as usable models).
                        discovered = self._discover_pi_models()
                        models = ([m for m in discovered if m in configured]
                                  if configured else discovered)
                    else:
                        # Other CLIs report the configured profile only
                        # (settings, not discovery).
                        models = configured
            elif name == 'acp':
                # ACP only exists behind the explicitly configured bridge.
                bridge = options.get('bridge')
                available = bool(bridge and bridge.strip()) and \
                    shutil.which(bridge.strip().split()[0]) is not None
                if available:
                    models = configured
            # dsh: unavailable in standalone Python; a forwarding flag does
            # not make the adapter work, so it is never reported available.
            entries.append({'name': name, 'models': models, 'available': available})
        return entries

    @staticmethod
    def _parse_pi_list_models(stdout):
        """Parse actual ``pi --list-models`` output into provider/model IDs,
        mirroring the host ``src/config/models.ts`` parser: a table with a
        ``provider model context max-out thinking images`` header and rows like
        ``zai-coding-cn glm-5.3-flash 200K 65.5K yes no``. Header/separator/
        noise lines are skipped, IDs are unique and order-stable. A JSON body
        (legacy compatibility) still parses to bare model names."""
        text = stdout.lstrip()
        if text.startswith('{') or text.startswith('['):
            try:
                payload = json.loads(stdout)
            except ValueError:
                return []
            if isinstance(payload, dict):
                payload = payload.get('models') or []
            names = [m.get('id') if isinstance(m, dict) else m for m in
                     payload if isinstance(payload, list)]
            seen, out = set(), []
            for name in names:
                if isinstance(name, str) and name and name not in seen:
                    seen.add(name)
                    out.append(name)
            return out
        seen, out = set(), []
        for raw in stdout.splitlines():
            line = raw.strip()
            if not line or line.startswith('provider ') or \
                    set(line) <= set('-= '):
                continue
            cols = line.split()
            if len(cols) < 2:
                continue
            provider, model = cols[0], cols[1]
            if not provider or not model or provider.lower() == 'provider':
                continue
            model_id = f'{provider}/{model}'
            if model_id not in seen:
                seen.add(model_id)
                out.append(model_id)
        return out

    def _discover_pi_models(self):
        """Bounded ``pi --list-models`` probe; cached by the snapshot TTL.
        Any probe failure (missing binary output, crash, bad output) reports
        no models — configured names are not invented as fallback."""
        try:
            result = self._run(['pi', '--list-models'], capture_output=True, text=True,
                               timeout=PI_DISCOVERY_TIMEOUT, check=True)
            return self._parse_pi_list_models(result.stdout)
        except (OSError, subprocess.SubprocessError, ValueError, TypeError, AttributeError):
            return []

    def is_available(self, backend):
        entry = next((e for e in self.snapshot() if e['name'] == backend), None)
        return bool(entry and entry['available'])
