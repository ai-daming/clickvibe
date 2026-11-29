import io
import tempfile
import unittest
from pathlib import Path
from pipeline.channels.feishu.resource import download_resource


class ResourceTest(unittest.TestCase):
    def test_saves_exact_bytes_and_uses_message_resource_endpoint(self):
        calls=[]
        class Response(io.BytesIO):
            def __enter__(self): return self
            def __exit__(self,*args): self.close()
        def fetch(request,timeout):
            calls.append(request); return Response(b'log contents\x00')
        with tempfile.TemporaryDirectory() as tmp:
            result=download_resource('https://open.feishu.cn',lambda:'token','om-x','file-key','file',Path(tmp)/'data',open_url=fetch)
            self.assertEqual(result.read_bytes(),b'log contents\x00')
            self.assertIn('/messages/om-x/resources/file-key?type=file',calls[0].full_url)

    def test_failed_download_does_not_leave_success_file(self):
        def fetch(*args,**kwargs): raise OSError('unavailable')
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'data'
            with self.assertRaises(OSError): download_resource('https://open.feishu.cn',lambda:'token','m','k','image',path,open_url=fetch)
            self.assertFalse(path.exists())
