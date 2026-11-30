"""Resume an already merged Issue after a manual attachment is verified."""
import time
from pipeline.post_merge import resume_merged


class ManualPostMergeResume:
    def __init__(self,tasks,intakes,github,projects,channel):
        self.tasks,self.intakes,self.github,self.projects,self.channel=tasks,intakes,github,projects,channel

    def run_one(self):
        with self.intakes.connect() as db:
            row=db.execute("""SELECT * FROM manual_postmerge_resumes WHERE state='pending' AND next_attempt<=?
                ORDER BY rowid LIMIT 1""",(time.time(),)).fetchone()
        if not row: return None
        key=f"manual-postmerge:{row['intake_id']}:{row['message_id']}"
        task=self.tasks.task(row['task_id'])
        try:
            result=resume_merged(self.tasks,self.github,self.projects,row['task_id'],key,row['sender'])
            if result in ('history','running','changed'):
                with self.intakes.connect() as db:
                    db.execute("UPDATE manual_postmerge_resumes SET next_attempt=?,error=? WHERE intake_id=? AND message_id=? AND state='pending'",
                               (time.time()+60,result,row['intake_id'],row['message_id']))
                return 'retry'
            text={'resumed':'原 PR 已合并；附件已核对，将在独立工作区重新进行需求分析。',
                  'closed':'附件已核对；原 Issue 已关闭，请先重新打开并在话题中说继续。',
                  'unverified':'附件已核对，但尚不能确认原 PR 的合并状态，请先核对。',
                  None:'附件已核对；原任务仍待核对，请核实后继续。'}[result]
            self.channel.reply({**task,'requester':None},text,key)
            with self.intakes.connect() as db:
                db.execute("UPDATE manual_postmerge_resumes SET state=?,error=NULL WHERE intake_id=? AND message_id=? AND state='pending'",
                           ('done' if result=='resumed' else 'waiting',row['intake_id'],row['message_id']))
            return result or 'waiting'
        except Exception as exc:
            with self.intakes.connect() as db:
                db.execute("UPDATE manual_postmerge_resumes SET next_attempt=?,error=? WHERE intake_id=? AND message_id=? AND state='pending'",
                           (time.time()+60,type(exc).__name__,row['intake_id'],row['message_id']))
            raise
