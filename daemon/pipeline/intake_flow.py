"""Collect user input before allowing issue creation or development."""
from pipeline.intake import INTAKE_COMPLETE_REPLY
from pipeline.references import BARE_ISSUE
from pipeline.intake_summary import SummaryError,SummaryQuestion


class IntakeFlow:
    def __init__(self,store,channel,classify,promote,save_resource=None,resolve_repository=None,check_manual=None):
        self.store,self.channel,self.classify,self.promote=store,channel,classify,promote
        self.save_resource=save_resource
        self.resolve_repository=resolve_repository
        self.check_manual=check_manual

    def _interpret(self,intake,text,history):
        result=self.classify(intake,text,history)
        if isinstance(result,dict): return result.get('intent','unclear'),result.get('reply','')
        return result,''

    def begin(self,request):
        intake,_=self.store.begin(request)
        if not intake['thread']:
            if not self.store.claim_binding(intake['id']):
                raise RuntimeError('intake thread binding requires reconciliation')
            text=('已收到 Issue。直接按现有内容处理，还是还有文字、截图或文件需要补充？' if intake['issue']
                  else '收到需求。可以在话题里继续补充文字、截图或文件，补充完告诉我。')
            root,thread=self.channel.create_thread(intake['bot'],intake['tenant'],intake['request_message'],text,
                                                   f"intake:{intake['id']}")
            self.store.bind(intake['id'],root,thread,initial_reply=text,initial_pending=not intake['issue'])
            intake=self.store.get(intake['id'])
        if not intake['initial_pending']:
            return intake
        try:
            intent,reply=self._interpret(intake,intake['request_text'],[])
        except Exception:
            self.store.finish_initial_reply(intake['id'],'',complete=False)
            raise
        complete=intent=='complete' and not BARE_ISSUE.search(intake['request_text'])
        self.store.finish_initial_reply(intake['id'],reply,complete)
        return self.store.get(intake['id'])

    def receive(self,intake,message):
        history=self.store.messages(intake['id'])
        context=[]
        if intake.get('initial_reply'):
            context.append({'sender':'assistant','text':intake['initial_reply']})
        for entry in history:
            context.append(entry)
            if entry.get('assistant_reply'):
                context.append({'sender':'assistant','text':entry['assistant_reply']})
        if not history and intake['issue']:
            context.append({'sender':'assistant','text':'直接按现有 Issue 处理，还是还有信息需要补充？'})
        elif history and history[-1]['intent']=='complete' and history[-1]['sender']!=intake['requester']:
            context.append({'sender':'assistant','text':'请需求提出人确认是否已经说完；有补充可以继续发送。'})
        elif history and history[-1]['intent']=='unclear' and not history[-1].get('assistant_reply'):
            context.append({'sender':'assistant','text':'还有内容要补充吗？如果已经说完，请告诉我。'})
        elif intake['reminded'] and intake['state']=='collecting':
            context.append({'sender':'assistant','text':'还有内容要补充吗？如果已经说完，请告诉我。'})
        attachment=message.get('attachment')
        reply=''
        if attachment:
            if not self.save_resource: raise RuntimeError('attachment storage is not configured')
            path=self.save_resource(intake,message)
            name=attachment.get('name') or path.name
            self.store.save_attachment(intake['id'],message['message_id'],message['sender'],name,path)
            if intake['state']=='manual_upload': self.store.require_manual_upload(intake['id'],message['message_id'])
            text=f'附件：{name}'; intent='supplement'
            _,reply=self._interpret(intake,text,context)
        else:
            text=message['text']
            if intake['state'] in ('select_repository','promotion_unknown','manual_upload'): intent='supplement'
            else: intent,reply=self._interpret(intake,text,context)
        result=self.store.record(intake['id'],message['message_id'],message['sender'],text,intent)
        key=f"intake:{intake['id']}:{message['message_id']}"
        if result=='ask_requester':
            self.channel.reply(intake,'请需求提出人确认是否已经说完；有补充也可以继续发送。',key)
        elif result in ('collecting','ready') and intent in ('supplement','hold'):
            if attachment and not reply:
                reply='截图收到了，我已经保存，你可以继续补充。' if attachment['type']=='image' else f'文件「{name}」收到了，我已经保存，你可以继续补充。'
            self.channel.reply({**intake,'requester':None},reply or '收到，我记下了，你可以继续补充。',key)
            self.store.save_reply(intake['id'],message['message_id'],reply or '收到，我记下了，你可以继续补充。')
        elif result=='collecting' and intent=='unclear':
            response=reply or '还有内容要补充吗？如果已经说完，请告诉我。'
            self.channel.reply(intake,response,key)
            self.store.save_reply(intake['id'],message['message_id'],response)
        elif result=='cancelled':
            self.channel.reply(intake,'已取消本次需求收集，不会创建 Issue。',key)
        elif result=='ready':
            if intent=='complete': self.channel.reply(intake,INTAKE_COMPLETE_REPLY,key)
        elif result=='select_repository':
            selected=self.resolve_repository(self.store.get(intake['id']),self.store.messages(intake['id']))
            if selected: self.store.select_repository(intake['id'],selected)
            elif not selected: self.channel.reply(intake,'还不能确定目标仓库，请说明仓库名称。',key)
        elif result=='promotion_unknown':
            self.channel.reply(intake,'已记录补充；此前 Issue 或附件操作的结果需要先核对，暂不重复执行。',key)
        elif result=='manual_upload':
            if not self.check_manual: raise RuntimeError('manual attachment verification is not configured')
            if not self.check_manual(self.store.get(intake['id'])):
                self.channel.reply(intake,'尚未核对到全部附件原文件，请上传到 Issue 后告诉我。',key)
        return result

    def promote_ready(self,intake):
        key=f"intake-ready:{intake['id']}"
        if not self.store.claim_promotion(intake['id']): return
        current=self.store.get(intake['id'])
        try:
            if not current['issue'] and not current['repository'] and self.resolve_repository:
                selected=self.resolve_repository(current,self.store.messages(current['id']))
                if not selected:
                    self.store.await_repository(current['id'])
                    self.channel.reply(current,'请说明这个需求属于哪个仓库，我会在确认后继续。',key+':repository')
                    return
                self.store.set_promoting_repository(current['id'],selected)
            self.promote(self.store.get(intake['id']),self.store.messages(intake['id']))
        except SummaryQuestion as exc:
            self.store.resume_collection(intake['id'])
            records=self.store.messages(intake['id'])
            if records:
                self.store.save_reply(intake['id'],records[-1]['message_id'],str(exc))
            self.channel.reply(current,str(exc),key+':summary-question:'+str(exc))
        except SummaryError as exc:
            import logging
            logging.warning('需求整理失败 intake=%s reason=%s',intake['id'],str(exc))
            self.store.resume_collection(intake['id'])
            records=self.store.messages(intake['id'])
            attempt=records[-1]['message_id'] if records else 'initial'
            self.channel.reply(current,f'需求整理暂时失败：{exc}。原始材料已保留，尚未创建 Issue。请稍后重新说“已说完”或继续补充。',key+':summary-failed:'+attempt)
        except Exception:
            self.store.promotion_unknown(intake['id'])
            self.channel.reply(current,'Issue 创建或附件上传结果需要核对，材料已保留；暂不重复操作，也不会开始开发。',key+':reconcile')
            raise
