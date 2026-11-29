"""Connect a normalized channel message to a project and issue workflow."""
from pipeline.references import issue_reference
from pipeline.process_identity import is_alive as process_is_alive
from pipeline.core import DeliveryStarted


class BindingInProgress(Exception): pass

RECOVERY_PROMPT='任务已中断或阻塞。如需继续，请回复“恢复”或“继续”。'


class Dispatcher:
    def __init__(self, config, pipeline, channel, channel_name='feishu', select_repository=None, resume_intent=None, is_alive=process_is_alive, intake=None, attachment_followup=None, acknowledge_reply=None, resume_merged=None, allow_new_intake=True):
        self.config, self.pipeline, self.channel, self.channel_name = config,pipeline,channel,channel_name
        self.select_repository=select_repository
        self.resume_intent,self.is_alive=resume_intent,is_alive
        self.intake=intake
        self.attachment_followup=attachment_followup
        self.acknowledge_reply=acknowledge_reply
        self.resume_merged=resume_merged
        self.allow_new_intake=allow_new_intake

    def receive(self, bot, message):
        try:
            return self._receive(bot,message)
        except DeliveryStarted:
            task=self.pipeline.store.task_by_thread(self.channel_name,bot,message['tenant'],message['chat'],message.get('thread'))
            if task: return self._delivery_started_reply(task,message)
            raise

    def _delivery_started_reply(self,task,message):
        text='已进入开发与审查流程，新需求请在后续另行提出。'
        if task['state'] in ('unknown','blocked'):
            text=RECOVERY_PROMPT
        self.channel.reply({**task,'requester':None},text,
                           f"delivery-started:{task['id']}:{message['message_id']}")
        return task

    def _receive(self, bot, message):
        app = self.config['bots'].get(bot)
        if not app or app.get('tenant') != message['tenant']:
            raise ValueError('unknown application or tenant')
        project = app.get('groups',{}).get(message['chat'])
        if not project or project not in self.config['projects']:
            raise ValueError('unconfigured project group')
        thread = message.get('thread')
        if thread and self.intake:
            pending=self.intake.store.by_thread(self.channel_name,bot,message['tenant'],message['chat'],thread)
            if pending and pending['state']=='promoted' and self.intake.store.seen_message(pending['id'],message['message_id']):
                return None
            if pending and pending['state']=='promoting':
                raise BindingInProgress('intake promotion in progress')
            if pending and pending['state'] in ('collecting','ready','select_repository','promotion_unknown','manual_upload'):
                if pending['initial_pending']: raise BindingInProgress('initial intake interpretation in progress')
                if pending['history_recovery']: raise BindingInProgress('intake history recovery in progress')
                return self.intake.receive(pending,message)
        if thread:
            task = self.pipeline.store.task_by_thread(self.channel_name,bot,message['tenant'],message['chat'],thread)
            if task:
                if self.pipeline.store.history_pending(task['id']):
                    raise BindingInProgress('task history recovery in progress')
                if self.pipeline.store.delivery_started(task['id']):
                    if (self.pipeline.store.seen_task_message(task['id'],message['message_id']) or
                            self.pipeline.store.resumed_message(task['id'],message['message_id'])):
                        return task
                    if self.pipeline.store.delivery_reply_exists(task,message['message_id']):
                        return task
                    if (not message.get('attachment') and task['state'] in ('unknown','blocked') and self.resume_intent and
                            self.resume_intent(self.config['projects'][task['project']],message['text'])):
                        if task['state']=='unknown':
                            result=self.pipeline.store.resume_spec_message(task['id'],message['message_id'],message['sender'],self.is_alive)
                        else:
                            result=self.pipeline.store.resume_blocked_message(task['id'],message['message_id'],message['sender'])
                        text={'resumed':'已恢复原任务，将重新分析现有 Issue；新需求请后续另行提出。',
                              'running':'原进程仍在运行，暂不重复启动。',
                              'unknown':'中断位置或远端操作结果尚不明确，需要先核对执行记录和 GitHub 状态。'}[result]
                        self.channel.reply({**task,'requester':None},text,f"resume-{task['id']}-{message['message_id']}")
                        return self.pipeline.store.task(task['id'])
                    return self._delivery_started_reply(task,message)
                if task['state'] in ('unknown','blocked'):
                    is_command=(not message.get('attachment') and self.resume_intent and
                                self.resume_intent(self.config['projects'][task['project']],message['text']))
                    if not is_command:
                        self.channel.reply({**task,'requester':None},RECOVERY_PROMPT,
                                           f"recovery-prompt:{task['id']}:{message['message_id']}")
                        return task
                    if task['state']=='blocked':
                        result=self.pipeline.store.resume_blocked_message(task['id'],message['message_id'],message['sender'])
                        text={'resumed':'已恢复处理，将重新分析现有 Issue。',
                              'unknown':'中断位置或远端操作结果尚不明确，需要先核对执行记录和 GitHub 状态。'}[result]
                        self.channel.reply(task,text,f"resume-{task['id']}-{message['message_id']}")
                        return self.pipeline.store.task(task['id'])
                if task['state']=='merged' and (self.pipeline.store.seen_task_message(task['id'],message['message_id']) or
                                               self.pipeline.store.resumed_message(task['id'],message['message_id'])):
                    return None
                after_merge=task['state']=='merged' and self.pipeline.store.mark_postmerge_followup(task['id'])
                if after_merge: task=self.pipeline.store.task(task['id'])
                if message.get('attachment') and self.attachment_followup:
                    source=self.intake.store.by_thread(self.channel_name,bot,message['tenant'],message['chat'],thread)
                    if not source: source=self.intake.store.adopt_task(task)
                    result=self.attachment_followup.receive(source,task,message)
                    if result=='published':
                        kind='截图' if message['attachment']['type']=='image' else '文件'
                        if after_merge: self._resume_after_merge_supplement(task,message)
                        else:
                            self.channel.reply({**task,'requester':None},f'{kind}收到了，已保存并关联到 Issue。',
                                               f"attachment-ack:{task['id']}:{message['message_id']}")
                    return result
                key=f"resume-{task['id']}-{message['message_id']}"
                if after_merge:
                    self.pipeline.reply(task['id'],message['message_id'],message['sender'],message['text'],preserve_unknown=True)
                    self._resume_after_merge_supplement(task,message)
                    return self.pipeline.store.task(task['id'])
                if self.pipeline.store.resumed_message(task['id'],message['message_id']):
                    self.channel.reply(task,'已恢复处理，将重新分析现有 Issue。',key)
                    return self.pipeline.store.task(task['id'])
                if task['state']=='unknown':
                    cfg=self.config['projects'][task['project']]
                    if self.resume_intent and self.resume_intent(cfg,message['text']):
                        merged_result=self.resume_merged(task,message) if self.resume_merged else None
                        if merged_result is not None:
                            text={'resumed':'已确认原 PR 合并，将在独立工作区重新进行需求分析。',
                                  'closed':'原 Issue 已关闭，请先重新打开，再在这里说继续。',
                                  'unverified':'尚不能确认原 PR 已合并，请先核对 GitHub 状态。',
                                  'running':'原执行仍在运行或待核对，请先核实。',
                                  'history':'话题历史尚未恢复，恢复后再继续。',
                                  'changed':'任务状态刚刚发生变化，请稍后重试。'}[merged_result]
                            self.channel.reply(task,text,key)
                            return self.pipeline.store.task(task['id'])
                        result=self.pipeline.store.resume_spec_message(task['id'],message['message_id'],message['sender'],self.is_alive)
                        text={'resumed':'已恢复处理，将重新分析现有 Issue。',
                              'running':'原进程仍在运行，暂不重复启动。',
                              'unknown':'中断位置或远端操作结果尚不明确，需要先核对执行记录和 GitHub 状态。'}[result]
                        self.channel.reply(task,text,key)
                        return self.pipeline.store.task(task['id'])
                if task['state']=='select_repository':
                    return self._select(task,message)
                recorded=self.pipeline.reply(task['id'],message['message_id'],message['sender'],message['text'])
                if recorded:
                    text=self.acknowledge_reply(task['project'],message['text']) if self.acknowledge_reply else ''
                    self.channel.reply({**task,'requester':None},text or '收到，这条补充已记录，会纳入后续处理。',
                                       f"reply-ack:{task['id']}:{message['message_id']}")
                return self.pipeline.store.task(task['id'])
        if not message.get('mentioned'):
            return None
        cfg = self.config['projects'][project]
        request = {'channel':self.channel_name,'bot':bot,'tenant':message['tenant'],'chat':message['chat'],
                   'message':message['message_id'],'sender':message['sender'],'project':project,'text':message['text']}
        repos=cfg.get('repositories') or ([cfg['repo']] if cfg.get('repo') else [])
        mentioned=[repo for repo in repos if repo.casefold() in message['text'].casefold()]
        default=cfg.get('default_repository') or cfg.get('repo') or (repos[0] if len(repos)==1 else None)
        if len(mentioned)==1:
            default=mentioned[0]
        if self.intake and self.allow_new_intake:
            try:
                ref=issue_reference({**cfg,'default_repository':default},message['text'])
            except ValueError as exc:
                if str(exc)!='issue repository requires clarification': raise
                ref=None  # Resolve the repository before creating an issue.
            if ref:
                request['issue']=f'{ref[0]}#{ref[1]}'
                existing=self.pipeline.store.task_by_issue(self.channel_name,bot,message['tenant'],request['issue'])
                if existing and existing['thread']:
                    self.channel.reply({'bot':bot,'tenant':message['tenant'],'root':message['message_id']},
                        f"{request['issue']} 已有处理话题，请在原话题中继续补充或发起处理。",
                        f"existing-issue:{message['message_id']}")
                    return existing
            elif default: request['repository']=default
            return self.intake.begin(request)
        if len(mentioned)>1 or (not default and len(repos)>1):
            request['await_repository']=True
            task,_=self.pipeline.store.begin(request)
            return self._bind(task,message,'这项需求属于哪个仓库？可用项目名称或仓库名称回复：'+ '、'.join(repos))
        ref = issue_reference({**cfg,'default_repository':default},message['text'])
        if ref:
            request['issue'] = f'{ref[0]}#{ref[1]}'
        else:
            if mentioned: request['repository']=mentioned[0]
        task = self.pipeline.start(request)
        return self._bind(task,message,f"已关联 Issue {task['issue']}")

    def _resume_after_merge_supplement(self,task,message):
        result=self.resume_merged(task,message) if self.resume_merged else None
        text={'resumed':'原 PR 已合并；已记录补充，将在独立工作区重新进行需求分析。',
              'closed':'原 PR 已合并，补充已记录；Issue 已关闭，请先重新打开并说继续。',
              'unverified':'补充已记录，但尚不能确认原 PR 的合并状态，请先核对。',
              'running':'补充已记录；原执行仍在运行或待核对，请先核实。',
              'history':'补充已记录；话题历史尚未恢复，恢复后再继续。',
              'changed':'补充已记录；任务状态刚刚变化，请稍后说继续。',
              None:'补充已记录；原 PR 已合并，需要核对后继续。'}[result]
        self.channel.reply({**task,'requester':None},text,f"post-merge-supplement:{task['id']}:{message['message_id']}")

    def _bind(self,task,message,text):
        if not task['thread']:
            if not self.pipeline.store.claim_binding(task['id']):
                current=self.pipeline.store.task(task['id'])
                if current['thread']: return current
                if current['binding_state']=='binding': raise BindingInProgress('thread binding in progress')
                raise RuntimeError('thread binding requires reconciliation')
            try:
                root, thread = self.channel.create_thread(task['bot'],message['tenant'],message['message_id'],
                                                          text,str(task['id']))
                self.pipeline.bind_thread(task['id'],root,thread)
            except Exception:
                self.pipeline.store.binding_unknown(task['id'])
                raise
        return self.pipeline.store.task(task['id'])

    def _select(self,task,message):
        cfg=self.config['projects'][task['project']]
        repos=cfg.get('repositories') or ([cfg['repo']] if cfg.get('repo') else [])
        selected=self.select_repository(cfg,task['request_text'],message['text']) if self.select_repository else None
        canonical=next((r for r in repos if selected and r.casefold()==selected.casefold()),None)
        if not canonical:
            self.channel.reply(task,'还不能确定目标仓库，请再说明一下：'+ '、'.join(repos),f"repo-question-{task['id']}-{message['message_id']}")
            return task
        ref=issue_reference({**cfg,'default_repository':canonical},task['request_text'])
        issue=f'{ref[0]}#{ref[1]}' if ref else None
        self.pipeline.store.select_repository(task['id'],canonical,issue)
        if not issue:
            import hashlib,json
            identity=json.dumps([task['channel'],task['bot'],task['tenant'],task['request_message']],ensure_ascii=False,separators=(',',':'))
            request_id=hashlib.sha256(identity.encode()).hexdigest()[:32]
            issue=self.pipeline.github.create_issue(task['project'],task['request_text'],task['requester'],request_id,repository=canonical)
            self.pipeline.store.attach_issue(task['id'],issue)
        self.pipeline.reply(task['id'],message['message_id'],message['sender'],message['text'])
        current=self.pipeline.store.task(task['id'])
        self.channel.reply(current,f'已关联 Issue {issue}，继续分析需求。',f"repo-selected-{task['id']}")
        return current
