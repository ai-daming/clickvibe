import tempfile
import unittest
from pathlib import Path
from pipeline.core import DeliveryStarted, Pipeline, Store

class FakeGitHub:
    def __init__(self): self.created = []; self.notes = []
    def create_issue(self, project, text, author, request_id):
        self.created.append((project, text, author, request_id)); return 'acme/service#17'
    def append_note(self, issue, text, author, project): self.notes.append((issue, text, author, project))

class FakeChannel:
    def __init__(self): self.sent = []
    def reply(self, binding, text, key): self.sent.append((binding, text, key))

class WorkflowTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.store = Store(Path(self.tmp.name) / 'pipeline.db')
        self.gh, self.channel = FakeGitHub(), FakeChannel()
        self.pipeline = Pipeline(self.store, self.gh, self.channel)
    def tearDown(self): self.tmp.cleanup()
    def test_new_issue_immediately_then_spec_conversation_and_queue(self):
        request = {'channel':'feishu', 'bot':'b1', 'tenant':'t1', 'chat':'c1',
                   'message':'m1', 'sender':'u1', 'project':'p', 'text':'需要显示渠道'}
        task = self.pipeline.start(request)
        self.assertEqual(self.gh.created[0][2], 'u1')
        self.assertEqual(task['issue'], 'acme/service#17')
        self.pipeline.start(request)
        self.assertEqual(len(self.gh.created), 1)
        self.pipeline.bind_thread(task['id'], 'root1', 'thread1')
        self.pipeline.spec_result(task['id'], {'status':'question', 'text':'历史记录怎么处理？'}, task['revision'])
        self.pipeline.reply(task['id'], 'm2', 'u2', '旧记录也要')
        task = self.store.task(task['id'])
        self.assertEqual(task['state'], 'spec')
        self.assertEqual(self.gh.notes[-1][2], 'u2')
        self.pipeline.spec_result(task['id'], {'status':'ready', 'contract':'完整契约'}, task['revision'])
        self.assertEqual(self.store.task(task['id'])['state'], 'queued')
        self.assertIsNotNone(self.store.claim('worker1', 2))
    def test_reply_before_claim_supersedes_queued_job_with_new_revision(self):
        request = {'channel':'feishu', 'bot':'b1', 'tenant':'t1', 'chat':'c1',
                   'message':'m1', 'sender':'u1', 'project':'p', 'text':'需求'}
        task = self.pipeline.start(request)
        self.pipeline.bind_thread(task['id'], 'r', 'th')
        self.pipeline.spec_result(task['id'], {'status':'ready', 'contract':'原契约'}, task['revision'])
        with self.store.connection() as db:
            job = dict(db.execute("SELECT id FROM jobs WHERE task_id=? AND state='queued'",
                                  (task['id'],)).fetchone())
        revision_before = task['revision']
        self.pipeline.reply(task['id'], 'm2', 'u1', '加上历史记录')
        current = self.store.task(task['id'])
        self.assertEqual(current['revision'], revision_before + 1)
        # The obsolete job is superseded: it can never merge and cannot be picked.
        self.assertFalse(self.store.may_merge(job['id']))
        self.assertIsNone(self.store.claim('w', 2))
    def test_reply_after_claim_is_rejected_without_changing_revision(self):
        request = {'channel':'feishu', 'bot':'b1', 'tenant':'t1', 'chat':'c1',
                   'message':'m1', 'sender':'u1', 'project':'p', 'text':'需求'}
        task = self.pipeline.start(request)
        self.pipeline.bind_thread(task['id'], 'r', 'th')
        self.pipeline.spec_result(task['id'], {'status':'ready', 'contract':'原契约'}, task['revision'])
        job = self.store.claim('w', 2)
        revision_before = self.store.task(task['id'])['revision']
        transcript_before = self.store.transcript(task['id'])
        sent_before = list(self.channel.sent)
        with self.assertRaises(DeliveryStarted):
            self.pipeline.reply(task['id'], 'm2', 'u1', '加上历史记录')
        current = self.store.task(task['id'])
        self.assertEqual(current['revision'], revision_before)
        self.assertEqual(self.store.transcript(task['id']), transcript_before)
        self.assertEqual(self.channel.sent, sent_before)
        self.assertTrue(self.store.may_merge(job['id']))
    def test_existing_issue_reuses_its_conversation_in_same_tenant(self):
        req = {'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m1',
               'sender':'u','project':'p','text':'处理这个','issue':'acme/service#9'}
        first = self.pipeline.start(req)
        again = self.pipeline.start({**req,'message':'m2','sender':'other'})
        self.assertEqual(first['id'], again['id'])
        self.assertEqual(first['requester'], '')
        self.assertEqual(first['initiator'], 'u')
        self.assertIn('未确定',self.store.transcript(first['id']))
        self.assertEqual(first['requester'], again['requester'])
        self.assertEqual(len(self.gh.created),0)

    def test_existing_issue_can_identify_requester_from_conversation(self):
        req={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'starter',
             'project':'p','text':'处理','issue':'acme/service#9'}
        task=self.pipeline.start(req); self.pipeline.bind_thread(task['id'],'r','th')
        self.pipeline.reply(task['id'],'m2','original','我是需求提出人')
        current=self.store.task(task['id'])
        self.pipeline.spec_result(task['id'],{'status':'question','text':'需要历史吗？','requester':'original'},current['revision'])
        self.assertEqual(self.store.task(task['id'])['requester'],'original')
        self.assertEqual(self.channel.sent[-1][0]['requester'],'original')

    def test_concurrent_existing_issue_requests_share_one_task(self):
        import concurrent.futures
        base={'channel':'feishu','bot':'b','tenant':'t','chat':'c','sender':'u',
              'project':'p','text':'处理','issue':'acme/service#9'}
        original=self.store.attach_issue
        def delayed(*args):
            import time
            time.sleep(.2)
            return original(*args)
        self.store.attach_issue=delayed
        with concurrent.futures.ThreadPoolExecutor(max_workers=8) as pool:
            tasks=list(pool.map(lambda n:self.pipeline.start({**base,'message':f'm{n}'}),range(8)))
        self.assertEqual(len({task['id'] for task in tasks}),1)

    def test_stale_spec_result_never_queues_after_new_reply(self):
        req = {'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m',
               'sender':'u','project':'p','text':'需求'}
        task = self.pipeline.start(req)
        self.pipeline.reply(task['id'], 'm2', 'u', '补充需求')
        with self.assertRaises(ValueError):
            self.pipeline.spec_result(task['id'], {'status':'ready','contract':'旧契约'}, task['revision'])
        self.assertIsNone(self.store.claim('worker', 2))

    def test_interrupted_creation_is_not_blindly_retried(self):
        class Broken(FakeGitHub):
            def create_issue(self, *args): self.created.append(args); raise TimeoutError('unknown')
        gh = Broken(); app = Pipeline(self.store, gh, self.channel)
        req = {'channel':'feishu', 'bot':'b', 'tenant':'t', 'chat':'c', 'message':'m',
               'sender':'u', 'project':'p', 'text':'需求'}
        with self.assertRaises(TimeoutError): app.start(req)
        with self.assertRaises(RuntimeError): app.start(req)
        self.assertEqual(len(gh.created), 1)

if __name__ == '__main__': unittest.main()
