import tempfile
import unittest
from pathlib import Path

from pipeline.core import Store, Pipeline
from pipeline.dispatch import Dispatcher


class GitHub:
    def __init__(self): self.created=[]; self.notes=[]
    def create_issue(self, project, text, author, request_id, repository=None):
        self.created.append((repository, author, text)); return f'{repository}#7'
    def append_note(self, *args): self.notes.append(args)


class Channel:
    def __init__(self): self.sent=[]
    def create_thread(self, bot, tenant, message, text, request_id):
        self.sent.append(text); return message, 'thread'
    def reply(self, task, text, key): self.sent.append(text)


class ClarificationTest(unittest.TestCase):
    def test_select_repository_before_creating_issue_and_keep_requester(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db'); gh=GitHub(); channel=Channel()
            config={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},
                    'projects':{'p':{'repositories':['org/api','org/web']}}}
            dispatch=Dispatcher(config,Pipeline(store,gh,channel),channel,
                                select_repository=lambda cfg, original, answer:'org/web')
            original={'tenant':'t','chat':'g','message_id':'m1','sender':'requester',
                      'text':'需要导出', 'thread':None,'mentioned':True}
            task=dispatch.receive('b',original)
            self.assertEqual(task['state'],'select_repository')
            self.assertEqual(gh.created,[])
            self.assertIn('仓库',channel.sent[0])
            task=dispatch.receive('b',{**original,'message_id':'m2','sender':'helper',
                                      'thread':'thread','text':'前端那个','mentioned':False})
            self.assertEqual(task['issue'],'org/web#7')
            self.assertEqual(gh.created,[('org/web','requester','需要导出')])
            self.assertEqual(gh.notes[0][2],'helper')

    def test_bare_issue_selection_reuses_existing_issue(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db'); gh=GitHub(); channel=Channel()
            config={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},
                    'projects':{'p':{'repositories':['org/api','org/web']}}}
            dispatch=Dispatcher(config,Pipeline(store,gh,channel),channel,
                                select_repository=lambda cfg, original, answer:'org/api')
            msg={'tenant':'t','chat':'g','message_id':'1','sender':'u','text':'处理 #17','thread':None,'mentioned':True}
            dispatch.receive('b',msg)
            task=dispatch.receive('b',{**msg,'message_id':'2','thread':'thread','text':'后端','mentioned':False})
            self.assertEqual(task['issue'],'org/api#17')
            self.assertEqual(task['requester'],'')
            self.assertEqual(gh.created,[])
