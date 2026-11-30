"""Keep bot-owned message reactions aligned with durable workflow state."""
import sys
from pipeline.process_identity import is_alive



class ReactionManager:
    def __init__(self,tasks,messages,channel):
        self.tasks,self.messages,self.channel=tasks,messages,channel
        self.is_alive=is_alive
        # An interrupted request may already have taken effect remotely.
        with self.messages.connect() as db:
            db.execute("UPDATE reactions SET state='uncertain' WHERE state='sending'")

    @staticmethod
    def _set(db,app,tenant,message,role,desired):
        if not message: return
        db.execute('''INSERT INTO reactions(app,tenant,message_id,role,desired) VALUES(?,?,?,?,?)
            ON CONFLICT(app,tenant,message_id) DO UPDATE SET role=excluded.role,desired=excluded.desired''',
                   (app,tenant,message,role,desired))

    def sync(self):
        with self.tasks.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            for app,tenant in self.channel.clients:
                db.execute('UPDATE reactions SET desired=NULL WHERE app=? AND tenant=?',(app,tenant))
            has_intakes=db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='intakes'").fetchone()
            if has_intakes:
                for intake in db.execute("SELECT * FROM intakes WHERE state='promoting'").fetchall():
                    if intake['channel']=='feishu' and (intake['bot'],intake['tenant']) in self.channel.clients:
                        self._set(db,intake['bot'],intake['tenant'],intake['request_message'],'intake','StatusInFlight')
            for task in db.execute('SELECT * FROM tasks').fetchall():
                if task['channel']!='feishu' or (task['bot'],task['tenant']) not in self.channel.clients:
                    continue
                if has_intakes and db.execute("SELECT 1 FROM intakes WHERE channel=? AND bot=? AND tenant=? AND request_message=? AND state!='promoted'",
                    (task['channel'],task['bot'],task['tenant'],task['request_message'])).fetchone():
                    continue
                live_runs=[]
                for table in ('spec_claims','jobs'):
                    for run in db.execute(f"SELECT * FROM {table} WHERE task_id=? AND state='running'",(task['id'],)).fetchall():
                        if run['pid'] and run['process_marker'] and self.is_alive(run['pid'],run['process_marker']):
                            live_runs.append(run)
                root=task['root'] or task['request_message']
                if task['state']=='merged':
                    self._set(db,task['bot'],task['tenant'],root,'root','DONE')
                elif live_runs:
                    self._set(db,task['bot'],task['tenant'],root,'root','StatusInFlight')
                elif task['state'] in ('blocked','unknown'):
                    self._set(db,task['bot'],task['tenant'],root,'root','ERROR')
                elif task['state'] in ('spec','queued') and db.execute(
                        "SELECT 1 FROM reactions WHERE app=? AND tenant=? AND message_id=? AND applied='ERROR'",
                        (task['bot'],task['tenant'],root)).fetchone():
                    self._set(db,task['bot'],task['tenant'],root,'root','ERROR')
                if live_runs and db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='progress_runs'").fetchone():
                    for run in live_runs:
                        if not run['log_path']: continue
                        for item in db.execute("""SELECT o.remote_id FROM progress_runs p JOIN outbox o
                            ON o.id=p.id AND o.app=? AND o.tenant=? AND o.state='sent'
                            WHERE p.task_id=? AND p.run_path=? AND p.finished=0 AND o.remote_id IS NOT NULL""",
                            (task['bot'],task['tenant'],task['id'],run['log_path'])).fetchall():
                            self._set(db,task['bot'],task['tenant'],item['remote_id'],'progress','StatusInFlight')
            db.execute('COMMIT')

    def deliver_one(self):
        with self.messages.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            row=db.execute("SELECT * FROM reactions WHERE state='ready' AND desired IS NOT applied ORDER BY rowid LIMIT 1").fetchone()
            if row:
                db.execute("UPDATE reactions SET state='sending' WHERE app=? AND tenant=? AND message_id=?",(row['app'],row['tenant'],row['message_id']))
            db.execute('COMMIT')
        if not row: return None
        ident=(row['app'],row['tenant'],row['message_id'])
        try:
            if row['reaction_id']:
                self.channel.remove_reaction(*ident,row['reaction_id'])
                with self.messages.connect() as db:
                    db.execute("UPDATE reactions SET applied=NULL,reaction_id=NULL,state='ready' WHERE app=? AND tenant=? AND message_id=?",ident)
            elif row['desired']:
                reaction_id=self.channel.add_reaction(*ident,row['desired'])
                with self.messages.connect() as db:
                    db.execute("UPDATE reactions SET applied=?,reaction_id=?,state='ready' WHERE app=? AND tenant=? AND message_id=?",(row['desired'],reaction_id,*ident))
            else:
                with self.messages.connect() as db:
                    db.execute("UPDATE reactions SET state='ready' WHERE app=? AND tenant=? AND message_id=?",ident)
            return 'sent'
        except Exception as exc:
            with self.messages.connect() as db:
                db.execute("UPDATE reactions SET state='uncertain' WHERE app=? AND tenant=? AND message_id=?",ident)
            print(f'reaction delivery: {type(exc).__name__}: {exc}',file=sys.stderr,flush=True)
            return 'uncertain'
