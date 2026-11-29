"""RoleRouter + repo config API tests (#191 config half)."""
import http.client
import json
import os
import subprocess
import tempfile
import threading
import unittest
from pathlib import Path
from unittest import mock

from pipeline.core import Store
from pipeline.role_router import (RepoConfigChanged, RoleConfigError, RoleRouter,
                                  parse_upsert, repo_config_etag, BackendCatalog)
from pipeline.api import start_control_api
from pipeline.runner import PipelineRunner, RunnerError

TOKEN = 'sekret-token'


def make_router(tmp, extra=None, project_config=None):
    db = str(Path(tmp) / 'daemon.db')
    project = {'repo': 'acme/app', 'gh_config_dir': '/tmp/gh'}
    if project_config is not None:
        path = Path(tmp) / 'project.json'
        path.write_text(json.dumps(project_config), encoding='utf-8')
        project['config'] = str(path)
    config = {'projects': {'p': project}}
    config.update(extra or {})
    router = RoleRouter(db, config, poll_interval_seconds=60, workers=3)
    router.set_repos(['acme/app'])
    return router


class TestUpsertParsing(unittest.TestCase):
    def test_strict_unknown_field(self):
        with self.assertRaises(RoleConfigError):
            parse_upsert({'role_models': {}, 'bogus': 1})

    def test_role_entry_fields(self):
        doc = parse_upsert({'role_models': {'worker': {'backend': 'codex', 'model': 'm1'}}})
        self.assertEqual(doc['role_models']['worker'], {'backend': 'codex', 'model': 'm1'})

    def test_empty_model_means_backend_default(self):
        doc = parse_upsert({'role_models': {'worker': {'backend': 'codex', 'model': ''}}})
        self.assertEqual(doc['role_models']['worker']['model'], '')

    def test_null_role_is_a_clear_marker(self):
        doc = parse_upsert({'role_models': {'worker': None}})
        self.assertIsNone(doc['role_models']['worker'])

    def test_bad_backend(self):
        with self.assertRaises(RoleConfigError):
            parse_upsert({'role_models': {'worker': {'backend': 'gpt'}}})

    def test_unknown_role(self):
        with self.assertRaises(RoleConfigError):
            parse_upsert({'role_models': {'captain': {'model': 'm'}}})

    def test_bad_merge_policy(self):
        with self.assertRaises(RoleConfigError):
            parse_upsert({'merge_policy': 'always'})

    def test_empty_role_entry_rejected(self):
        with self.assertRaises(RoleConfigError):
            parse_upsert({'role_models': {'worker': {}}})

    def test_concurrency_and_discovery(self):
        doc = parse_upsert({'concurrency': {'slots': 2},
                            'auto_discovery': {'enabled': True, 'poll_seconds': 15}})
        self.assertEqual(doc['concurrency'], {'slots': 2})
        self.assertEqual(doc['auto_discovery'], {'enabled': True, 'poll_seconds': 15})
        with self.assertRaises(RoleConfigError):
            parse_upsert({'auto_discovery': {'poll_seconds': 3}})

    def test_empty_compose_objects_allowed(self):
        doc = parse_upsert({'concurrency': {}, 'auto_discovery': {}})
        # An empty pure override composes from node defaults: it is stored as
        # absent (auto_discovery) or slots-less (concurrency), never as zero.
        self.assertNotIn('auto_discovery', doc)
        self.assertEqual(doc['concurrency'], {})


