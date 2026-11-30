import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store
from pipeline.discovery import Discovery


class GitHubFake:
    def __init__(self): self.items=[]; self.fail=False
    def created_since(self, project, repo, since):
        if self.fail: raise RuntimeError('offline')
        return [x.copy() for x in self.items if x['created_at'] >= since]
    def issue_snapshot(self, project, issue):
        return next(x.copy() for x in self.items if str(x['number']) == issue.rsplit('#',1)[1])


class ChannelFake:
    def __init__(self): self.roots=[]; self.threads=[]; self.fail_root=False
    def send_root(self, bot, tenant, chat, text, request_id):
        self.roots.append(request_id)
        if self.fail_root: raise TimeoutError('outcome unknown')
        return 'root-'+request_id
    def create_thread(self, bot, tenant, root, text, request_id):
        self.threads.append(request_id)
        return root,'thread-'+request_id


def item(n, created, state='open'):
    return {'number':n,'created_at':created,'state':state,'title':f'Issue {n}',
            'body':'需求','author':'alice','updated_at':created,'comments':[]}


class DiscoveryTest(unittest.TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory(); self.addCleanup(self.tmp.cleanup)
        self.store=Store(Path(self.tmp.name)/'db')
        self.github=GitHubFake(); self.channel=ChannelFake()
        self.now=['2026-11-13T00:00:00Z']
        self.route={'project':'p','repo':'a/r','bot':'b','tenant':'t','chat':'g'}
        self.d=Discovery(self.store,self.github,self.channel,[self.route],clock=lambda:self.now[0])

    def test_discover_new_issue_then_create_conversation_and_spec_task(self):
        self.github.items=[item(1,'2026-11-12T23:59:00Z'),item(2,'2026-11-13T00:01:00Z')]
        self.now[0]='2026-11-13T00:05:00Z'; self.d.scan(self.route)
        task=self.d.admit_one()
        self.assertEqual(task['issue'],'a/r#2')
        self.assertEqual(task['state'],'spec'); self.assertTrue(task['thread'])
        self.assertEqual(task['requester'],'')
        self.assertIn('alice',task['request_text'])
        self.d.scan(self.route); self.assertIsNone(self.d.admit_one())
        self.assertEqual(len(self.channel.roots),1)

    def test_same_second_issues_are_admitted_in_creation_number_order(self):
        self.github.items=[item(10,'2026-11-13T00:01:00Z'),item(2,'2026-11-13T00:01:00Z')]
        self.now[0]='2026-11-13T00:05:00Z'; self.d.scan(self.route)
        self.assertEqual(self.d.admit_one()['issue'],'a/r#2')
        self.assertEqual(self.d.admit_one()['issue'],'a/r#10')

    def test_scan_failure_keeps_checkpoint_and_recovery_includes_offline_issue(self):
        self.now[0]='2026-11-13T00:05:00Z'; self.github.fail=True
        with self.assertRaises(RuntimeError): self.d.scan(self.route)
        self.github.fail=False; self.github.items=[item(3,'2026-11-13T00:02:00Z')]
        self.now[0]='2026-11-13T00:15:00Z'; self.d.scan(self.route)
        self.assertEqual(self.d.admit_one()['issue'],'a/r#3')

    def test_disable_and_reenable_starts_new_discovery_boundary(self):
        self.now[0]='2026-11-13T00:10:00Z'
        Discovery(self.store,self.github,self.channel,[],clock=lambda:self.now[0])
        self.github.items=[item(3,'2026-11-13T00:15:00Z'),item(4,'2026-11-13T00:21:00Z')]
        self.now[0]='2026-11-13T00:20:00Z'
        self.d=Discovery(self.store,self.github,self.channel,[self.route],clock=lambda:self.now[0])
        self.now[0]='2026-11-13T00:25:00Z'; self.d.scan(self.route)
        self.assertEqual(self.d.admit_one()['issue'],'a/r#4')
        self.assertIsNone(self.d.admit_one())

    def test_unknown_root_send_is_not_repeated(self):
        self.github.items=[item(4,'2026-11-13T00:01:00Z')]
        self.now[0]='2026-11-13T00:05:00Z'; self.d.scan(self.route)
        self.channel.fail_root=True
        with self.assertRaises(TimeoutError): self.d.admit_one()
        self.channel.fail_root=False
        self.assertIsNone(self.d.admit_one()); self.assertEqual(len(self.channel.roots),1)
        with self.store.connection() as db:
            task_id=db.execute('SELECT task_id FROM discoveries').fetchone()['task_id']
        self.assertEqual(self.store.task(task_id)['binding_state'],'unknown')
        self.store.resolve_binding(task_id,'verified-root','verified-thread')
        self.assertIsNone(self.d.admit_one())
        with self.store.connection() as db:
            self.assertEqual(db.execute('SELECT state FROM discoveries').fetchone()['state'],'done')

    def test_interrupted_external_send_requires_reconciliation_on_restart(self):
        self.github.items=[item(4,'2026-11-13T00:01:00Z')]
        self.now[0]='2026-11-13T00:05:00Z'; self.d.scan(self.route)
        reserved=self.d._reserve()
        self.d._transition(reserved['issue'],'task','root_sending')
        self.d=Discovery(self.store,self.github,self.channel,[self.route],clock=lambda:self.now[0])
        self.assertIsNone(self.d.admit_one()); self.assertEqual(self.channel.roots,[])
        self.assertEqual(self.store.task(reserved['task_id'])['binding_state'],'unknown')

    def test_verified_existing_root_resumes_at_thread_without_sending_again(self):
        from pipeline.discovery import resolve_unknown
        self.github.items=[item(4,'2026-11-13T00:01:00Z')]
        self.now[0]='2026-11-13T00:05:00Z'; self.d.scan(self.route)
        self.channel.fail_root=True
        with self.assertRaises(TimeoutError): self.d.admit_one()
        resolve_unknown(self.store,'a/r#4','verified-root')
        self.channel.fail_root=False
        task=self.d.admit_one()
        self.assertEqual(task['root'],'verified-root'); self.assertTrue(task['thread'])
        self.assertEqual(len(self.channel.roots),1)

    def test_confirmed_absent_root_can_retry_after_reconciliation(self):
        from pipeline.discovery import resolve_unknown
        self.github.items=[item(4,'2026-11-13T00:01:00Z')]
        self.now[0]='2026-11-13T00:05:00Z'; self.d.scan(self.route)
        self.channel.fail_root=True
        with self.assertRaises(TimeoutError): self.d.admit_one()
        resolve_unknown(self.store,'a/r#4')
        self.channel.fail_root=False
        self.assertTrue(self.d.admit_one()['thread'])
        self.assertEqual(len(self.channel.roots),2)

    def test_closed_and_existing_issue_not_restarted(self):
        existing={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
                  'sender':'u','project':'p','text':'已有','issue':'a/r#5'}
        self.store.begin(existing)
        self.github.items=[item(5,'2026-11-13T00:01:00Z'),item(6,'2026-11-13T00:02:00Z','closed')]
        self.now[0]='2026-11-13T00:05:00Z'; self.d.scan(self.route)
        self.assertIsNone(self.d.admit_one()); self.assertEqual(self.channel.roots,[])

    def test_waits_for_feishu_issue_creation_to_finish(self):
        import hashlib,json
        existing={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
                  'sender':'u','project':'p','text':'创建中','repository':'a/r'}
        task,_=self.store.begin(existing)
        self.github.items=[item(7,'2026-11-13T00:01:00Z')]
        identity=json.dumps(['feishu','b','t','m'],ensure_ascii=False,separators=(',',':'))
        self.github.items[0]['body']+='\n接入请求：'+hashlib.sha256(identity.encode()).hexdigest()[:32]
        self.now[0]='2026-11-13T00:05:00Z'; self.d.scan(self.route)
        self.assertIsNone(self.d.admit_one())
        self.store.attach_issue(task['id'],'a/r#7')
        self.assertIsNone(self.d.admit_one()); self.assertEqual(self.channel.roots,[])

    def test_unrelated_incomplete_issue_creation_does_not_block_new_issue(self):
        request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
                 'sender':'u','project':'p','text':'创建中','repository':'a/r'}
        self.store.begin(request)
        self.github.items=[item(8,'2026-11-13T00:01:00Z')]
        self.now[0]='2026-11-13T00:05:00Z'; self.d.scan(self.route)
        self.assertEqual(self.d.admit_one()['issue'],'a/r#8')

    def test_same_author_with_unresolved_creation_waits_even_if_marker_was_removed(self):
        request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
                 'sender':'u','project':'p','text':'创建中','repository':'a/r'}
        task,_=self.store.begin(request)
        self.github.projects={'p':{'identity':'alice'}}
        self.github.items=[item(8,'2026-11-13T00:01:00Z')]
        self.now[0]='2026-11-13T00:05:00Z'; self.d.scan(self.route)
        self.assertIsNone(self.d.admit_one())
        self.store.attach_issue(task['id'],'a/r#8')
        self.assertIsNone(self.d.admit_one()); self.assertEqual(self.channel.roots,[])
