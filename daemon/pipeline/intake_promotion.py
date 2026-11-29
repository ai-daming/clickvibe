"""Move a completed intake to an Issue only after explicit confirmation."""
from pipeline.references import issue_reference
from pathlib import Path


def promote(intake,store,pipeline,publish_attachments,summarize=None):
    if intake['state']!='promoting': raise ValueError('intake promotion is not claimed')
    intake=dict(intake)
    if not intake['issue'] and intake['repository']:
        cfg={**pipeline.github.projects[intake['project']],'default_repository':intake['repository']}
        ref=issue_reference(cfg,intake['request_text'])
        if ref: intake['issue']=f'{ref[0]}#{ref[1]}'
    if intake['issue']:
        pipeline.github.verify_issue(intake['project'],intake['issue'])
        existing=pipeline.store.task_by_issue(intake['channel'],intake['bot'],intake['tenant'],intake['issue'])
        if existing and existing['thread'] and existing['thread']!=intake['thread']:
            raise ValueError('existing issue has another conversation')
    records=store.messages(intake['id'])
    summary=summarize(intake,records,store.attachments(intake['id'])) if not intake['issue'] and summarize else None
    if summary and summary.get('existing_issue'):
        cfg={**pipeline.github.projects[intake['project']],'default_repository':intake.get('repository')}
        selected=issue_reference(cfg,summary['existing_issue'])
        if not selected: raise ValueError('selected issue reference is invalid')
        intake['issue']=f'{selected[0]}#{selected[1]}'
        pipeline.github.verify_issue(intake['project'],intake['issue'])
        existing=pipeline.store.task_by_issue(intake['channel'],intake['bot'],intake['tenant'],intake['issue'])
        if existing and existing['thread'] and existing['thread']!=intake['thread']:
            raise ValueError('existing issue has another conversation')
        summary=None
    lines=[intake['request_text']]
    if summary and intake.get('initial_reply'):
        lines.append(f"机器人：{intake['initial_reply']}")
    for item in records:
        if item['message_id']==intake['request_message']: continue
        lines.append(f"补充人 {item['sender']}：{item['text']}")
        if summary and item.get('assistant_reply'):
            lines.append(f"机器人：{item['assistant_reply']}")
    publication=publish_attachments(intake,store.attachments(intake['id']))
    if store.yield_if_pending(intake['id']): return None
    for attachment in publication['published']:
        name=attachment['name'].replace('[','\\[').replace(']','\\]')
        inline='!' if Path(attachment['name']).suffix.lower() in ('.png','.jpg','.jpeg','.gif','.webp') else ''
        lines.append(f"附件（{attachment['sender']}）：{inline}[{name}]({attachment['url']})")
    for attachment in publication['manual']:
        lines.append(f"需求文件：{attachment['name']}（参见本 Issue 附件）")
    text='\n\n'.join(lines)
    if summary:
        text=summary['title']+'\n\n'+summary['body']+'\n\n## 原始需求与材料\n\n'+text
    request={'channel':intake['channel'],'bot':intake['bot'],'tenant':intake['tenant'],
             'chat':intake['chat'],'message':intake['request_message'],'sender':intake['requester'],
             'project':intake['project'],'text':text}
    if intake['repository']: request['repository']=intake['repository']
    if intake['issue']:
        request['issue']=intake['issue']
    task=pipeline.start(request)
    if task['thread'] and task['thread']!=intake['thread']:
        raise ValueError('existing issue has another conversation')
    if intake['issue'] and len(lines)>1:
        pipeline.github.append_note(task['issue'],text,intake['requester'],intake['project'])
    store.mark_initial_published(intake['id'])
    if publication['manual']:
        store.wait_for_manual_upload(intake['id'],task['id'],task['issue'],[item['name'] for item in publication['manual']])
        return task
    store.finish(intake['id'],task['id'],task['issue'])
    return pipeline.store.task(task['id'])
