import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store as Tasks
from pipeline.store import Store as Events
from pipeline.status import snapshot

class StatusTest(unittest.TestCase):
    def test_reports_uncertain_event_and_message_without_payload(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; Tasks(path); s=Events(path)
            s.receive_event('b','t','e',{'text':'私人内容'})
            s.claim_event('w'); s.recover_event_claims(set())
            s.queue_message('b','t','m','root',{'text':'回复内容'})
            s.claim_message('w'); s.recover_message_claims(set())
            value=snapshot(path)
            self.assertEqual(value['events_reconcile'][0]['event_id'],'e')
            self.assertEqual(value['messages_reconcile'][0]['id'],'m')
            self.assertNotIn('私人内容',str(value))
            self.assertNotIn('回复内容',str(value))

if __name__=='__main__': unittest.main()
