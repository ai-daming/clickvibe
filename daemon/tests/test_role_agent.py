"""Role backend adapter tests (#191): argv building, normalization, routing."""
import json
import tempfile
import unittest
from unittest import mock

from pipeline.role_agent import (build_command, error_end, finalize,
                                 normalize_claude, normalize_codex,
                                 normalize_line, run_routed, message_end)


class TestBuildCommand(unittest.TestCase):
    def test_pi_explicit_builds_actual_pi_command(self):
        argv = build_command({'backend': 'pi', 'model': 'm1', 'thinking': 'high'},
                             prompt='PROMPT')
        self.assertEqual(argv[:4], ['pi', '-p', '--mode', 'json'])
        self.assertIn('--model', argv)
        self.assertIn('--thinking', argv)
        self.assertEqual(argv[-1], 'PROMPT')

    def test_pi_readonly_intake_keeps_readonly_tools(self):
        argv = build_command({'backend': 'pi', 'model': '', 'thinking': ''}, readonly=True)
        self.assertIn('--tools', argv)
        self.assertEqual(argv[argv.index('--tools') + 1], 'read,grep,find,ls')

    def test_codex_exec_json_with_model_and_effort(self):
        argv = build_command({'backend': 'codex', 'model': 'gpt-5.1-codex',
                              'thinking': 'high'}, prompt='PROMPT')
        self.assertEqual(argv, ['codex', 'exec', '--json', '-m', 'gpt-5.1-codex',
                                '-c', 'model_reasoning_effort=high', '--', 'PROMPT'])

    def test_codex_readonly_intake_sandbox(self):
        argv = build_command({'backend': 'codex', 'model': '', 'thinking': 'low'},
                             readonly=True)
        self.assertIn('--sandbox', argv)
        self.assertEqual(argv[argv.index('--sandbox') + 1], 'read-only')
        self.assertNotIn('-m', argv)  # empty model = backend default

    def test_claude_stream_json_with_effort(self):
        argv = build_command({'backend': 'claude', 'model': 'claude-sonnet-4-5',
                              'thinking': 'medium'}, prompt='PROMPT')
        self.assertEqual(argv, ['claude', '-p', '--output-format', 'stream-json',
                                '--verbose', '--model', 'claude-sonnet-4-5',
                                '--effort', 'medium', '--', 'PROMPT'])

    def test_claude_readonly_intake_plan_mode_and_tools(self):
        argv = build_command({'backend': 'claude', 'model': '', 'thinking': ''},
                             readonly=True)
        self.assertIn('--permission-mode', argv)
        self.assertEqual(argv[argv.index('--permission-mode') + 1], 'plan')
        self.assertIn('--tools', argv)  # actual allowlist, not just preapproval

    def test_acp_requires_explicit_bridge(self):
        self.assertIsNone(build_command({'backend': 'acp', 'model': 'x',
                                         'thinking': ''}))
        argv = build_command({'backend': 'acp', 'model': 'x', 'thinking': 'high'},
                             bridge='/usr/bin/acp-bridge', prompt='PROMPT')
        self.assertEqual(argv, ['/usr/bin/acp-bridge', '--model', 'x',
                                '--thinking', 'high', '--', 'PROMPT'])


def _child(lines, code=0):
    """Fake backend child process with a stream-json stdout."""
    import io
    child = mock.Mock()
    child.stdout = io.StringIO('\n'.join(lines) + ('\n' if lines else ''))
    child.wait = mock.Mock(return_value=code)
    return child