class TestLayering(unittest.TestCase):
    def test_legacy_fallback_from_project_config(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, project_config={
                'agent_cli': 'codex', 'spec_model': 'spec-1',
                'coding_model': 'code-1', 'review_model': 'rev-1'})
            entries = {r: router.role_entry('acme/app', r) for r in
                       ('intake', 'orchestrator', 'worker', 'reviewer')}
            self.assertEqual(entries['orchestrator'],
                             {'backend': 'codex', 'model': 'spec-1',
                              'thinking': 'medium', 'source': 'global'})
            self.assertEqual(entries['worker']['model'], 'code-1')
            self.assertEqual(entries['reviewer']['model'], 'rev-1')
            self.assertEqual(entries['intake']['model'], 'spec-1')

    def test_explicit_entry_ignores_legacy(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, project_config={'agent_cli': 'codex',
                                                      'spec_model': 'spec-1'})
            self.assertIsNone(router.explicit_entry('acme/app', 'orchestrator'))
            # An explicit entry for another role does not leak into this one.
            router.store.put('acme/app', {'role_models': {'worker': {'model': 'w'}}})
            self.assertIsNone(router.explicit_entry('acme/app', 'orchestrator'))
            self.assertEqual(router.explicit_entry('acme/app', 'worker')['model'], 'w')

    def test_explicit_thinking_only_composes_legacy_backend(self):
        """Legacy codex + node thinking-only override must still run codex."""
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, project_config={'agent_cli': 'codex',
                                                      'spec_model': 'spec-1'},
                                 extra={'node_role_models':
                                        {'orchestrator': {'thinking': 'high'}}})
            entry = router.explicit_entry('acme/app', 'orchestrator')
            self.assertIsNotNone(entry)
            self.assertEqual((entry['backend'], entry['model'], entry['thinking']),
                             ('codex', 'spec-1', 'high'))
            self.assertEqual(entry['source'], 'node')
            env = router.launch_env('acme/app', ['spec'])
            self.assertEqual(env['PIPELINE_SPEC_BACKEND'], 'codex')
            self.assertEqual(env['PIPELINE_SPEC_MODEL'], 'spec-1')
            self.assertEqual(env['PIPELINE_SPEC_THINKING'], 'high')

    def test_explicit_pi_routes_with_thinking(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, project_config={'agent_cli': '/opt/weird/cli'},
                                 extra={'node_role_models':
                                        {'worker': {'backend': 'pi', 'thinking': 'low'}}})
            argv = router.routed_command(router.explicit_entry('acme/app', 'worker'))
            self.assertEqual(argv[2:4], ['--backend', 'pi'])
            self.assertIn('--thinking', argv)
            self.assertEqual(argv[argv.index('--thinking') + 1], 'low')

    def test_explicit_dsh_is_rejected_without_fallback(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, extra={'node_role_models':
                                             {'worker': {'backend': 'dsh'}}})
            with self.assertRaises(RoleConfigError):
                router.routed_command(router.explicit_entry('acme/app', 'worker'))
            with self.assertRaises(RoleConfigError):
                router.launch_env('acme/app', ['coding'])

    def test_unconfigured_role_keeps_legacy_argv(self):
        """launch_env must not override a legacy-only role (arbitrary agent_cli)."""
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, project_config={'agent_cli': '/opt/weird/cli',
                                                      'spec_model': 's'})
            router.store.put('acme/app', {'role_models': {'worker': {'model': 'w1'}}})
            env = router.launch_env('acme/app', ['spec', 'coding', 'review'])
            # spec is legacy-only: no backend/model override for it at all.
            self.assertNotIn('PIPELINE_SPEC_BACKEND', env)
            self.assertNotIn('PIPELINE_SPEC_MODEL', env)
            self.assertEqual(env['PIPELINE_CODING_MODEL'], 'w1')
            self.assertEqual(env['PIPELINE_CODING_BACKEND'], 'pi')

    def test_global_node_repo_precedence_and_provenance(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, extra={
                'role_models': {'worker': {'backend': 'pi', 'model': 'g-model'}},
                'node_role_models': {'worker': {'model': 'n-model', 'thinking': 'low'}}})
            entry = router.role_entry('acme/app', 'worker')
            self.assertEqual((entry['model'], entry['thinking'], entry['source']),
                             ('n-model', 'low', 'node'))
            router.store.put('acme/app', {'role_models': {'worker': {'thinking': 'high'}}})
            entry = router.role_entry('acme/app', 'worker')
            self.assertEqual((entry['model'], entry['thinking'], entry['source']),
                             ('n-model', 'high', 'repo'))

    def test_repo_clear_falls_back(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, extra={
                'node_role_models': {'reviewer': {'backend': 'claude', 'model': 'c1'}}})
            router.store.put('acme/app', {'role_models': {'reviewer': {'model': 'r1'}}})
            self.assertEqual(router.role_entry('acme/app', 'reviewer')['model'], 'r1')
            router.store.put('acme/app', {'role_models': {}})
            entry = router.role_entry('acme/app', 'reviewer')
            self.assertEqual((entry['model'], entry['source']), ('c1', 'node'))

    def test_effective_shape_and_defaults(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp)
            body = router.effective('acme/app')
            self.assertEqual(set(body['role_models']),
                             {'intake', 'orchestrator', 'worker', 'reviewer'})
            for entry in body['role_models'].values():
                self.assertIn('model', entry)  # always a string, "" = default
                self.assertEqual(entry['model'], '')
            self.assertEqual(body['merge_policy'], 'manual')
            self.assertEqual(body['concurrency'], {'slots': 3})
            self.assertFalse(body['auto_discovery']['enabled'])
            self.assertEqual(body['auto_discovery']['poll_seconds'], 60)

    def test_compose_semantics_for_empty_objects(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp)
            router.store.put('acme/app', {'concurrency': {}, 'auto_discovery': {}})
            body = router.effective('acme/app')
            # {} composes from node defaults, not zero.
            self.assertEqual(body['concurrency'], {'slots': 3})
            self.assertFalse(body['auto_discovery']['enabled'])


