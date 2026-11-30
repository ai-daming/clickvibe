"""Durable discovery and admission of externally created GitHub issues."""
from datetime import datetime, timezone, timedelta
import json
import hashlib
import time
from pipeline.channels.feishu.client import DeliveryError
from pipeline.issue_dependencies import extract_marker, refresh_gate
from pipeline.sub_issues import marker_pending


def utc_now():
    return datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


def overlap(timestamp):
    return (datetime.strptime(timestamp, '%Y-%m-%dT%H:%M:%SZ').replace(tzinfo=timezone.utc)
            - timedelta(minutes=10)).strftime('%Y-%m-%dT%H:%M:%SZ')


def resolve_unknown(store, issue, root=None):
    """Resume only after an operator has checked the actual Feishu send outcome."""
    with store.connection() as db:
        db.execute('BEGIN IMMEDIATE')
        row=db.execute("SELECT * FROM discoveries WHERE issue=? AND state='unknown'",(issue,)).fetchone()
        if not row:
            db.execute('ROLLBACK'); raise ValueError('discovery is not awaiting reconciliation')
        task=db.execute('SELECT * FROM tasks WHERE id=?',(row['task_id'],)).fetchone()
        if not task or task['binding_state']!='unknown' or task['thread']:
            db.execute('ROLLBACK'); raise ValueError('task binding is not awaiting reconciliation')
        if root is not None and (not root or row['root']):
            db.execute('ROLLBACK'); raise ValueError('verified root can only replace an unknown root send')
        resolved_root=root if root is not None else row['root']
        state='root_sent' if resolved_root else 'task'
        db.execute("UPDATE tasks SET binding_state='unbound' WHERE id=?",(task['id'],))
        db.execute('UPDATE discoveries SET state=?,root=?,error=NULL,next_attempt=0 WHERE issue=?',
                   (state,resolved_root,issue))
        db.execute('COMMIT')