class TestNormalization(unittest.TestCase):
    def test_codex_intermediate_prose_is_discarded_last_message_wins(self):
        state = {'text': [], 'error': None, 'passthrough': [], 'result': None}
        normalize_codex(json.dumps({'type': 'item.completed',
                                    'item': {'item_type': 'agent_message',
                                             'text': '中间分析，不是最终答案'}}), state)
        normalize_codex(json.dumps({'type': 'item.completed',
                                    'item': {'item_type': 'agent_message',
                                             'text': '{"intent":"complete"}'}}), state)
        self.assertEqual(finalize('codex', state)[0]['message']['content'][0]['text'],
                         '{"intent":"complete"}')

    def test_codex_error_becomes_error_message_end(self):
        state = {'text': [], 'error': None, 'passthrough': []}
        normalize_codex(json.dumps({'type': 'error', 'message': 'quota exceeded'}), state)
        records = finalize('codex', state)
        self.assertEqual(records[0]['message']['stopReason'], 'error')
        self.assertEqual(records[0]['message']['errorMessage'], 'quota exceeded')

    def test_codex_without_answer_is_an_error(self):
        self.assertEqual(finalize('codex', {'text': [], 'error': None})[0]
                         ['message']['stopReason'], 'error')

    def test_claude_assistant_text_and_result(self):
        state = {'text': [], 'error': None, 'passthrough': [], 'result': None}
        normalize_claude(json.dumps({'type': 'assistant',
                                     'message': {'content': [{'type': 'text',
                                                              'text': '中间过程'}]}}), state)
        normalize_claude(json.dumps({'type': 'result', 'is_error': False,
                                     'result': '{"intent":"hold"}'}), state)
        records = finalize('claude', state)
        # The final result is preferred over intermediate assistant prose.
        self.assertEqual(records[0]['message']['content'][0]['text'], '{"intent":"hold"}')

    def test_claude_error_result(self):
        state = {'text': [], 'error': None, 'passthrough': []}
        normalize_claude(json.dumps({'type': 'result', 'is_error': True,
                                     'result': 'credit exhausted'}), state)
        records = finalize('claude', state)
        self.assertEqual(records[0]['message']['stopReason'], 'error')
        self.assertEqual(records[0]['message']['errorMessage'], 'credit exhausted')

    def test_acp_passthrough_keeps_canonical_lines(self):
        canonical = message_end('from bridge')
        state = {'text': [], 'error': None, 'passthrough': [], 'result': None}
        normalize_line('acp', json.dumps(canonical, ensure_ascii=False), state)
        self.assertEqual(finalize('acp', state), [canonical])

    def test_acp_without_canonical_output_is_an_error(self):
        self.assertEqual(finalize('acp', {'text': [], 'error': None,
                                          'passthrough': [], 'result': None})[0]
                         ['message']['stopReason'], 'error')

    def test_empty_final_output_is_error_and_nonzero(self):
        child = _child([])
        with mock.patch('pipeline.role_agent.subprocess.Popen', return_value=child), \
                mock.patch('builtins.print'):
            code = run_routed((['codex', 'exec', '--json', '--', 'p'], 'codex'))
        self.assertEqual(code, 1)


