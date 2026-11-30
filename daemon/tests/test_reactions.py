import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store as TaskStore
from pipeline.store import Store as MessageStore
from pipeline.reactions import ReactionManager
from pipeline.progress import ProgressReporter


class Channel:
    clients={('b','t'):object()}
    def __init__(self): self.added=[]; self.removed=[]
    def add_reaction(self,b,t,message,emoji):
        ident=f'id-{len(self.added)}'; self.added.append((message,emoji,ident)); return ident
    def remove_reaction(self,b,t,message,ident): self.removed.append((message,ident))


class ReactionTest(unittest.TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory(); self.addCleanup(self.tmp.cleanup)
        path=Path(self.tmp.name)/'db'; self.tasks=TaskStore(path); self.msg=MessageStore(path); self.ch=Channel()
        self.manager=ReactionManager(self.tasks,self.msg,self.ch); self.manager.is_alive=lambda *args: True
        self.progress=ProgressReporter(self.tasks,self.msg,self.ch,is_alive=lambda *args:True)
        request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'root','sender':'u',
                 'project':'p','text':'需求','issue':'a/r#14'}
        self.task,_=self.tasks.begin(request); self.tasks.bind(self.task['id'],'root','thread')

    def drain(self):
        for _ in range(30):
            self.manager.sync()
            if self.manager.deliver_one() is None: return
        self.fail('reaction queue did not drain')

    def test_plane_only_while_process_is_alive_and_removed_when_finished(self):
        self.drain(); self.assertEqual(self.ch.added,[])
        self.tasks.claim_spec('s')
        log=Path(self.tmp.name)/'log'; log.write_text('working')
        self.tasks.register_spec_process(self.task['id'],'s',1,123,'marker','events',str(log))
        self.progress.tick(); item=self.msg.claim_message('send')
        self.msg.finish_message('b','t',item['id'],'send','sent','progress')
        self.drain()
        self.assertEqual({x[:2] for x in self.ch.added},{('root','StatusInFlight'),('progress','StatusInFlight')})
        self.tasks.finish_spec(self.task['id'],'s',1); self.drain()
        self.assertEqual({x[0] for x in self.ch.removed},{'root','progress'})
        self.assertEqual(len(self.ch.added),2)

    def test_old_owned_get_is_removed_without_replacing_it(self):
        with self.msg.connect() as db:
            db.execute("INSERT INTO reactions(app,tenant,message_id,role,desired,applied,reaction_id) VALUES('b','t','old','incoming','Get','Get','own-reaction')")
        self.drain()
        self.assertEqual(self.ch.removed,[('old','own-reaction')])
        self.assertEqual(self.ch.added,[])

    def test_stale_running_record_does_not_show_plane(self):
        self.tasks.claim_spec('s')
        self.tasks.register_spec_process(self.task['id'],'s',1,123,'marker','events','log')
        self.manager.is_alive=lambda *args:False
        self.drain()
        self.assertEqual(self.ch.added,[])

    def test_merged_issue_has_done_on_root_without_reacting_to_messages(self):
        self.tasks.claim_spec('s'); self.tasks.finish_spec(self.task['id'],'s',1)
        self.tasks.ready(self.task['id'],'contract',1); job=self.tasks.claim('dev',2)
        self.tasks.finish_job(job['id'],'dev','merged',pr='3')
        self.drain()
        self.assertEqual([item[:2] for item in self.ch.added],[('root','DONE')])

    def test_discovered_issue_uses_real_thread_root_for_plane_and_done(self):
        with self.tasks.connection() as db:
            db.execute('UPDATE tasks SET request_message=? WHERE id=?',('github:a/r#14',self.task['id']))
        self.tasks.ready(self.task['id'],'contract',1); job=self.tasks.claim('dev',1)
        self.tasks.register_process(job['id'],'dev',123,'marker','events','log')
        self.drain()
        self.assertEqual([item[:2] for item in self.ch.added],[('root','StatusInFlight')])
        self.tasks.finish_job(job['id'],'dev','merged',pr='3'); self.drain()
        self.assertEqual([item[:2] for item in self.ch.added],
                         [('root','StatusInFlight'),('root','DONE')])

    def test_interrupted_status_changes_to_flight_when_processing_resumes(self):
        self.tasks.claim_spec('s')
        self.tasks.register_spec_process(self.task['id'],'s',1,123,'marker','events','log')
        self.drain()
        self.tasks.mark_spec_uncertain(self.task['id'],'s',1,known_stopped=True); self.drain()
        self.assertEqual(self.ch.added[-1][:2],('root','ERROR'))
        self.tasks.release_spec(self.task['id'],lambda *_:False); self.drain()
        self.assertEqual(self.ch.added[-1][:2],('root','ERROR'))
        self.tasks.claim_spec('again')
        self.tasks.register_spec_process(self.task['id'],'again',1,456,'marker','events','log'); self.drain()
        self.assertEqual(self.ch.added[-1][:2],('root','StatusInFlight'))

    def test_blocked_task_shows_error_not_done(self):
        self.tasks.ready(self.task['id'],'contract',1); job=self.tasks.claim('dev',1)
        self.tasks.finish_job(job['id'],'dev','blocked',known_stopped=True); self.drain()
        self.assertEqual([item[:2] for item in self.ch.added],[('root','ERROR')])

    def test_uncertain_remote_result_is_not_repeated(self):
        self.tasks.claim_spec('s')
        self.tasks.register_spec_process(self.task['id'],'s',1,123,'marker','events','log')
        self.ch.add_reaction=lambda *args: (_ for _ in ()).throw(TimeoutError('timeout'))
        self.manager.sync(); self.assertEqual(self.manager.deliver_one(),'uncertain')
        self.manager.sync(); self.assertIsNone(self.manager.deliver_one())
        self.assertEqual(self.tasks.task(self.task['id'])['state'],'spec')
