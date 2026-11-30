import tempfile
import unittest
from pathlib import Path
from pipeline.service_lock import service_lock

class ServiceLockTest(unittest.TestCase):
    def test_second_instance_cannot_recover_live_workers(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db.lock'
            with service_lock(path):
                with self.assertRaises(RuntimeError):
                    with service_lock(path): pass
            with service_lock(path): pass

if __name__=='__main__': unittest.main()