class TestUsageNormalization(unittest.TestCase):
    BASE = {'text': [], 'error': None, 'passthrough': [],
            'usage': None, 'model': None}

    def _state(self):
        return dict(self.BASE, text=[], passthrough=[])

    def test_codex_usage_and_model_mapped(self):
        state = self._state()
        normalize_codex(json.dumps({'type': 'item.completed',
                                    'item': {'item_type': 'agent_message',
                                             'text': 'answer'}}), state)
        normalize_codex(json.dumps({
            'type': 'thread.turn.completed',
            'thread': {'model': 'gpt-5.1-codex'},
            'usage': {'input_tokens': 120, 'output_tokens': 45,
                      'cached_input_tokens': 80}}), state)
        record = finalize('codex', state)[0]
        self.assertEqual(record['message']['usage'],
                         {'input_tokens': 120, 'output_tokens': 45,
                          'cacheRead': 80})
        self.assertEqual(record['message']['model'], 'gpt-5.1-codex')

    def test_codex_usage_absent_stays_absent(self):
        state = self._state()
        normalize_codex(json.dumps({'type': 'item.completed',
                                    'item': {'item_type': 'agent_message',
                                             'text': 'answer'}}), state)
        normalize_codex(json.dumps({'type': 'turn.completed',
                                    'usage': {'output_tokens': 7}}), state)
        usage = finalize('codex', state)[0]['message']['usage']
        self.assertEqual(usage, {'output_tokens': 7})
        self.assertNotIn('model', finalize('codex', state)[0]['message'])

    def test_codex_invalid_usage_not_faked(self):
        state = self._state()
        normalize_codex(json.dumps({'type': 'turn.completed',
                                    'usage': {'input_tokens': 'many',
                                              'cached_input_tokens': -3}}), state)
        self.assertIsNone(state['usage'])

    def test_codex_usage_on_final_error_attached(self):
        state = self._state()
        normalize_codex(json.dumps({'type': 'turn.failed',
                                    'usage': {'input_tokens': 10,
                                              'output_tokens': 0},
                                    'error': 'overloaded'}), state)
        record = finalize('codex', state)[0]
        self.assertEqual(record['message']['stopReason'], 'error')
        self.assertEqual(record['message']['usage'],
                         {'input_tokens': 10, 'output_tokens': 0})

    def test_claude_usage_cache_and_cost_mapped(self):
        state = self._state()
        normalize_claude(json.dumps({
            'type': 'assistant',
            'message': {'model': 'claude-sonnet-4-5',
                        'content': [{'type': 'text', 'text': 'done'}]}}), state)
        normalize_claude(json.dumps({
            'type': 'result', 'is_error': False, 'result': 'done',
            'usage': {'input_tokens': 200, 'output_tokens': 30,
                      'cache_read_input_tokens': 150,
                      'cache_creation_input_tokens': 25},
            'total_cost_usd': 0.0123}), state)
        record = finalize('claude', state)[0]
        self.assertEqual(record['message']['usage'],
                         {'input_tokens': 200, 'output_tokens': 30,
                          'cacheRead': 150, 'cacheWrite': 25,
                          'cost_usd': 0.0123})
        self.assertEqual(record['message']['model'], 'claude-sonnet-4-5')

    def test_claude_zero_cost_preserved_missing_cost_absent(self):
        state = self._state()
        normalize_claude(json.dumps({
            'type': 'result', 'is_error': False, 'result': 'ok',
            'usage': {'input_tokens': 1, 'output_tokens': 1},
            'total_cost_usd': 0}), state)
        self.assertEqual(finalize('claude', state)[0]['message']['usage']['cost_usd'], 0)
        state2 = self._state()
        normalize_claude(json.dumps({
            'type': 'result', 'is_error': False, 'result': 'ok',
            'usage': {'input_tokens': 1, 'output_tokens': 1}}), state2)
        self.assertNotIn('cost_usd',
                         finalize('claude', state2)[0]['message']['usage'])

    def test_claude_missing_usage_no_usage_key(self):
        state = self._state()
        normalize_claude(json.dumps({
            'type': 'result', 'is_error': False, 'result': 'ok'}), state)
        self.assertNotIn('usage', finalize('claude', state)[0]['message'])

    def test_claude_error_result_keeps_valid_usage(self):
        state = self._state()
        normalize_claude(json.dumps({
            'type': 'result', 'is_error': True, 'result': 'credit exhausted',
            'usage': {'input_tokens': 5, 'output_tokens': 2}}), state)
        record = finalize('claude', state)[0]
        self.assertEqual(record['message']['stopReason'], 'error')
        self.assertEqual(record['message']['usage'],
                         {'input_tokens': 5, 'output_tokens': 2})

    def test_passthrough_records_untouched(self):
        canonical = message_end('from bridge')
        state = self._state()
        state['usage'] = {'input_tokens': 1}
        state['passthrough'].append(canonical)
        self.assertEqual(finalize('acp', state), [canonical])

    def test_routed_codex_emits_usage_on_message_end(self):
        child = _child([
            json.dumps({'type': 'item.completed',
                        'item': {'item_type': 'agent_message', 'text': 'done'}}),
            json.dumps({'type': 'thread.turn.completed',
                        'thread': {'model': 'gpt-5.1-codex'},
                        'usage': {'input_tokens': 9, 'output_tokens': 3}}),
        ])
        with mock.patch('pipeline.role_agent.subprocess.Popen', return_value=child), \
                mock.patch('builtins.print') as printed:
            code = run_routed((['codex', 'exec', '--json', 'p'], 'codex'))
        self.assertEqual(code, 0)
        emitted = json.loads(printed.call_args_list[0][0][0])
        self.assertEqual(emitted['message']['usage'],
                         {'input_tokens': 9, 'output_tokens': 3})
        self.assertEqual(emitted['message']['model'], 'gpt-5.1-codex')