class Discovery:
    def __init__(self, store, github, channel, routes, clock=utc_now, watch=None, auto_enabled=None):
        self.store, self.github, self.channel, self.routes, self.clock, self.watch = store, github, channel, routes, clock, watch
        # Optional per-repo override hook (#191): repo(casefolded) -> bool;
        # a repo explicitly disabled via the repo config is never admitted.
        self.auto_enabled=auto_enabled
        self.enabled={(r['project'],r['repo'].casefold(),r['bot'],r['tenant'],r['chat']) for r in routes}
        self.dsh_repos={r['repo'].casefold() for r in routes if r.get('channel')=='dsh'}
        with store.connection() as db:
            db.executescript('''
                CREATE TABLE IF NOT EXISTS discovery_cursors (
                    repo TEXT PRIMARY KEY COLLATE NOCASE, started TEXT NOT NULL, cursor TEXT NOT NULL,
                    enabled INTEGER NOT NULL DEFAULT 1);
                CREATE TABLE IF NOT EXISTS discoveries (
                    issue TEXT PRIMARY KEY COLLATE NOCASE, project TEXT NOT NULL, repo TEXT NOT NULL,
                    bot TEXT NOT NULL, tenant TEXT NOT NULL, chat TEXT NOT NULL,
                    created_at TEXT NOT NULL, payload TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'pending',
                    task_id INTEGER, root TEXT, error TEXT, next_attempt REAL NOT NULL DEFAULT 0);
            ''')
            if 'next_attempt' not in {row['name'] for row in db.execute('PRAGMA table_info(discoveries)')}:
                db.execute('ALTER TABLE discoveries ADD COLUMN next_attempt REAL NOT NULL DEFAULT 0')
            if 'enabled' not in {row['name'] for row in db.execute('PRAGMA table_info(discovery_cursors)')}:
                db.execute('ALTER TABLE discovery_cursors ADD COLUMN enabled INTEGER NOT NULL DEFAULT 1')
            now=clock()
            configured={r['repo'].casefold() for r in routes}
            for row in db.execute('SELECT repo FROM discovery_cursors').fetchall():
                if row['repo'].casefold() not in configured:
                    db.execute('UPDATE discovery_cursors SET enabled=0 WHERE repo=?',(row['repo'],))
            for route in routes:
                db.execute('INSERT OR IGNORE INTO discovery_cursors(repo,started,cursor) VALUES(?,?,?)',
                           (route['repo'],now,now))
                db.execute('UPDATE discovery_cursors SET started=?,cursor=?,enabled=1 WHERE repo=? AND enabled=0',
                           (now,now,route['repo']))
            # An interrupted external call may have succeeded remotely.
            db.execute("UPDATE discoveries SET state='unknown',error='service stopped during send' WHERE state IN ('root_sending','thread_sending')")
            db.execute("UPDATE tasks SET binding_state='unknown' WHERE id IN (SELECT task_id FROM discoveries WHERE state='unknown') AND thread IS NULL")

    def scan(self, route):
        # A repo-level auto_discovery override also stops polling the route;
        # repos without a configured route can never be hot-activated (no
        # channel routing exists for them).
        if self.auto_enabled is not None and not self.auto_enabled(route['repo'].casefold()):
            return
        with self.store.connection() as db:
            cursor=db.execute('SELECT * FROM discovery_cursors WHERE repo=?',(route['repo'],)).fetchone()
        upper=self.clock()
        lower=max(cursor['started'],overlap(cursor['cursor']))
        issues=self.github.created_since(route['project'],route['repo'],lower)
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            for item in issues:
                if item['created_at'] < cursor['started']: continue
                issue=f"{route['repo']}#{item['number']}"
                db.execute('''INSERT OR IGNORE INTO discoveries(issue,project,repo,bot,tenant,chat,created_at,payload,state)
                    VALUES(?,?,?,?,?,?,?,?,?)''',
                    (issue,route['project'],route['repo'],route['bot'],route['tenant'],route['chat'],item['created_at'],
                     json.dumps(item,ensure_ascii=False), 'pending' if item['state'].lower()=='open' else 'closed'))
            db.execute('UPDATE discovery_cursors SET cursor=? WHERE repo=?',(upper,route['repo']))
            db.execute('COMMIT')

    def _reserve(self):
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            # A human may have resolved an uncertain binding through the existing CLI.
            db.execute("""UPDATE discoveries SET state='done',error=NULL WHERE state='unknown'
                AND task_id IN (SELECT id FROM tasks WHERE binding_state='bound' AND thread IS NOT NULL)""")
            rows=db.execute("""SELECT * FROM discoveries WHERE state IN ('pending','task','root_sent') AND next_attempt<=?
                ORDER BY created_at,repo COLLATE NOCASE,CAST(json_extract(payload,'$.number') AS INTEGER)""",(time.time(),)).fetchall()
            for row in rows:
                if (row['project'],row['repo'].casefold(),row['bot'],row['tenant'],row['chat']) not in self.enabled:
                    continue
                # A repo-level discovery override gates only NEW admissions;
                # already-admitted in-flight rows (task/root_sent) keep going.
                if row['state']=='pending' and self.auto_enabled is not None \
                        and not self.auto_enabled(row['repo'].casefold()):
                    continue
                if row['state']!='pending':
                    db.execute('COMMIT'); return dict(row)
                exists=db.execute('SELECT id FROM tasks WHERE lower(issue)=lower(?) LIMIT 1',(row['issue'],)).fetchone()
                if exists:
                    db.execute("UPDATE discoveries SET state='duplicate',task_id=? WHERE issue=?",(exists['id'],row['issue']))
                    continue
                payload=json.loads(row['payload'])
                # #199: a managed batch child carries an opaque durable marker.
                # Before its batch row is verified/published it must not be
                # queued; the row stays pending and is re-examined next tick.
                marker=extract_marker(payload.get('body') or '')
                if marker and marker_pending(self.store, marker, row['repo']):
                    continue
                creating=db.execute("SELECT channel,bot,tenant,request_message FROM tasks WHERE project=? AND state='creating'",(row['project'],)).fetchall()
                busy=False
                for pending in creating:
                    identity=json.dumps([pending['channel'],pending['bot'],pending['tenant'],pending['request_message']],
                                        ensure_ascii=False,separators=(',',':'))
                    request_id=hashlib.sha256(identity.encode('utf-8')).hexdigest()[:32]
                    if f'接入请求：{request_id}' in (payload.get('body') or ''):
                        busy=True; break
                project_identity=(getattr(self.github,'projects',{}).get(row['project'],{}).get('identity') or '')
                if creating and project_identity and (payload.get('author') or '').casefold()==project_identity.casefold():
                    # The marker may have been edited away while creation is unresolved.
                    busy=True
                if busy: continue
                text=f"GitHub Issue：{row['issue']}\nGitHub 作者：{payload.get('author') or '未知'}\n标题：{payload.get('title') or ''}"
                request_id='github:'+row['issue'].lower()
                channel='dsh' if row['repo'].casefold() in self.dsh_repos else 'feishu'
                cur=db.execute('''INSERT INTO tasks(channel,bot,tenant,chat,request_message,requester,initiator,project,request_text,issue,repository,state)
                    VALUES(?,?,?,?,?,?,?,?,?,?,?, 'spec')''',
                    (channel,row['bot'],row['tenant'],row['chat'],request_id,'','github',row['project'],text,row['issue'],row['repo']))
                # #199: declared Depends-on pins the task behind a durable gate
                # in the same transaction as admission; the task keeps its
                # normal spec state (the gate, not the state, is the guard).
                refresh_gate(db,cur.lastrowid,payload.get('body') or '')
                db.execute("UPDATE discoveries SET state='task',task_id=? WHERE issue=?",(cur.lastrowid,row['issue']))
                db.execute('COMMIT')
                return {**dict(row),'state':'task','task_id':cur.lastrowid}
            db.execute('COMMIT'); return None

    def _transition(self, issue, old, new, **values):
        with self.store.connection() as db:
            columns=['state=?']+[key+'=?' for key in values]
            cur=db.execute('UPDATE discoveries SET '+','.join(columns)+' WHERE issue=? AND state=?',
                           [new,*values.values(),issue,old])
            if cur.rowcount != 1: raise RuntimeError('discovery state changed')

    def admit_one(self):
        row=self._reserve()
        if not row: return None
        task=self.store.task(row['task_id'])
        if task['thread']:
            self._transition(row['issue'],row['state'],'done'); return task
        try:
            snapshot=self.github.issue_snapshot(row['project'],row['issue'])
        except Exception as exc:
            self._transition(row['issue'],row['state'],row['state'],error=type(exc).__name__,next_attempt=time.time()+60)
            raise
        if snapshot['state'].lower()!='open':
            with self.store.connection() as db:
                db.execute('BEGIN IMMEDIATE')
                db.execute("UPDATE tasks SET state='closed' WHERE id=?",(task['id'],))
                db.execute("UPDATE discoveries SET state='closed' WHERE issue=?",(row['issue'],))
                db.execute('COMMIT')
            return None
        if self.watch: self.watch.initialize(task['id'],snapshot)
        if row['repo'].casefold() in self.dsh_repos:
            # DSH admission needs no Feishu root/thread: durable binding marks the task Spec-eligible.
            with self.store.connection() as db:
                db.execute('BEGIN IMMEDIATE')
                cur=db.execute("UPDATE tasks SET binding_state='bound' WHERE id=? AND binding_state='unbound'",
                               (task['id'],))
                if cur.rowcount != 1:
                    db.execute('ROLLBACK')
                    self._transition(row['issue'],row['state'],row['state'],error='binding in progress',
                                     next_attempt=time.time()+60)
                    return None
                db.execute("UPDATE discoveries SET state='done',error=NULL WHERE issue=? AND state=?",
                           (row['issue'],row['state']))
                db.execute('COMMIT')
            return self.store.task(task['id'])
        key=hashlib.sha256(row['issue'].lower().encode()).hexdigest()[:32]
        if row['state']=='task':
            self._transition(row['issue'],'task','root_sending')
            try:
                repo,number=row['issue'].rsplit('#',1)
                root=self.channel.send_root(row['bot'],row['tenant'],row['chat'],
                    f"自动发现 Issue：https://github.com/{repo}/issues/{number}，正在进入需求分析。",key)
            except Exception as exc:
                self._transition(row['issue'],'root_sending','task' if isinstance(exc,DeliveryError) else 'unknown',
                                 error=type(exc).__name__,next_attempt=time.time()+60)
                if not isinstance(exc,DeliveryError):
                    with self.store.connection() as db:
                        db.execute("UPDATE tasks SET binding_state='unknown' WHERE id=? AND thread IS NULL",(task['id'],))
                raise
            self._transition(row['issue'],'root_sending','root_sent',root=root,error=None)
            row['state']='root_sent'; row['root']=root
        self._transition(row['issue'],'root_sent','thread_sending')
        if not self.store.claim_binding(task['id']):
            current=self.store.task(task['id'])
            if current['thread']:
                self._transition(row['issue'],'thread_sending','done'); return current
            if current['binding_state']=='unknown':
                self._transition(row['issue'],'thread_sending','unknown',error='binding requires reconciliation')
            else:
                self._transition(row['issue'],'thread_sending','root_sent',error='binding in progress',next_attempt=time.time()+60)
            return None
        try:
            root,thread=self.channel.create_thread(row['bot'],row['tenant'],row['root'],'开始分析这个 Issue，后续进度和问题会在这里反馈。',key)
        except Exception as exc:
            known=isinstance(exc,DeliveryError)
            self._transition(row['issue'],'thread_sending','root_sent' if known else 'unknown',
                             error=type(exc).__name__,next_attempt=time.time()+60)
            if known:
                with self.store.connection() as db:
                    db.execute("UPDATE tasks SET binding_state='unbound' WHERE id=? AND binding_state='binding'",(task['id'],))
            else: self.store.binding_unknown(task['id'])
            raise
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            db.execute("UPDATE tasks SET root=?,thread=?,binding_state='bound' WHERE id=?",(root,thread,task['id']))
            db.execute("UPDATE discoveries SET state='done',error=NULL WHERE issue=? AND state='thread_sending'",(row['issue'],))
            db.execute('COMMIT')
        return self.store.task(task['id'])
