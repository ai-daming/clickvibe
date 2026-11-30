"""Incorporate an attachment sent after an Issue has entered the pipeline."""
from pathlib import Path


class AttachmentFollowup:
    def __init__(self,intakes,pipeline,save_resource,publish):
        self.intakes,self.pipeline,self.save_resource,self.publish=intakes,pipeline,save_resource,publish

    def receive(self,intake,task,message):
        item=message['attachment']; name=item.get('name') or '截图'
        tasks=self.pipeline.store; ident=message['message_id']
        if not tasks.append_reply(task['id'],ident,message['sender'],f'附件：{name}',preserve_unknown=task['state']=='unknown'):
            return
        try:
            path=self.save_resource(intake,message)
            if not item.get('name'): name=path.name
            self.intakes.save_attachment(intake['id'],ident,message['sender'],name,path)
            attachments=[x for x in self.intakes.attachments(intake['id']) if x['message_id']==ident]
            publication=self.publish(intake,attachments)
            if publication['manual']:
                self.intakes.wait_for_manual_upload(intake['id'],task['id'],task['issue'],[name])
                tasks.note_state(task['id'],ident,'unknown')
                return 'manual'
            inline='!' if Path(name).suffix.lower() in ('.png','.jpg','.jpeg','.gif','.webp') else ''
            text=f"附件：{inline}[{name}]({publication['published'][0]['url']})"
            self.pipeline.github.append_note(task['issue'],text,message['sender'],task['project'])
            with tasks.connection() as db:
                db.execute("UPDATE messages SET text=?,state='sent' WHERE task_id=? AND message_id=?",(text,task['id'],ident))
            return 'published'
        except Exception:
            tasks.note_state(task['id'],ident,'unknown')
            raise