class TestMergePolicy(unittest.TestCase):
    def test_legacy_policy_from_project_file(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, project_config={'merge_policy': 'auto-if-green'})
            self.assertEqual(router.merge_policy('acme/app'), 'auto-if-green')
            # Legacy-only policy does not emit env (legacy path reads the file).
            self.assertNotIn('PIPELINE_MERGE_POLICY',
                             router.launch_env('acme/app', ['coding']))

    def test_explicit_repo_manual_overrides_everything(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, project_config={'merge_policy': 'auto-if-green'})
            router.store.put('acme/app', {'merge_policy': 'manual'})
            self.assertEqual(router.merge_policy('acme/app'), 'manual')
            self.assertEqual(router.launch_env('acme/app', ['coding'])
                             ['PIPELINE_MERGE_POLICY'], 'manual')

    def test_global_policy_overrides_legacy_file(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, project_config={'merge_policy': 'auto-if-green'},
                                 extra={'merge_policy': 'manual'})
            self.assertEqual(router.merge_policy('acme/app'), 'manual')

    def test_node_merge_policy_precedence_and_launch_env(self):
        """node_merge_policy: validated like global, sits between repo and
        global in the chain (repo > node > global > legacy > default), and is
        emitted as PIPELINE_MERGE_POLICY at real launch even without a repo
        or global override."""
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, project_config={'merge_policy': 'auto-if-green'},
                                 extra={'merge_policy': 'manual',
                                        'node_merge_policy': 'auto-if-green'})
            # node beats global and legacy
            self.assertEqual(router.merge_policy('acme/app'), 'auto-if-green')
            self.assertEqual(router.launch_env('acme/app', ['coding'])
                             ['PIPELINE_MERGE_POLICY'], 'auto-if-green')
            # repo beats node
            router.store.put('acme/app', {'merge_policy': 'manual'})
            self.assertEqual(router.merge_policy('acme/app'), 'manual')
            # node without any other layer still emits env
            router = make_router(tmp, extra={'node_merge_policy': 'manual'})
            self.assertEqual(router.merge_policy('acme/app'), 'manual')
            self.assertEqual(router.launch_env('acme/app', ['coding'])
                             ['PIPELINE_MERGE_POLICY'], 'manual')
            # same scalar enum validation as the global policy
            with self.assertRaises(RoleConfigError):
                make_router(tmp, extra={'node_merge_policy': 'always'})


class TestPersistence(unittest.TestCase):
    def test_survives_restart(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, extra={
                'node_role_models': {'orchestrator': {'model': 'n-1'}}})
            _, body = router.put_config('ACME', 'APP', {
                'role_models': {'orchestrator': {'model': 'repo-1'}},
                'merge_policy': 'manual'})
            self.assertEqual(body['role_models']['orchestrator']['model'], 'repo-1')
            self.assertEqual(body['role_models']['orchestrator']['source'], 'repo')
            again = make_router(tmp, extra={
                'node_role_models': {'orchestrator': {'model': 'n-1'}}})
            body = again.get_config('acme', 'App')['role_models']['orchestrator']
            self.assertEqual((body['model'], body['source']), ('repo-1', 'repo'))

    def test_unhosted_repo_is_rejected(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp)
            self.assertIsNone(router.get_config('other', 'repo'))
            canonical, _ = router.put_config('other', 'repo', {})
            self.assertIsNone(canonical)


