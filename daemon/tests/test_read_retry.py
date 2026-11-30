import subprocess
import unittest
from unittest.mock import patch
from pipeline.read_retry import run_read,ReadOperationError


class ReadRetryTest(unittest.TestCase):
    def test_unknown_failure_keeps_actionable_detail_without_credentials(self):
        def run(*args,**kwargs):
            raise subprocess.CalledProcessError(2,['git'],stderr='fatal: unable to process https://user:secret@example.invalid/path token=abc')
        with self.assertRaises(ReadOperationError) as caught:
            run_read(run,['git'],operation='检出代码',timeout=10)
        self.assertIn('unable to process',str(caught.exception))
        self.assertNotIn('secret',str(caught.exception)); self.assertNotIn('abc',str(caught.exception))
    def test_transient_network_failure_then_success(self):
        calls=[]
        def run(*args,**kwargs):
            calls.append(True)
            if len(calls)<3: raise subprocess.CalledProcessError(128,['git'],stderr='fatal: unable to access: connection timed out')
            return subprocess.CompletedProcess(['git'],0,'ok','')
        with patch('pipeline.read_retry.time.sleep'):
            result=run_read(run,['git'],operation='检出代码',timeout=10)
        self.assertEqual(result.stdout,'ok'); self.assertEqual(len(calls),3)

    def test_authentication_error_is_not_retried(self):
        calls=[]
        def run(*args,**kwargs):
            calls.append(True); raise subprocess.CalledProcessError(1,['gh'],stderr='HTTP 401: Bad credentials')
        with self.assertRaises(ReadOperationError) as caught:
            run_read(run,['gh'],operation='查询 Issue',timeout=10)
        self.assertEqual(len(calls),1); self.assertIn('认证',str(caught.exception))

    def test_timeout_reports_stage_and_attempts(self):
        def run(*args,**kwargs): raise subprocess.TimeoutExpired(['git'],10)
        with patch('pipeline.read_retry.time.sleep'), self.assertRaises(ReadOperationError) as caught:
            run_read(run,['git'],operation='检出代码',timeout=10)
        self.assertIn('检出代码',str(caught.exception)); self.assertIn('超时',str(caught.exception)); self.assertIn('3 次',str(caught.exception))
