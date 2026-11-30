"""Zero-Feishu startup and DSH auto-discovery routing (Issue #188)."""
import tempfile
import unittest
from pathlib import Path

from pipeline.config import validate
from pipeline.core import Pipeline, Store
from pipeline.discovery import Discovery
from pipeline.dsh_outcomes import DshOutcomes
from pipeline.spec_worker import SpecWorker
from tests.test_discovery import GitHubFake, ChannelFake, item


class QuietChannel(ChannelFake):
    def __init__(self):
        super().__init__(); self.calls=[]
    def send_root(self,*args): self.calls.append(('send_root',args)); raise AssertionError('DSH must not send to Feishu')
    def create_thread(self,*args): self.calls.append(('create_thread',args)); raise AssertionError('DSH must not bind threads')
    def reply(self,*args): self.calls.append(('reply',args)); raise AssertionError('DSH must not reply via Feishu')


class DshConfigTest(unittest.TestCase):
    def test_dsh_route_without_bots_is_valid_and_normalized(self):
        for bots in ({}, None):
            cfg={'projects':{'p':{'repositories':['a/r'],'identity':'u','gh_config_dir':'/g',
                'auto_discovery':{'channel':'dsh'}}}}
            if bots is not None: cfg['bots']=bots
            result=validate(cfg)
            self.assertEqual(result['bots'],{})
            self.assertEqual(result['discovery_routes'],
                [{'project':'p','repo':'a/r','channel':'dsh','bot':'','tenant':'','chat':''}])

    def test_feishu_route_keeps_existing_shape(self):
        cfg={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repositories':['a/r'],
            'identity':'u','gh_config_dir':'/g','auto_discovery':{'bot':'b','chat':'g'}}}}
        route=validate(cfg)['discovery_routes'][0]
        self.assertEqual((route['channel'],route['bot'],route['tenant'],route['chat']),('feishu','b','t','g'))

    def test_invalid_dsh_configs_are_rejected(self):
        base={'bots':{},'projects':{'p':{'repositories':['a/r'],'identity':'u','gh_config_dir':'/g'}}}
        cfg={**base,'projects':{'p':{**base['projects']['p'],'auto_discovery':{'channel':'dsh','bot':'b'}}}}
        with self.assertRaises(ValueError): validate(cfg)
        cfg={**base,'projects':{'p':{**base['projects']['p'],'auto_discovery':{'channel':'dsh','chat':'g'}}}}
        with self.assertRaises(ValueError): validate(cfg)
        cfg={**base,'projects':{'p':{**base['projects']['p'],'auto_discovery':{'channel':'webhook'}}}}
        with self.assertRaises(ValueError): validate(cfg)