class TestBackendCatalog(unittest.TestCase):
    def test_detection(self):
        def which(name):
            return '/usr/bin/' + name if name in ('pi', 'codex') else None
        table = ('provider model context max-out thinking images\n'
                 '--------------------------------------------\n'
                 'zai-coding-cn glm-5.3-flash 200K 65.5K yes no\n'
                 'openai gpt-5 400K 128K yes yes\n')
        catalog = BackendCatalog({'pi': {'models': ['zai-coding-cn/glm-5.3-flash']}},
                                 run=lambda *a, **k: mock.Mock(stdout=table),
                                 clock=lambda: 0.0)
        with mock.patch('shutil.which', side_effect=which):
            snapshot = catalog.snapshot()
        by_name = {e['name']: e for e in snapshot}
        # A configured pi list may only restrict discovered IDs, never invent
        # them: gpt-5 is discovered but not configured, so it is filtered out.
        self.assertEqual(by_name['pi'], {'name': 'pi',
                                         'models': ['zai-coding-cn/glm-5.3-flash'],
                                         'available': True})
        self.assertEqual(by_name['codex'], {'name': 'codex', 'models': [],
                                            'available': True})
        self.assertEqual(by_name['claude'], {'name': 'claude', 'models': [],
                                             'available': False})
        self.assertEqual(by_name['acp'], {'name': 'acp', 'models': [],
                                          'available': False})
        # dsh is never available in the standalone daemon, flag or not.
        self.assertEqual(by_name['dsh'], {'name': 'dsh', 'models': [],
                                          'available': False})

    def test_dsh_forwarding_flag_is_not_an_adapter(self):
        catalog = BackendCatalog({'dsh': {'forwarding': True, 'models': ['x']}})
        entry = next(e for e in catalog.snapshot() if e['name'] == 'dsh')
        self.assertEqual(entry, {'name': 'dsh', 'models': [], 'available': False})

    def test_acp_requires_configured_bridge(self):
        with mock.patch('shutil.which', return_value='/usr/bin/x'):
            catalog = BackendCatalog({'acp': {'bridge': 'acp-bridge'}})
            entry = next(e for e in catalog.snapshot() if e['name'] == 'acp')
            self.assertTrue(entry['available'])
            catalog = BackendCatalog({'acp': {}})
            entry = next(e for e in catalog.snapshot() if e['name'] == 'acp')
            self.assertFalse(entry['available'])

    def test_pi_discovery_bounded_and_cached(self):
        calls = []
        table = ('provider model context max-out thinking images\n'
                 'zai-coding-cn glm-5.3-flash 200K 65.5K yes no\n'
                 'zai-coding-cn glm-5.3-flash 200K 65.5K yes no\n'
                 'openai gpt-5 400K 128K yes yes\n')
        def run(argv, **kwargs):
            calls.append(argv)
            return mock.Mock(stdout=table)
        catalog = BackendCatalog(run=run, clock=lambda: 0.0)
        with mock.patch('shutil.which', return_value='/usr/bin/pi'):
            snapshot = catalog.snapshot()
        by_name = {e['name']: e for e in snapshot}
        # Actual table format: provider/model IDs, unique, header skipped.
        self.assertEqual(by_name['pi']['models'],
                         ['zai-coding-cn/glm-5.3-flash', 'openai/gpt-5'])
        catalog.snapshot()  # cached within TTL
        self.assertEqual(len(calls), 1)

    def test_pi_table_parser_skips_header_and_noise(self):
        stdout = ('provider model context max-out thinking images\n'
                  '---\n\n'
                  'p1 m1 200K 65K yes no\n'
                  'justoneword\n'
                  'PROVIDER NOT-A-MODEL x\n')
        self.assertEqual(BackendCatalog._parse_pi_list_models(stdout), ['p1/m1'])

    def test_pi_json_output_still_parses(self):
        stdout = json.dumps({'models': [{'id': 'pi-1'}, 'pi-2', 'pi-1', '']})
        self.assertEqual(BackendCatalog._parse_pi_list_models(stdout),
                         ['pi-1', 'pi-2'])

    def test_pi_discovery_failure_reports_no_fake_models(self):
        catalog = BackendCatalog(run=mock.Mock(side_effect=OSError('boom')),
                                 clock=lambda: 0.0)
        with mock.patch('shutil.which', return_value='/usr/bin/pi'):
            entry = next(e for e in catalog.snapshot() if e['name'] == 'pi')
        self.assertEqual(entry, {'name': 'pi', 'models': [], 'available': True})
        # Configured names are not invented as fallback either.
        catalog = BackendCatalog({'pi': {'models': ['cfg-1']}},
                                 run=mock.Mock(side_effect=subprocess.SubprocessError('x')),
                                 clock=lambda: 0.0)
        with mock.patch('shutil.which', return_value='/usr/bin/pi'):
            entry = next(e for e in catalog.snapshot() if e['name'] == 'pi')
        self.assertEqual(entry['models'], [])


