import tempfile
import unittest
from pathlib import Path
from pipeline.delivery import deliver_one
from pipeline.dispatch import Dispatcher
from pipeline.event_worker import process_one
from pipeline.intake import IntakeStore
from pipeline.intake_flow import IntakeFlow
from pipeline.channels.feishu.channel import FeishuChannel
from pipeline.store import Store as EventStore


class Channel:
    def __init__(self): self.sent=[]
    def create_thread(self,bot,tenant,message,text,request):
        self.sent.append(text); return message,'thread'
    def reply(self,binding,text,key): self.sent.append(text)


class IntakeFlowTest(unittest.TestCase):
    def intake_store(self,tmp):
        path=Path(tmp)/'db'
        EventStore(path)
        return IntakeStore(path)

    def test_initial_message_can_start_with_clarification(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; events=EventStore(path); store=IntakeStore(path); contexts=[]; sent=[]
            class Client:
                def reply(self,root,text,key,mention=None,markdown=False):
                    sent.append(text)
                    return {'message_id':str(len(sent)),'root_id':root,'thread_id':'thread'}
            channel=FeishuChannel({('b','t'):Client()},events)
            def interpret(intake,text,history):
                contexts.append(history)
                if text=='主题切换不对':
                    self.assertIn('收到',sent[0])
                    self.assertEqual(store.get(intake['id'])['thread'],'thread')
                return {'intent':'supplement','reply':'你说的切换方式，具体哪里不合适？'}
            flow=IntakeFlow(store,channel,interpret,lambda *args:None)
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                     'project':'p','text':'主题切换不对','issue':None}
            item=flow.begin(request)
            flow.begin(request)
            self.assertEqual(len(contexts),1)
            self.assertEqual(deliver_one(events,'out',channel.send),'sent')
            self.assertEqual(len(sent),2)
            self.assertIn('具体哪里',sent[1])
            flow.receive(item,{'message_id':'a','sender':'owner','text':'入口'})
            self.assertTrue(any('具体哪里' in x.get('text','') for x in contexts[-1]))

    def test_interrupted_initial_interpretation_resumes_without_rebinding(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; events=EventStore(path); store=IntakeStore(path); channel=Channel()
            calls=[]
            def interpret(intake,text,history):
                calls.append(text)
                if len(calls)==1: raise KeyboardInterrupt()
                return {'intent':'supplement','reply':'请确认适用范围。'}
            flow=IntakeFlow(store,channel,interpret,lambda *args:None)
            config={'bots':{'b':{'tenant':'t','groups':{'c':'p'}}},'projects':{'p':{'repositories':['a/r']}}}
            dispatcher=Dispatcher(config,None,channel,intake=flow)
            events.receive_event('b','t','initial',{'tenant':'t','chat':'c','message_id':'m','sender':'owner',
                                                   'text':'需求','mentioned':True})
            with self.assertRaises(KeyboardInterrupt):
                process_one(events,'events',dispatcher.receive,clock=lambda:1)
            item=store.by_thread('feishu','b','t','c','thread')
            self.assertEqual(item['initial_pending'],1)
            events.receive_event('b','t','follow-up',{'tenant':'t','chat':'c','thread':'thread',
                                                      'message_id':'reply','sender':'owner','text':'补充需求'})
            self.assertEqual(process_one(events,'events',dispatcher.receive,clock=lambda:1),'retry')
            events.recover_event_claims(set(),retry_safe=True)
            self.assertEqual(process_one(events,'events',dispatcher.receive,clock=lambda:1),'done')
            item=store.get(item['id'])
            self.assertEqual(item['initial_pending'],0)
            self.assertEqual(item['initial_reply'],'请确认适用范围。')
            self.assertEqual(len(channel.sent),1)
            self.assertIn('收到需求',channel.sent[0])
            self.assertEqual(process_one(events,'events',dispatcher.receive,clock=lambda:2),'done')
            self.assertEqual(calls,['需求','需求','补充需求'])

    def test_clarification_is_available_to_interpret_the_next_reply(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=self.intake_store(tmp); channel=Channel(); contexts=[]
            def interpret(intake,text,history):
                contexts.append(history)
                return {'intent':'supplement','reply':'是入口还是颜色？' if text=='不对' else '明白'}
            flow=IntakeFlow(store,channel,interpret,lambda *args:None)
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                     'project':'p','text':'主题','issue':None}
            item=flow.begin(request)
            flow.receive(item,{'message_id':'a','sender':'owner','text':'不对'})
            flow.receive(store.get(item['id']),{'message_id':'b','sender':'owner','text':'入口'})
            self.assertTrue(any(x.get('sender')=='assistant' and x.get('text')=='是入口还是颜色？' for x in contexts[-1]))
            self.assertEqual(store.get(item['id'])['state'],'collecting')

    def test_summary_failure_returns_to_collection_without_claiming_issue_created(self):
        from pipeline.intake_summary import SummaryError
        with tempfile.TemporaryDirectory() as tmp:
            store=self.intake_store(tmp); channel=Channel()
            def fail(*args): raise SummaryError('offline')
            flow=IntakeFlow(store,channel,lambda *args:'complete',fail)
            item=flow.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                             'project':'p','text':'需求','issue':None})
            if store.get(item['id'])['state'] != 'ready':
                flow.receive(item,{'message_id':'done','sender':'owner','text':'说完了'})
            flow.promote_ready(store.get(item['id']))
            self.assertEqual(store.get(item['id'])['state'],'collecting')
            self.assertIn('尚未创建 Issue',channel.sent[-1])

    def test_repeated_summary_failures_report_each_attempt_and_reason(self):
        from pipeline.intake_summary import SummaryError
        with tempfile.TemporaryDirectory() as tmp:
            store=self.intake_store(tmp); channel=Channel(); keys=[]
            original=channel.reply
            def reply(binding,text,key): keys.append(key); original(binding,text,key)
            channel.reply=reply
            def fail(*args): raise SummaryError('查询 GitHub Issue 失败：网络连接超时（尝试 3 次）')
            flow=IntakeFlow(store,channel,lambda *args:'complete',fail)
            item=flow.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                             'project':'p','text':'需求','issue':None})
            flow.promote_ready(store.get(item['id']))
            self.assertIn('网络连接超时',channel.sent[-1]); first=keys[-1]
            flow.receive(store.get(item['id']),{'message_id':'retry','sender':'owner','text':'已说完'})
            flow.promote_ready(store.get(item['id']))
            self.assertNotEqual(first,keys[-1]); self.assertIn('网络连接超时',channel.sent[-1])

    def test_discussion_read_failure_reports_reason_and_keeps_context(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=self.intake_store(tmp); channel=Channel(); contexts=[]
            def interpret(intake,text,history):
                contexts.append(history)
                if text=='网络故障': return {'intent':'unclear','reply':'检出最新代码失败：网络连接超时（尝试 3 次）'}
                return {'intent':'supplement','reply':'收到'}
            flow=IntakeFlow(store,channel,interpret,lambda *args:None)
            item=flow.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                             'project':'p','text':'需求','issue':None})
            flow.receive(item,{'message_id':'a','sender':'owner','text':'网络故障'})
            self.assertIn('网络连接超时',channel.sent[-1]); self.assertEqual(store.get(item['id'])['state'],'collecting')
            flow.receive(store.get(item['id']),{'message_id':'b','sender':'owner','text':'继续'})
            self.assertTrue(any('网络连接超时' in m.get('text','') for m in contexts[-1]))

    def test_duplicate_question_returns_to_conversation_and_is_remembered(self):
        from pipeline.intake_summary import SummaryQuestion
        with tempfile.TemporaryDirectory() as tmp:
            store=IntakeStore(Path(tmp)/'db'); channel=Channel(); contexts=[]
            def interpret(intake,text,history):
                contexts.append(history)
                return 'complete' if text=='说完了' else 'supplement'
            def ask(*args): raise SummaryQuestion('已有 #22，需要另建吗？')
            flow=IntakeFlow(store,channel,interpret,ask)
            item=flow.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                             'project':'p','text':'主题问题','issue':None})
            flow.receive(item,{'message_id':'done','sender':'owner','text':'说完了'})
            flow.promote_ready(store.get(item['id']))
            self.assertEqual(store.get(item['id'])['state'],'collecting')
            self.assertIn('#22',channel.sent[-1])
            flow.receive(store.get(item['id']),{'message_id':'answer','sender':'owner','text':'继续新建'})
            self.assertTrue(any('#22' in x.get('text','') for x in contexts[-1]))
    def test_supplement_gets_conversational_ack_without_finishing_intake(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=self.intake_store(tmp); channel=Channel()
            def interpret(intake,text,history):
                return {'intent':'supplement','reply':'收到，调用记录里要展示输入和输出 tokens。'}
            flow=IntakeFlow(store,channel,interpret,lambda *args:None)
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                     'project':'p','text':'新需求','issue':None}
            item=flow.begin(request)
            flow.receive(item,{'message_id':'detail','sender':'owner','text':'调用记录增加输入和输出 tokens'})
            self.assertEqual(channel.sent[-1],'收到，调用记录里要展示输入和输出 tokens。')
            self.assertEqual(store.get(item['id'])['state'],'collecting')
            flow.receive(item,{'message_id':'detail','sender':'owner','text':'调用记录增加输入和输出 tokens'})
            self.assertEqual(len(channel.sent),2)

    def test_attachment_ack_does_not_claim_image_was_understood(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=IntakeStore(Path(tmp)/'db'); channel=Channel(); image=Path(tmp)/'image.png'; image.write_bytes(b'data')
            flow=IntakeFlow(store,channel,lambda *args:'supplement',lambda *args:None,save_resource=lambda *args:image)
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                     'project':'p','text':'新需求','issue':None}
            item=flow.begin(request)
            flow.receive(item,{'message_id':'img','sender':'owner','text':'','attachment':{'type':'image','key':'k'}})
            self.assertIn('截图',channel.sent[-1])
            self.assertEqual(store.get(item['id'])['state'],'collecting')
    def test_explicit_completion_in_initial_new_request_is_honoured(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=self.intake_store(tmp); channel=Channel(); promoted=[]
            flow=IntakeFlow(store,channel,lambda intake,text,history:'complete' if '说完' in text else 'supplement',
                            lambda i,items:promoted.append(i))
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                     'project':'p','text':'需要导出。说完了，可以开始。','issue':None}
            item=flow.begin(request); flow.promote_ready(item)
            self.assertEqual(len(promoted),1)
    def test_new_issue_waits_for_requester_and_collects_all_messages(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=IntakeStore(Path(tmp)/'db'); channel=Channel(); promoted=[]
            flow=IntakeFlow(store,channel,lambda intake,text,history:'complete' if text=='说完了' else 'supplement',
                            lambda intake,items:promoted.append((intake,items)))
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                     'project':'p','text':'需要导出','issue':None}
            item=flow.begin(request)
            flow.receive(item,{'message_id':'a','sender':'helper','text':'还需要日志'})
            flow.receive(item,{'message_id':'b','sender':'helper','text':'说完了'})
            self.assertEqual(promoted,[])
            flow.receive(item,{'message_id':'c','sender':'owner','text':'说完了'})
            flow.promote_ready(store.get(item['id']))
            self.assertEqual(len(promoted),1)
            self.assertEqual([r['sender'] for r in promoted[0][1]],['helper','helper','owner'])

    def test_file_is_saved_before_it_is_acknowledged(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=IntakeStore(Path(tmp)/'db'); channel=Channel()
            saved=Path(tmp)/'artifact'; saved.write_bytes(b'log')
            flow=IntakeFlow(store,channel,lambda *args:'supplement',lambda *args:None,
                            save_resource=lambda intake,message:saved)
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                     'project':'p','text':'修复错误','issue':None}
            item=flow.begin(request)
            flow.receive(item,{'message_id':'f','sender':'owner','text':'',
                               'attachment':{'name':'server.log','type':'file','key':'key'}})
            self.assertEqual(store.attachments(item['id'])[0]['path'],str(saved))

    def test_unclear_finish_is_not_promoted(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=IntakeStore(Path(tmp)/'db'); channel=Channel(); promoted=[]
            flow=IntakeFlow(store,channel,lambda *args:'unclear',lambda *args:promoted.append(True))
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                     'project':'p','text':'修复错误','issue':None}
            item=flow.begin(request)
            flow.receive(item,{'message_id':'next','sender':'owner','text':'先这样吧'})
            self.assertEqual(promoted,[])
            self.assertEqual(len(channel.sent),2)
            self.assertIn('说完',channel.sent[-1])

    def test_owner_answer_sees_the_assistant_confirmation_question(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=IntakeStore(Path(tmp)/'db'); channel=Channel(); contexts=[]
            def classify(intake,text,history):
                contexts.append(history)
                return 'complete' if text in ('都说完了','可以') else 'supplement'
            flow=IntakeFlow(store,channel,classify,lambda *args:None)
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                     'project':'p','text':'修复错误','issue':None}
            item=flow.begin(request)
            flow.receive(item,{'message_id':'helper','sender':'helper','text':'都说完了'})
            flow.receive(item,{'message_id':'owner','sender':'owner','text':'可以'})
            self.assertEqual(contexts[-1][-1]['sender'],'assistant')
            self.assertIn('说完',contexts[-1][-1]['text'])

    def test_uncertain_promotion_is_not_started_twice(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=IntakeStore(Path(tmp)/'db'); channel=Channel(); calls=[]
            def fail(*args): calls.append(True); raise TimeoutError()
            flow=IntakeFlow(store,channel,lambda intake,text,history:'complete' if '说完' in text else 'supplement',fail)
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                     'project':'p','text':'修复','issue':None}
            item=flow.begin(request); msg={'message_id':'done','sender':'owner','text':'已说完'}
            flow.receive(item,msg)
            with self.assertRaises(TimeoutError): flow.promote_ready(store.get(item['id']))
            self.assertEqual(store.get(item['id'])['state'],'promotion_unknown')
            self.assertIn('核对',channel.sent[-1])
            flow.receive(item,msg)
            self.assertEqual(len(calls),1)
            latest=store.get(item['id'])
            flow.receive(latest,{'message_id':'later','sender':'owner','text':'还要保留历史'})
            self.assertEqual(store.get(item['id'])['state'],'promotion_unknown')
            self.assertEqual(store.messages(item['id'])[-1]['text'],'还要保留历史')

    def test_ambiguous_repository_is_asked_before_issue_creation(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=IntakeStore(Path(tmp)/'db'); channel=Channel(); promoted=[]
            def resolve(item,history):
                return 'a/second' if any('second' in m['text'] for m in history) else None
            flow=IntakeFlow(store,channel,lambda intake,text,history:'complete' if '说完' in text else 'supplement',lambda i,items:promoted.append(i),resolve_repository=resolve)
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'owner',
                     'project':'p','text':'修复','issue':None}
            item=flow.begin(request)
            flow.receive(item,{'message_id':'done','sender':'owner','text':'我说完了'})
            flow.promote_ready(store.get(item['id']))
            self.assertEqual(store.get(item['id'])['state'],'select_repository')
            self.assertEqual(promoted,[])
            item=store.get(item['id'])
            flow.receive(item,{'message_id':'repo','sender':'helper','text':'a/second'})
            flow.promote_ready(store.get(item['id']))
            self.assertEqual(promoted[0]['repository'],'a/second')
