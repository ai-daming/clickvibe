import os
import unittest
from pipeline.process_identity import marker, is_alive

class ProcessIdentityTest(unittest.TestCase):
    def test_current_process_marker_and_pid_reuse_check(self):
        stamp=marker(os.getpid())
        self.assertTrue(stamp)
        self.assertTrue(is_alive(os.getpid(),stamp))
        self.assertFalse(is_alive(os.getpid(),stamp+'-changed'))
        self.assertFalse(is_alive(99999999,stamp))

if __name__=='__main__': unittest.main()