class TestLaunchEnv(unittest.TestCase):
    def test_launch_env_maps_stages_with_backend_model_thinking(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, extra={
                'role_models': {'orchestrator': {'model': 'o-1', 'thinking': 'high'},
                                'worker': {'backend': 'codex', 'model': 'w-1'},
                                'reviewer': {'model': 'r-1'}}})
            env = router.launch_env('acme/app', ['coding', 'review'])
            self.assertEqual(env, {
                'PIPELINE_CODING_BACKEND': 'codex',
                'PIPELINE_CODING_MODEL': 'w-1',
                'PIPELINE_CODING_THINKING': 'medium',
                'PIPELINE_REVIEW_BACKEND': 'pi',
                'PIPELINE_REVIEW_MODEL': 'r-1',
                'PIPELINE_REVIEW_THINKING': 'medium'})

    def test_acp_without_bridge_is_an_error_not_a_fallback(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, extra={
                'role_models': {'worker': {'backend': 'acp'}}})
            with self.assertRaises(RoleConfigError):
                router.launch_env('acme/app', ['coding'])

    def test_acp_with_bridge_sets_bridge_env(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, extra={
                'role_models': {'worker': {'backend': 'acp'}},
                'backends': {'acp': {'bridge': '/usr/bin/acp-bridge'}}})
            env = router.launch_env('acme/app', ['coding'])
            self.assertEqual(env['PIPELINE_ACP_BRIDGE'], '/usr/bin/acp-bridge')
            self.assertEqual(env['PIPELINE_CODING_BACKEND'], 'acp')

    def test_repo_for_issue(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, project_config={'spec_model': 's'})
            settings = {'repo': 'acme/app'}
            self.assertEqual(router.repo_for_issue(settings, 'other/thing#7'), 'other/thing')
            self.assertEqual(router.repo_for_issue(settings, '123'), 'acme/app')

    def test_runner_applies_env_at_launch(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp, project_config={'spec_model': 's'})
            router.store.put('acme/app', {
                'role_models': {'worker': {'model': 'w-1'}, 'reviewer': {'model': 'r-1'}},
                'merge_policy': 'auto-if-green'})
            captured = {}
            def run(command, env=None, **kwargs):
                captured['env'] = env
                return mock.Mock(returncode=6, stdout='', stderr='')
            runner = PipelineRunner('run.sh', {'p': {'repo': 'acme/app', 'config': 'x',
                                                     'gh_config_dir': '/tmp/gh',
                                                     'identity': 'i'}},
                                    lambda project: None, run=run, roles=router)
            result = runner.loop('p', '123', str(Path(tmp) / 'guard.db'), 1, 'g',
                                 lambda repo, pr: True)
            self.assertEqual(result['status'], 'waiting')
            self.assertEqual(captured['env']['PIPELINE_CODING_MODEL'], 'w-1')
            self.assertEqual(captured['env']['PIPELINE_REVIEW_MODEL'], 'r-1')
            self.assertEqual(captured['env']['PIPELINE_CODING_THINKING'], 'medium')
            self.assertEqual(captured['env']['PIPELINE_MERGE_POLICY'], 'auto-if-green')

    def test_spec_launch_without_routing_keeps_legacy_env_clean(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp)
            captured = {}
            def run(command, env=None, **kwargs):
                captured['env'] = env
                raise subprocess.SubprocessError('stop here')
            runner = PipelineRunner('run.sh', {'p': {'repo': 'acme/app', 'config': 'x',
                                                     'gh_config_dir': '/tmp/gh',
                                                     'identity': 'i'}},
                                    lambda project: None, run=run, roles=router)
            with self.assertRaises(RunnerError):
                runner.spec('p', '123', 'transcript')
            self.assertNotIn('PIPELINE_SPEC_BACKEND', captured['env'])
            self.assertNotIn('PIPELINE_SPEC_MODEL', captured['env'])

    def test_independent_repo_policies(self):
        with tempfile.TemporaryDirectory() as tmp:
            db = str(Path(tmp) / 'daemon.db')
            project = {'repo': 'acme/app'}
            other = {'repo': 'acme/other'}
            config = {'projects': {'p': project, 'q': other}}
            router = RoleRouter(db, config, poll_interval_seconds=60, workers=2)
            router.set_repos(['acme/app', 'acme/other'])
            router.put_config('acme', 'app', {'merge_policy': 'manual',
                                              'role_models': {'reviewer': {'model': 'r-app'}}})
            router.put_config('acme', 'other', {'merge_policy': 'auto-if-green',
                                                'role_models': {'reviewer': {'model': 'r-other'}}})
            self.assertEqual(router.merge_policy('acme/app'), 'manual')
            self.assertEqual(router.merge_policy('acme/other'), 'auto-if-green')
            self.assertEqual(router.role_entry('acme/app', 'reviewer')['model'], 'r-app')
            self.assertEqual(router.role_entry('acme/other', 'reviewer')['model'], 'r-other')


