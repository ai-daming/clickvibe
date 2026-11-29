import tempfile
import unittest
from pathlib import Path

from pipeline.core import Store


class SharedIssueQueueTest(unittest.TestCase):
    def test_shared_issue_waits_then_refreshes_spec(self):
        with tempfile.TemporaryDirectory() as tmp:
            store = Store(Path(tmp) / 'state.db')
            ids = []
            for bot in ('one', 'two'):
                task, _ = store.begin(dict(channel='feishu', bot=bot, tenant='t', chat='g',
                    message=bot, sender='u', project='p', text='fix', issue='owner/repo#1'))
                store.bind(task['id'], bot, bot)
                store.ready(task['id'], 'old contract', 1)
                ids.append(task['id'])
            first = store.claim('first', 2)
            self.assertIsNotNone(first)
            self.assertIsNone(store.claim('second', 2))
            store.finish_job(first['id'], 'first', 'merged', pr='3')
            second = store.task(ids[1])
            self.assertEqual(second['state'], 'spec')
            self.assertLess(second['analyzed_revision'], second['revision'])
            self.assertIsNone(store.claim('second', 2))
            store.ready(ids[1], 'updated contract', second['revision'])
            self.assertEqual(store.claim('second', 2)['task_id'], ids[1])

    def test_manual_merge_waits_until_resolved(self):
        with tempfile.TemporaryDirectory() as tmp:
            store = Store(Path(tmp) / 'state.db')
            # Outbox is normally created by the application alongside task storage.
            from pipeline.store import Store as MessageStore
            MessageStore(Path(tmp) / 'state.db')
            for bot in ('one', 'two'):
                task, _ = store.begin(dict(channel='feishu', bot=bot, tenant='t', chat='g',
                    message=bot, sender='u', project='p', text='fix', issue='owner/repo#1'))
                store.bind(task['id'], bot, bot)
                store.ready(task['id'], 'contract', 1)
            job = store.claim('w', 2)
            store.finish_job(job['id'], 'w', 'waiting', pr='3')
            self.assertIsNone(store.claim('next', 2))
            store.mark_external_merged(job['task_id'], '3', 'notice', 'merged')
            self.assertIsNone(store.claim('next', 2))
            self.assertEqual(store.claim_spec('spec')['id'], task['id'])

    def test_other_conversation_spec_waits_for_same_issue_development(self):
        with tempfile.TemporaryDirectory() as tmp:
            store = Store(Path(tmp) / 'state.db')
            for bot in ('one', 'two'):
                task, _ = store.begin(dict(channel='feishu', bot=bot, tenant='t', chat='g',
                    message=bot, sender='u', project='p', text='fix', issue='owner/repo#1'))
                store.bind(task['id'], bot, bot)
                if bot == 'one':
                    store.ready(task['id'], 'contract', 1)
            job = store.claim('dev', 2)
            self.assertIsNone(store.claim_spec('spec'))
            store.finish_job(job['id'], 'dev', 'merged', pr='3')
            spec = store.claim_spec('spec')
            self.assertEqual(spec['id'], task['id'])

    def test_same_issue_spec_claims_are_serialized_across_conversations(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'state.db')
            for bot in ('one','two'):
                task,_=store.begin(dict(channel='feishu',bot=bot,tenant='t',chat='g',
                    message=bot,sender='u',project='p',text='fix',issue='owner/repo#1'))
                store.bind(task['id'],bot,bot)
            first=store.claim_spec('one',2)
            self.assertIsNotNone(first); self.assertIsNone(store.claim_spec('two',2))
            store.finish_spec(first['id'],'one',first['revision'])
            self.assertIsNotNone(store.claim_spec('two',2))
