import json
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch
from contextlib import nullcontext
from pipeline.intake_summary import summarize, SummaryError


class IntakeSummaryTest(unittest.TestCase):
    def test_model_network_error_is_retried_and_recovers(self):
        with tempfile.TemporaryDirectory() as tmp:
            config=Path(tmp)/'config.json'; config.write_text('{}'); calls=[]
            def run(cmd,**kwargs):
                calls.append(True)
                if len(calls)==1:
                    event={'type':'message_end','message':{'role':'assistant','stopReason':'error','errorMessage':'HTTP 503 Service Unavailable'}}
                    return SimpleNamespace(stdout=json.dumps(event))
                return SimpleNamespace(stdout=json.dumps({'title':'需求','body':'正文'}))
            with patch('pipeline.read_retry.time.sleep'):
                result=summarize({'config':str(config)},{'request_text':'需求'},[],[],run=run)
            self.assertEqual(result['title'],'需求'); self.assertEqual(len(calls),2)
    def test_summary_receives_repository_attachment_and_issue_context(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo=Path(tmp)/'repo'; repo.mkdir(); attachment=Path(tmp)/'screen.png'; attachment.write_bytes(b'image')
            config=Path(tmp)/'config.json'; config.write_text(json.dumps({'repos':{'a/r':{'main_repo_path':str(repo)}}}))
            calls=[]
            def run(cmd,**kwargs):
                calls.append((cmd,kwargs)); return SimpleNamespace(stdout=json.dumps({'title':'主题','body':'已知要求'}))
            with patch('pipeline.intake_summary.fresh_checkout',return_value=nullcontext(str(repo))):
                summarize({'config':str(config)}, {'request_text':'界面问题','repository':'a/r'}, [],
                          [{'name':'screen.png','path':str(attachment)}], run=run, existing_issues=[{'number':22,'title':'主题'}])
            prompt=calls[0][0][-1]
            self.assertIn(str(attachment),prompt); self.assertIn('主题',prompt)
            self.assertIn('read,grep,find,ls',calls[0][0]); self.assertEqual(calls[0][1]['cwd'],str(repo))
    def test_summary_has_discussion_and_assistant_questions(self):
        with tempfile.TemporaryDirectory() as tmp:
            config=Path(tmp)/'config.json'; config.write_text('{}')
            seen=[]
            def run(cmd,**kwargs):
                seen.append(cmd[-1]); return SimpleNamespace(stdout=json.dumps({'title':'主题切换','body':'使用图标'}))
            result=summarize({'config':str(config)}, {'request_text':'不对','initial_reply':'哪里不对？'},
                [{'sender':'u','text':'切换方式','assistant_reply':'希望怎么切换？'},{'sender':'u','text':'用图标'}],[],run=run)
            self.assertEqual(result['title'],'主题切换')
            self.assertIn('希望怎么切换',seen[0]); self.assertIn('用图标',seen[0])

    def test_invalid_model_output_is_not_a_summary(self):
        with tempfile.TemporaryDirectory() as tmp:
            config=Path(tmp)/'config.json'; config.write_text('{}')
            with self.assertRaises(SummaryError) as caught:
                summarize({'config':str(config)},{'request_text':'需求'},[],[],run=lambda *a,**k:SimpleNamespace(stdout='invalid'))
            self.assertIn('模型',str(caught.exception))