class TestSchedulerRepoCaps(unittest.TestCase):
    @staticmethod
    def _insert(store, issue, repo, request_message):
        with store.connection() as db:
            db.execute('''INSERT INTO tasks(channel,bot,tenant,chat,request_message,requester,initiator,
                project,request_text,issue,repository,state,root,thread,binding_state)
                VALUES('c','b','t','chat',?,'req','i','p','text',?,?,'spec','r','th','bound')''',
                (request_message,issue,repo))

    def test_repo_cap_blocks_and_releases(self):
        with tempfile.TemporaryDirectory() as tmp:
            store = Store(str(Path(tmp) / 'daemon.db'))
            self._insert(store, 'acme/app#1', 'acme/app', 'm1')
            task = store.claim_spec('w1')
            self.assertIsNotNone(task)
            self._insert(store, 'acme/app#2', 'acme/app', 'm2')
            # Repo cap 1: another task on the same repo stays queued.
            self.assertIsNone(store.claim_spec('w2', None, {'acme/app': 1}))
            # A different repo is unaffected by the cap.
            self._insert(store, 'acme/other#3', 'acme/other', 'm3')
            other = store.claim_spec('w3', None, {'acme/app': 1})
            self.assertIsNotNone(other)
            # Release: after the first task finishes, the queued task is claimed.
            store.finish_spec(task['id'], 'w1', task['revision'])
            released = store.claim_spec('w4', None, {'acme/app': 1})
            self.assertIsNotNone(released)
            self.assertEqual(released['repository'], 'acme/app')