class TestRunRouted(unittest.TestCase):
    def test_child_output_is_normalized(self):
        child = _child([json.dumps({'type': 'item.completed',
                                         'item': {'item_type': 'agent_message',
                                                  'text': 'done'}})])
        with mock.patch('pipeline.role_agent.subprocess.Popen', return_value=child), \
                mock.patch('builtins.print') as printed:
            code = run_routed((['codex', 'exec', '--json', 'p'], 'codex'))
        self.assertEqual(code, 0)
        emitted = json.loads(printed.call_args_list[0][0][0])
        self.assertEqual(emitted['message']['stopReason'], 'stop')
        self.assertEqual(emitted['message']['content'][0]['text'], 'done')

    def test_launch_failure_emits_error_not_silence(self):
        with mock.patch('pipeline.role_agent.subprocess.Popen',
                        side_effect=OSError('no such binary')), \
                mock.patch('builtins.print') as printed:
            code = run_routed((['missing-backend', 'x'], 'codex'))
        self.assertEqual(code, 1)
        emitted = json.loads(printed.call_args_list[0][0][0])
        self.assertEqual(emitted['message']['stopReason'], 'error')


class TestMain(unittest.TestCase):
    def test_acp_without_bridge_refuses(self):
        from pipeline.role_agent import main
        with mock.patch('builtins.print') as printed:
            code = main(['--backend', 'acp', '--prompt-file', '/dev/null'])
        self.assertEqual(code, 1)
        emitted = json.loads(printed.call_args_list[0][0][0])
        self.assertEqual(emitted['message']['stopReason'], 'error')
        self.assertIn('bridge', emitted['message']['errorMessage'])

    def test_pi_explicit_runs_actual_command_with_flags(self):
        from pipeline.role_agent import main
        with tempfile.NamedTemporaryFile('w', suffix='.md', delete=False) as handle:
            handle.write('提示词')
            path = handle.name
        with mock.patch('pipeline.role_agent.subprocess.run',
                        return_value=mock.Mock(returncode=0)) as run:
            code = main(['--backend', 'pi', '--model', 'm1', '--thinking', 'high',
                         '--prompt-file', path])
        self.assertEqual(code, 0)
        argv = run.call_args[0][0]
        self.assertEqual(argv[:4], ['pi', '-p', '--mode', 'json'])
        self.assertEqual(argv[argv.index('--thinking') + 1], 'high')
        self.assertEqual(argv[-1], '提示词')

    def test_prompt_file_content_is_passed_as_single_arg(self):
        from pipeline.role_agent import main
        with tempfile.NamedTemporaryFile('w', suffix='.md', delete=False) as handle:
            handle.write('阶段提示词')
            path = handle.name
        argv_holder = {}
        child = _child([])
        def popen(argv, **kwargs):
            argv_holder['argv'] = argv
            return child
        with mock.patch('pipeline.role_agent.subprocess.Popen', side_effect=popen):
            main(['--backend', 'claude', '--model', 'm1', '--thinking', 'high',
                  '--prompt-file', path])
        self.assertEqual(argv_holder['argv'][-1], '阶段提示词')
        self.assertIn('--effort', argv_holder['argv'])


if __name__ == '__main__':
    unittest.main()
