import tempfile
import unittest
from pathlib import Path

from pipeline.intake import IntakeStore


class IntakeStoreTest(unittest.TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory(); self.addCleanup(self.tmp.cleanup)
        self.db=IntakeStore(Path(self.tmp.name)/'db')
        self.request={'channel':'feishu','bot':'bot','tenant':'tenant','chat':'chat','message':'root',
                      'sender':'owner','project':'p','text':'需要导出','issue':None}

    def test_collects_once_and_requires_requester_completion(self):
        intake,created=self.db.begin(self.request,now=100)
        self.assertTrue(created); self.db.bind(intake['id'],'root','thread')
        self.assertFalse(self.db.begin(self.request,now=101)[1])
        self.assertEqual(self.db.record(intake['id'],'m1','helper','还需要历史数据','supplement',now=102),'collecting')
        self.assertEqual(self.db.record(intake['id'],'m2','helper','这些就够了','complete',now=103),'ask_requester')
        self.assertEqual(self.db.record(intake['id'],'m3','owner','还要截图','supplement',now=104),'collecting')
        self.assertEqual(self.db.record(intake['id'],'m4','owner','我说完了','complete',now=105),'ready')
        self.assertEqual(self.db.record(intake['id'],'m4','owner','我说完了','complete',now=106),'duplicate')
        self.assertEqual(self.db.get(intake['id'])['state'],'ready')
        self.assertEqual([m['text'] for m in self.db.messages(intake['id'])],['还需要历史数据','这些就够了','还要截图','我说完了'])

    def test_reminder_only_once_until_new_input_and_survives_reopen(self):
        from pipeline.store import Store as MessageStore
        MessageStore(Path(self.tmp.name)/'db')
        intake,_=self.db.begin(self.request,now=100); self.db.bind(intake['id'],'root','thread')
        self.assertEqual(self.db.queue_reminders(now=579),0)
        self.assertEqual(self.db.queue_reminders(now=580),1)
        again=IntakeStore(Path(self.tmp.name)/'db')
        self.assertEqual(again.queue_reminders(now=1200),0)
        again.record(intake['id'],'m','owner','补充','supplement',now=1201)
        self.assertEqual(again.queue_reminders(now=1681),1)

    def test_cancel_by_owner_and_existing_issue_start(self):
        task,_=self.db.begin({**self.request,'issue':'a/r#1'},now=1)
        self.assertEqual(self.db.record(task['id'],'m','owner','直接按现有内容开始','complete',now=2),'ready')
        other,_=self.db.begin({**self.request,'message':'other'},now=1)
        self.assertEqual(self.db.record(other['id'],'c','helper','取消','cancel',now=2),'ask_requester')
        self.assertEqual(self.db.record(other['id'],'c2','owner','取消','cancel',now=3),'cancelled')

    def test_only_one_worker_can_claim_thread_binding_and_uncertain_binding_is_not_repeated(self):
        item,_=self.db.begin(self.request,now=1)
        self.assertTrue(self.db.claim_binding(item['id']))
        self.assertFalse(self.db.claim_binding(item['id']))
        self.db.recover_bindings()
        self.assertEqual(self.db.get(item['id'])['binding_state'],'unknown')
        self.assertFalse(self.db.claim_binding(item['id']))

    def test_bound_thread_is_scoped_to_bot_tenant_and_chat(self):
        item,_=self.db.begin(self.request,now=1); self.db.bind(item['id'],'root','thread')
        self.assertEqual(self.db.by_thread('feishu','bot','tenant','chat','thread')['id'],item['id'])
        self.assertIsNone(self.db.by_thread('feishu','bot','tenant','other','thread'))

    def test_uploaded_file_is_persisted_with_its_sender(self):
        item,_=self.db.begin(self.request,now=1)
        self.db.save_attachment(item['id'],'message','helper','debug.log','/local/debug.log')
        self.db.save_attachment(item['id'],'message','helper','debug.log','/local/debug.log')
        files=self.db.attachments(item['id'])
        self.assertEqual(len(files),1)
        self.assertEqual((files[0]['sender'],files[0]['name']),('helper','debug.log'))

    def test_unknown_upload_is_never_retried_blindly(self):
        item,_=self.db.begin(self.request,now=1)
        self.db.save_attachment(item['id'],'message','helper','debug.log','/local/debug.log')
        self.assertTrue(self.db.claim_upload(item['id'],'message'))
        self.assertFalse(self.db.claim_upload(item['id'],'message'))
        self.db.recover_uploads()
        self.assertEqual(self.db.attachments(item['id'])[0]['upload_state'],'unknown')
        self.assertFalse(self.db.claim_upload(item['id'],'message'))

    def test_reminder_is_queued_atomically_for_restart(self):
        from pipeline.store import Store as MessageStore
        messages=MessageStore(Path(self.tmp.name)/'db')
        item,_=self.db.begin(self.request,now=100); self.db.bind(item['id'],'root','thread')
        self.assertEqual(self.db.queue_reminders(now=580),1)
        self.assertEqual(self.db.queue_reminders(now=1000),0)
        pending=messages.pending_messages()
        self.assertEqual(len(pending),1)
        import json
        self.assertEqual(json.loads(pending[0]['payload'])['mention'],'owner')
        self.assertEqual(pending[0]['root'],'root')

    def test_history_is_ordered_before_live_events_after_restart(self):
        from pipeline.store import Store as MessageStore
        messages=MessageStore(Path(self.tmp.name)/'db')
        item,_=self.db.begin(self.request,now=1); self.db.bind(item['id'],'root','thread')
        messages.receive_event('bot','tenant','live',{'chat':'chat','thread':'thread','message_id':'live'})
        self.db.prepare_history_recovery()
        payloads=[{'chat':'chat','thread':'thread','message_id':'old1'}, {'chat':'chat','thread':'thread','message_id':'old2'}]
        self.assertTrue(self.db.import_history(item['id'],payloads))
        self.assertFalse(self.db.get(item['id'])['history_recovery'])
        first=messages.claim_event('w'); self.assertEqual(first['payload']['message_id'],'old1')
        messages.finish_event('bot','tenant',first['event_id'],'w','done')
        second=messages.claim_event('w'); self.assertEqual(second['payload']['message_id'],'old2')

    def test_history_recovery_waits_for_inflight_thread_event(self):
        from pipeline.store import Store as MessageStore
        messages=MessageStore(Path(self.tmp.name)/'db')
        item,_=self.db.begin(self.request,now=1); self.db.bind(item['id'],'root','thread')
        messages.receive_event('bot','tenant','live',{'chat':'chat','thread':'thread','message_id':'live'})
        messages.claim_event('w'); self.db.prepare_history_recovery()
        self.assertFalse(self.db.import_history(item['id'],[]))
        self.assertTrue(self.db.get(item['id'])['history_recovery'])

    def test_pending_followup_prevents_creation_and_can_retract_completion(self):
        from pipeline.store import Store as MessageStore
        events=MessageStore(Path(self.tmp.name)/'db')
        item,_=self.db.begin(self.request,now=1); self.db.bind(item['id'],'root','thread')
        self.db.record(item['id'],'done','owner','说完了','complete',now=2)
        events.receive_event('bot','tenant','later',{'chat':'chat','thread':'thread','message_id':'later'})
        self.assertFalse(self.db.claim_promotion(item['id']))
        events.claim_event('w')
        self.db.record(item['id'],'later','owner','等一下还有图','hold',now=3)
        events.finish_event('bot','tenant','later','w','done')
        self.assertEqual(self.db.get(item['id'])['state'],'collecting')
        self.assertFalse(self.db.claim_promotion(item['id']))