class TestDiscoveryOverride(unittest.TestCase):
    def test_disabled_repo_not_admitted(self):
        from pipeline.discovery import Discovery
        with tempfile.TemporaryDirectory() as tmp:
            store = Store(str(Path(tmp) / 'daemon.db'))
            route = {'project': 'p', 'repo': 'acme/app', 'bot': 'b', 'tenant': 't',
                     'chat': 'chat', 'channel': 'feishu'}
            discovery = Discovery(store, None, None, [route],
                                  auto_enabled=lambda repo: repo != 'acme/app')
            with store.connection() as db:
                now = discovery.clock()
                db.execute('''INSERT INTO discoveries(issue,project,repo,bot,tenant,chat,created_at,payload,state)
                    VALUES(?,?,?,?,?,?,?,?,?)''',
                           ('acme/app#9', 'p', 'acme/app', 'b', 't', 'chat', now,
                            json.dumps({'number': 9, 'state': 'open', 'body': '', 'author': 'a'}),
                            'pending'))
            self.assertIsNone(discovery._reserve())


class TestRepoConfigApi(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        tmp = self._tmp.name
        self.db = str(Path(tmp) / 'daemon.db')
        Store(self.db)
        config = {'database': self.db,
                  'projects': {'p': {'repo': 'acme/app'}},
                  'control_api': {'node_id': 'test-node', 'host': '127.0.0.1', 'port': 0,
                                  'token_env': 'ROLE_ROUTER_TEST_TOKEN',
                                  'event_retention': 1000},
                  'role_models': {'worker': {'backend': 'pi', 'model': 'g-1'}}}
        os.environ['ROLE_ROUTER_TEST_TOKEN'] = TOKEN
        self.server, self.port = start_control_api(config, os.environ,
                                                   {'workers': 2}, Store(self.db))

    def tearDown(self):
        self.server.shutdown()
        self._tmp.cleanup()

    def request(self, method, path, body=None, headers=None):
        conn = http.client.HTTPConnection('127.0.0.1', self.port, timeout=8)
        request_headers = {'Authorization': f'Bearer {TOKEN}'}
        request_headers.update(headers or {})
        payload = None
        if body is not None:
            payload = json.dumps(body)
            request_headers['Content-Type'] = 'application/json'
        conn.request(method, path, payload, request_headers)
        response = conn.getresponse()
        data = response.read()
        etag = response.getheader('ETag')
        conn.close()
        return response.status, json.loads(data) if data else None, etag

    def test_get_effective_config_with_provenance(self):
        status, body, etag = self.request('GET', '/api/v1/repos/acme/APP/config')
        self.assertEqual(status, 200)
        self.assertEqual(body['role_models']['worker'],
                         {'backend': 'pi', 'model': 'g-1',
                          'thinking': 'medium', 'source': 'global'})
        self.assertEqual(body['merge_policy'], 'manual')
        self.assertEqual(body['concurrency'], {'slots': 2})
        # Raw overrides (absent → {}) exposed response-only, with matching ETag.
        self.assertEqual(body['overrides'], {})
        self.assertEqual(etag, repo_config_etag({}))

    def test_put_full_replacement_and_clear(self):
        status, body, etag = self.request('PUT', '/api/v1/repos/acme/app/config', {
            'role_models': {'reviewer': {'backend': 'claude', 'model': 'r1', 'thinking': 'high'},
                            'worker': None},
            'merge_policy': 'manual', 'concurrency': {'slots': 1}})
        self.assertEqual(status, 200)
        self.assertEqual(body['role_models']['reviewer'], {'backend': 'claude', 'model': 'r1',
                                                           'thinking': 'high', 'source': 'repo'})
        self.assertEqual(body['role_models']['worker']['source'], 'global')
        self.assertEqual(body['concurrency'], {'slots': 1})
        # Successful PUT returns the exact committed raw overrides + its ETag.
        self.assertEqual(body['overrides'],
                         {'role_models': {'reviewer': {'backend': 'claude', 'model': 'r1',
                                                       'thinking': 'high'}, 'worker': None},
                          'merge_policy': 'manual', 'concurrency': {'slots': 1}})
        self.assertEqual(etag, repo_config_etag(body['overrides']))
        status, body, _ = self.request('GET', '/api/v1/repos/acme/app/config')
        self.assertEqual(body['role_models']['reviewer']['source'], 'repo')
        status, body, _ = self.request('PUT', '/api/v1/repos/acme/app/config', {'role_models': {}})
        self.assertEqual(status, 200)
        self.assertEqual(body['role_models']['reviewer']['source'], 'global')

    def test_if_match_optimistic_concurrency(self):
        _, _, tag = self.request('GET', '/api/v1/repos/acme/app/config')
        # Stale tag → 412 conflict, nothing written.
        stale = '"' + '0' * 64 + '"'
        status, body, _ = self.request('PUT', '/api/v1/repos/acme/app/config',
                                       {'merge_policy': 'manual'}, headers={'If-Match': stale})
        self.assertEqual(status, 412)
        self.assertEqual(body['error']['code'], 'conflict')
        status, body, _ = self.request('GET', '/api/v1/repos/acme/app/config')
        self.assertEqual(body['overrides'], {})
        # Exact tag → success; response ETag is the NEW committed document's tag.
        status, body, etag = self.request('PUT', '/api/v1/repos/acme/app/config',
                                          {'merge_policy': 'manual'}, headers={'If-Match': tag})
        self.assertEqual(status, 200)
        self.assertEqual(body['overrides']['merge_policy'], 'manual')
        self.assertEqual(etag, repo_config_etag(body['overrides']))
        self.assertNotEqual(etag, tag)
        # Legacy no-header PUT still works after conditional writes.
        status, body, _ = self.request('PUT', '/api/v1/repos/acme/app/config', {'role_models': {}})
        self.assertEqual(status, 200)
        # Malformed tag → 400 without writing.
        status, _, _ = self.request('PUT', '/api/v1/repos/acme/app/config', {},
                                    headers={'If-Match': 'W/"abc"'})
        self.assertEqual(status, 400)

    def test_unknown_repo_404(self):
        status, _, _ = self.request('GET', '/api/v1/repos/other/thing/config')
        self.assertEqual(status, 404)
        status, _, _ = self.request('PUT', '/api/v1/repos/other/thing/config', {})
        self.assertEqual(status, 404)

    def test_bad_body_400(self):
        status, _, _ = self.request('PUT', '/api/v1/repos/acme/app/config',
                                    {'merge_policy': 'yolo'})
        self.assertEqual(status, 400)

    def test_method_not_allowed(self):
        status, _, _ = self.request('POST', '/api/v1/repos/acme/app/config', {})
        self.assertEqual(status, 405)

    def test_node_info_reports_backends(self):
        status, body, _ = self.request('GET', '/api/v1/node/info')
        self.assertEqual(status, 200)
        names = {entry['name'] for entry in body['backends']}
        self.assertEqual(names, {'pi', 'codex', 'claude', 'acp', 'dsh'})
        for entry in body['backends']:
            self.assertIsInstance(entry['available'], bool)

class TestRepoConfigConditionalWrite(unittest.TestCase):
    """Real race: two writers hold the SAME tag, both PUT concurrently —
    exactly one persists under BEGIN IMMEDIATE, the other refuses with
    RepoConfigChanged; a legacy no-tag writer stays a valid full replace."""

    def test_two_same_tag_writers_race(self):
        with tempfile.TemporaryDirectory() as tmp:
            router = make_router(tmp)
            key = 'acme/app'
            router.store.put(key, {'merge_policy': 'manual'})
            tag = repo_config_etag(router.store.get(key))
            barrier = threading.Barrier(2)
            outcomes = {}

            def writer(name, doc):
                barrier.wait()
                try:
                    router.store.put(key, doc, if_match=tag)
                    outcomes[name] = 'persisted'
                except RepoConfigChanged:
                    outcomes[name] = 'refused'

            threads = [threading.Thread(target=writer, args=('a', {'merge_policy': 'auto-if-green'})),
                       threading.Thread(target=writer, args=('b', {'role_models': {}}))]
            for t in threads:
                t.start()
            for t in threads:
                t.join()
            self.assertEqual(sorted(outcomes.values()), ['persisted', 'refused'])
            winner = 'a' if outcomes['a'] == 'persisted' else 'b'
            self.assertEqual(router.store.get(key),
                             {'merge_policy': 'auto-if-green'} if winner == 'a' else {'role_models': {}})
            # Legacy no-header PUT remains a valid unconditional full replace.
            router.store.put(key, {'merge_policy': 'manual'})
            self.assertEqual(router.store.get(key), {'merge_policy': 'manual'})


if __name__ == '__main__':
    unittest.main()