class DshDiscoveryTest(unittest.TestCase):
    def setUp(self):
        tmp=tempfile.TemporaryDirectory(); self.addCleanup(tmp.cleanup)
        self.path=Path(tmp.name)/'db'
        self.store=Store(self.path); self.github=GitHubFake(); self.channel=QuietChannel()
        self.route={'project':'p','repo':'a/r','channel':'dsh','bot':'','tenant':'','chat':''}
        self.clock=['2026-11-13T00:00:00Z']
        self.github.items=[item(1,'2026-11-13T00:01:00Z')]

    def discovery(self):
        return Discovery(self.store,self.github,self.channel,[self.route],clock=lambda:self.clock[0])

    def scan(self,discovery):
        self.clock[0]='2026-11-13T00:05:00Z'; discovery.scan(self.route)

    def test_scan_and_admit_create_dsh_task_without_feishu_calls_or_outbox(self):
        discovery=self.discovery()
        self.scan(discovery)
        task=discovery.admit_one()
        self.assertEqual((task['channel'],task['bot']),('dsh',''))
        self.assertIsNone(task['thread']); self.assertIsNone(task['root'])
        self.assertEqual(task['state'],'spec'); self.assertEqual(task['binding_state'],'bound')
        self.assertEqual(self.channel.calls,[])
        from pipeline.store import Store as Events
        with Events(self.path).connect() as db:
            self.assertEqual(db.execute('SELECT * FROM outbox').fetchall(),[])
        self.assertIsNone(discovery.admit_one())

    def test_reserved_task_is_not_spec_eligible_until_admission_completes(self):
        discovery=self.discovery()
        self.scan(discovery)
        original_snapshot=self.github.issue_snapshot
        self.github.issue_snapshot=lambda *args:(_ for _ in ()).throw(ConnectionError('snapshot unavailable'))
        try:
            with self.assertRaises(ConnectionError): discovery.admit_one()
        finally:
            self.github.issue_snapshot=original_snapshot
        with self.store.connection() as db:
            state=db.execute("SELECT state FROM discoveries WHERE issue='a/r#1'" ).fetchone()[0]
            binding=db.execute('SELECT binding_state FROM tasks').fetchone()[0]
            db.execute("UPDATE discoveries SET next_attempt=0 WHERE issue='a/r#1'")  # retry window elapsed
        self.assertEqual(state,'task'); self.assertEqual(binding,'unbound')
        self.assertIsNone(self.store.claim_spec('spec-w',1))
        task=self.discovery().admit_one()
        self.assertEqual(task['binding_state'],'bound')
        claimed=self.store.claim_spec('spec-w',1)
        self.assertIsNotNone(claimed); self.assertEqual(claimed['id'],task['id'])

    def test_restart_does_not_duplicate_and_base_dedup_holds(self):
        discovery=self.discovery()
        self.scan(discovery); self.assertIsNotNone(discovery.admit_one())
        discovery=self.discovery()
        self.scan(discovery)
        self.assertIsNone(discovery.admit_one())
        with self.store.connection() as db:
            self.assertEqual(db.execute('SELECT COUNT(*) FROM tasks').fetchone()[0],1)
            self.assertEqual(db.execute("SELECT state FROM discoveries WHERE issue='a/r#1'").fetchone()[0],'done')

    def test_discovery_checkpoint_survives_failed_scan_then_recovers(self):
        discovery=self.discovery()
        self.github.fail=True
        with self.assertRaises(RuntimeError): self.scan(discovery)
        self.github.fail=False
        self.scan(self.discovery())
        self.assertEqual(self.discovery().admit_one()['issue'],'a/r#1')


