import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import time
import unittest

ROOT=Path(__file__).resolve().parents[1]
class ServiceSmokeTest(unittest.TestCase):
    def test_listener_is_spawnable_when_service_runs_as_module(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); marker=root/'connected'; fake=root/'lark_oapi.py'
            fake.write_text('''\nimport os\nclass LogLevel: WARNING=30\nclass Builder:\n def register_p2_im_message_receive_v1(self, callback): return self\n def build(self): return self\nclass EventDispatcherHandler:\n @staticmethod\n def builder(*args): return Builder()\nclass Client:\n def __init__(self,*args,**kwargs): pass\n def start(self): open(os.environ["LISTENER_MARKER"],"w").write("started")\nclass ws: Client=Client\n''')
            code='''from multiprocessing import get_context\nfrom pipeline.channels.feishu.listener import listener_process\np=get_context("spawn").Process(target=listener_process,args=("b",{"app_id":"x","open_id":"o","domain":"https://example.test","app_secret_env":"SECRET"},"'''+str(root/'state.db')+'''"))\np.start();p.join(10)\nraise SystemExit(p.exitcode if p.exitcode is not None else 1)\n'''
            env={**os.environ,'SECRET':'test','LISTENER_MARKER':str(marker),'PYTHONPATH':str(root)+os.pathsep+str(ROOT)}
            subprocess.run([sys.executable,'-c',code],cwd=root,env=env,check=True,capture_output=True,text=True,timeout=15)
            self.assertEqual(marker.read_text(),'started')

    def test_service_starts_and_stops_without_configured_bots(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); config=root/'config.json'; database=root/'state.db'
            config.write_text(json.dumps({'database':str(database),'workers':2,'bots':{},'projects':{}}))
            process=subprocess.Popen([sys.executable,'-m','pipeline','--config',str(config)],cwd=ROOT,
                                     stdout=subprocess.DEVNULL,stderr=subprocess.PIPE,text=True)
            try:
                deadline=time.monotonic()+8
                while time.monotonic()<deadline and not database.exists() and process.poll() is None:
                    time.sleep(.05)
                self.assertTrue(database.exists(),'service did not initialize database')
                process.send_signal(signal.SIGTERM)
                _,error=process.communicate(timeout=8)
                self.assertEqual(process.returncode,0,error)
                status=subprocess.run([sys.executable,'-m','pipeline','--config',str(config),'--status'],cwd=ROOT,
                                      capture_output=True,text=True,timeout=8,check=True)
                self.assertEqual(json.loads(status.stdout)['tasks'],[])
            finally:
                if process.poll() is None:
                    process.kill(); process.communicate(timeout=5)

if __name__=='__main__': unittest.main()
