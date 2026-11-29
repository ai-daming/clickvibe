import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from pipeline.repository_selection import select_repository


class RepositorySelectionTest(unittest.TestCase):
    def test_model_interprets_natural_answer_and_restricts_output(self):
        with tempfile.TemporaryDirectory() as tmp:
            config=Path(tmp)/'runner.json'
            config.write_text(json.dumps({'agent_cli':'pi','spec_model':'example/model'}))
            project={'config':str(config),'repositories':['org/api','org/web']}
            calls=[]
            def run(args, **kw):
                calls.append((args,kw))
                return subprocess.CompletedProcess(args,0,'{"repository":"org/web"}','')
            self.assertEqual(select_repository(project,'导出','前端那个',run),'org/web')
            self.assertIn('--no-tools',calls[0][0])
            self.assertIn('example/model',calls[0][0])
            def outside(args, **kw):
                return subprocess.CompletedProcess(args,0,'{"repository":"other/repo"}','')
            self.assertIsNone(select_repository(project,'导出','前端那个',outside))

    def test_model_failure_does_not_guess(self):
        with tempfile.TemporaryDirectory() as tmp:
            config=Path(tmp)/'runner.json'; config.write_text('{}')
            project={'config':str(config),'repositories':['org/api','org/web']}
            def fail(*args,**kwargs): raise subprocess.TimeoutExpired('pi',60)
            self.assertIsNone(select_repository(project,'导出','前端',fail))