class DshSpecTest(unittest.TestCase):
    def setUp(self):
        tmp=tempfile.TemporaryDirectory(); self.addCleanup(tmp.cleanup)
        self.path=Path(tmp.name)/'db'
        self.store=Store(self.path); self.dsh=DshOutcomes(self.store)
        self.channel=QuietChannel()
        self.github=GitHubFake(); self.github.items=[item(1,'2026-11-13T00:00:00Z')]
        self.github.append_note=lambda *args: None
        self.pipeline=Pipeline(self.store,self.github,self.channel,dsh=self.dsh)

    def make_task(self,issue='a/r#1'):
        task,_=self.store.begin({'channel':'dsh','bot':'','tenant':'','chat':'','message':'github:'+issue,
            'sender':'','project':'p','text':'需求','issue':issue})
        with self.store.connection() as db:
            db.execute("UPDATE tasks SET binding_state='bound' WHERE id=?",(task['id'],))
        return self.store.task(task['id'])

    def outcomes(self):
        return self.dsh.read()

    def test_claimed_task_holds_slot_and_persists_question(self):
        task=self.make_task()
        claims=[]
        class Runner:
            def spec(self,*args,**kwargs):
                claims.append(self_probe.claim_spec('probe',9))
                return {'status':'question','text':'需要补充上下文吗？'}
        self_probe=self.store
        self.assertEqual(SpecWorker(self.store,self.pipeline,Runner(),1).run_one('w'),'question')
        self.assertEqual(claims,[None])  # claim is held while Spec runs
        self.assertEqual(self.channel.calls,[])
        rows=self.outcomes()
        self.assertEqual([(r['kind'],r['task_id'],r['revision']) for r in rows],[('question',task['id'],1)])
        self.assertIn('需要补充上下文吗？',rows[0]['text'])
        self.assertEqual(self.store.running_specs(),[])
        self.assertEqual(self.dsh.awaiting_questions()[0]['task_id'],task['id'])

    def test_ready_and_blocked_outcomes_are_persisted(self):
        class Runner:
            def __init__(self,result): self.result=result
            def spec(self,*args,**kwargs): return self.result
        # Blocked first: the queued job of a ready task would win scheduler priority.
        blocked=self.make_task('a/r#3')
        SpecWorker(self.store,self.pipeline,Runner({'status':'blocked','reason':'缺凭据'}),1).run_one('w')
        self.assertEqual(self.outcomes()[-1]['kind'],'blocked')
        self.assertEqual(self.store.task(blocked['id'])['state'],'blocked')
        task=self.make_task()
        SpecWorker(self.store,self.pipeline,Runner({'status':'ready','contract':'契约'}),1).run_one('w')
        self.assertEqual(self.outcomes()[-1]['kind'],'ready')
        self.assertEqual(self.store.task(task['id'])['state'],'queued')
        self.assertEqual(self.channel.calls,[])

    def test_registered_spec_run_persists_progress_row_even_if_finished_before_tick(self):
        task=self.make_task()
        claimed=self.store.claim_spec('w',1)
        self.store.register_spec_process(task['id'],'w',claimed['revision'],123,'marker','/tmp/events','/tmp/spec.log')
        with self.store.connection() as db:
            rows=[dict(r) for r in db.execute('SELECT * FROM progress_runs')]
        self.assertEqual([(r['task_id'],r['phase'],r['finished']) for r in rows],[(task['id'],'Spec',0)])
        self.assertIn('/tmp/spec.log',[r['run_path'] for r in rows])
        self.store.finish_spec(task['id'],'w',claimed['revision'])  # finish before any tick
        from pipeline.progress import ProgressReporter
        reporter=ProgressReporter(self.store,self.channel,self.channel,lambda *args: False)
        reporter.tick()
        with self.store.connection() as db:
            row=db.execute('SELECT * FROM progress_runs').fetchone()
            outbox=db.execute("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='outbox'").fetchone()[0]
        self.assertEqual(row['finished'],1)
        self.assertFalse(outbox)  # no outbox table even created on this store
        self.assertEqual(self.channel.calls,[])

    def test_obsolete_question_is_hidden_after_new_revision(self):
        task=self.make_task()
        class Runner:
            def __init__(self,result): self.result=result
            def spec(self,*args,**kwargs): return self.result
        SpecWorker(self.store,self.pipeline,Runner({'status':'question','text':'旧问题'}),1).run_one('w')
        self.assertEqual(len(self.dsh.awaiting_questions()),1)
        self.store.append_reply(task['id'],'m1','user','答复'); self.store.note_state(task['id'],'m1','sent')
        SpecWorker(self.store,self.pipeline,Runner({'status':'question','text':'新问题'}),1).run_one('w')
        current=self.dsh.awaiting_questions()
        self.assertEqual(len(current),1)
        self.assertIn('新问题',current[0]['text'])

    def test_outcome_dedup_survives_recovery_replay(self):
        task=self.make_task()
        for _ in range(2):
            self.dsh.record(task,'question','同一问题')
        self.assertEqual(len(self.outcomes()),1)

    def test_spec_failure_records_reconcile_outcome(self):
        self.make_task()
        class Runner:
            def spec(self,*args,**kwargs): raise RuntimeError('boom')
        self.assertEqual(SpecWorker(self.store,self.pipeline,Runner(),1).run_one('w'),'reconcile')
        rows=self.outcomes()
        self.assertEqual(rows[-1]['kind'],'reconcile')
        self.assertIn('待核对',rows[-1]['text'])
        self.assertEqual(self.channel.calls,[])
        self.assertEqual(self.store.task(rows[-1]['task_id'])['state'],'unknown')

    def test_feishu_tasks_still_reply_through_channel(self):
        task,_=self.store.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
            'sender':'u','project':'p','text':'需求','issue':'a/r#2'})
        self.store.bind(task['id'],'root','thread')
        sent=[]
        channel=type('Channel',(),{'reply':lambda self,*a:sent.append(a)})()
        Pipeline(self.store,self.github,channel).notify(self.store.task(task['id']),'你好','k','question')
        self.assertEqual(len(sent),1)
        self.assertEqual(self.outcomes(),[])


if __name__=='__main__': unittest.main()
