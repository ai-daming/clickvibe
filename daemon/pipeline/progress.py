"""Reflect live executor output in one durable message per run."""
import hashlib
import json
import re
import time
from datetime import datetime
from pathlib import Path
from pipeline.errors import MessageEditLimit
from pipeline.core import run_key


def _message_parts(text, limit=1800):
    """Split large Markdown messages, reopening code fences across parts."""
    if len(text)<=limit: return [text]
    parts=[]; current=''; fence=None
    def flush():
        nonlocal current
        if not current: return
        parts.append(current+('\n'+fence+'\n' if fence else ''))
        current=(fence+'\n' if fence else '')
    for line in text.splitlines(keepends=True):
        match=re.match(r'^(`{3,}|~{3,})([^`~\n]*)\n?$',line)
        if match and len(current)+len(line)>limit: flush()
        if match:
            current+=line
            if fence is None: fence=match.group(1)
            elif match.group(1)==fence and not match.group(2).strip(): fence=None
            continue
        while line:
            available=limit-len(current)
            if available<=0:
                flush(); available=limit-len(current)
            current+=line[:available]; line=line[available:]
            if line: flush()
    if current: parts.append(current)
    return [f'（第 {i}/{len(parts)} 部分）\n\n{part}' for i,part in enumerate(parts,1)]


def _job_stage(path):
    """Read stage from the job's durable event stream; incomplete data is unknown."""
    if not path: return None
    try:
        with Path(path).open('rb') as stream:
            stream.seek(0,2); size=stream.tell(); start=max(0,size-65536); stream.seek(start)
            data=stream.read()
        if not data: return None
        if not data.endswith(b'\n'): return None
        lines=data.decode('utf-8',errors='strict').splitlines()
        if start: lines=lines[1:]
        current=None
        for line in lines:
            event=json.loads(line)
            stage,status=event.get('stage'),event.get('status')
            if (stage,status)==('coding','started'): current='开发中'
            elif (stage,status)==('review','started'): current='代码审查中'
            elif (stage,status)==('merge','started'): current='合并中'
            elif stage=='coding' and status=='pr' and current!='开发中': current=None
            elif stage=='review' and status!='started' and current!='代码审查中': current=None
            elif stage=='merge' and status=='merged' and current!='合并中': current=None
        return current
    except (OSError,UnicodeError,ValueError,AttributeError):
        return None


def _recent_activity(path):
    if not path:
        return [], None
    try:
        log=Path(path)
        with log.open('rb') as f:
            f.seek(0,2); start=f.tell(); blocks=[]; headers=0; following=b''
            while start and headers<4:
                length=min(start,65536); start-=length; f.seek(start)
                block=f.read(length); blocks.append(block)
                headers+=sum(match.start()<len(block) for match in re.finditer(rb'(?m)^\[\d\d:\d\d:\d\d\]\s+\xf0\x9f\x94\xa7\s+',block+following))
                following=block[:80]
            data=b''.join(reversed(blocks))
            if start: data=data.partition(b'\n')[2]
            lines=data.decode('utf-8',errors='replace').splitlines()
        activity=[]; current=None
        for line in lines:
            match=re.match(r'^\[(\d\d:\d\d:\d\d)\]\s+🔧\s+(.+)',line)
            if match:
                stamp,tool=match.groups()
                current={'stamp':stamp,'tool':tool,'command':None,'content':None,'edits':None,'details':[]}
                activity.append(('tool',current))
                continue
            if current and line.startswith('  command_json: '):
                try:
                    command=json.loads(line[len('  command_json: '):])
                    if isinstance(command,str): current['command']=command
                except ValueError:
                    current['details'].append('命令日志不完整')
            elif current and line.startswith('  content_json: '):
                try:
                    content=json.loads(line[len('  content_json: '):])
                    if isinstance(content,str): current['content']=content
                except ValueError:
                    current['details'].append('内容日志不完整')
            elif current and line.startswith('  command: '):
                current['command']=line[len('  command: '):].strip()
            elif current and line.startswith('  edits: '):
                raw=line[len('  edits: '):]
                try:
                    edits=json.loads(raw)
                    if isinstance(edits,list) and all(isinstance(edit,dict) and isinstance(edit.get('oldText'),str) and isinstance(edit.get('newText'),str) for edit in edits):
                        current['edits']=edits
                    else: current['details'].append('edits: '+raw)
                except ValueError:
                    current['details'].append('edits: '+raw)
            elif current and line.startswith('  ') and ': ' in line:
                current['details'].append(line.strip()[:220])
            elif line.strip() and not line.startswith(('  ','Warning:','WARN:','ERROR:')):
                current=None
                value=line.strip()
                if not value.startswith(('SPEC_RESULT:','PIPELINE_')):
                    table_like='|' in value
                    limit=1000 if table_like else 220
                    if table_like and len(value)>limit:
                        value=value[:limit-2]+('…|' if value.endswith('|') else '…')
                    else: value=value[:limit]
                    activity.append(('text',value))
        text_indexes=[i for i,(kind,_) in enumerate(activity) if kind=='text']
        tool_indexes=[i for i,(kind,_) in enumerate(activity) if kind=='tool']
        selected=set(text_indexes[-8:]+tool_indexes[-3:])
        if len(text_indexes)>8 and '|' in activity[text_indexes[-8]][1]:
            start=text_indexes[-8]
            first=start
            while first and activity[first-1][0]=='text' and '|' in activity[first-1][1]: first-=1
            prefix=[value for kind,value in activity[first:start] if kind=='text']
            for index,line in enumerate(prefix):
                if index and re.match(r'^\|?\s*:?-{3,}:?\s*\|',line):
                    selected.update((first+index-1,first+index))
                    break
        result=[]; previous_kind=None
        for index,(kind,value) in enumerate(activity):
            if index not in selected: continue
            if result and (kind=='tool' or previous_kind=='tool'): result.append('')
            previous_kind=kind
            if kind=='text':
                result.append(value)
                continue
            stamp,tool,command=value['stamp'],value['tool'],value['command']
            if command:
                fences=[]
                for char in ('`','~'):
                    runs=re.findall(re.escape(char)+r'+',command)
                    fences.append(char*max(3,max((len(run)+1 for run in runs),default=3)))
                fence=min(fences,key=len)
                if len(fence)>100:
                    formatted='\n'.join('    '+line for line in command.split('\n'))
                else:
                    formatted=f'{fence}bash\n{command}\n{fence}'
                entry=f'{stamp} · 执行命令\n\n{formatted}'
            else:
                entry=f'{stamp} · 使用工具：{tool}'
            if value['details']: entry+='\n'+'\n'.join(value['details'])
            if value['edits'] is not None:
                for index,edit in enumerate(value['edits'],1):
                    entry+=f"\n\n修改 {index} · 原内容\n\n{edit['oldText']}\n\n修改 {index} · 新内容\n\n{edit['newText']}"
            content=value['content']
            if content:
                entry+='\n\n'+content.rstrip()
            result.append(entry)
        return result,log.stat().st_mtime
    except OSError:
        return [], None


class ProgressReporter:
    def __init__(self,tasks,messages,channel,is_alive,clock=time.time):
        self.tasks,self.messages,self.channel,self.is_alive,self.clock=tasks,messages,channel,is_alive,clock
        self.last_text={}
        with self.tasks.connection() as db:
            db.execute('''CREATE TABLE IF NOT EXISTS progress_runs (
                id TEXT PRIMARY KEY, task_id INTEGER NOT NULL, phase TEXT NOT NULL,
                run_path TEXT NOT NULL, finished INTEGER NOT NULL DEFAULT 0)''')

    def _active(self):
        result=[]
        with self.tasks.connection() as db:
            specs=[dict(row) for row in db.execute("SELECT * FROM spec_claims WHERE state IN ('running','reconcile')")]
            jobs=[dict(row) for row in db.execute("SELECT * FROM jobs WHERE state IN ('running','reconcile')")]
        for claim in specs:
            result.append((claim['task_id'],'Spec',claim))
        for job in jobs:
            result.append((job['task_id'],'开发与审查',job))
        return result

    def tick(self):
        active={}
        for task_id,phase,run in self._active():
            task=self.tasks.task(task_id)
            dsh=bool(task) and task['channel']=='dsh'
            if not task or (not task['root'] and not dsh) or not run['log_path']:
                continue
            with self.tasks.connection() as db:
                previous=db.execute('SELECT id FROM progress_runs WHERE task_id=? AND phase=? AND run_path=? ORDER BY rowid DESC LIMIT 1',
                                    (task_id,phase,run['log_path'])).fetchone()
                key=previous['id'] if previous else run_key(task_id,phase,run['log_path'])
                db.execute('INSERT OR IGNORE INTO progress_runs(id,task_id,phase,run_path) VALUES(?,?,?,?)',
                           (key,task_id,phase,run['log_path']))
                sent=None; needs_queue=False
                if not dsh:
                    sent=db.execute('SELECT payload,state FROM outbox WHERE app=? AND tenant=? AND id=?',
                                    (task['bot'],task['tenant'],key)).fetchone()
                    legacy=sent and json.loads(sent['payload']).get('format')!='markdown'
                    needs_queue=sent is None
                    if legacy and sent['state']=='sent':
                        next_id=hashlib.sha256((key+':markdown').encode()).hexdigest()[:40]
                        db.execute('UPDATE progress_runs SET finished=1 WHERE id=?',(key,))
                        db.execute('INSERT OR IGNORE INTO progress_runs(id,task_id,phase,run_path) VALUES(?,?,?,?)',
                                   (next_id,task_id,phase,run['log_path']))
                        key=next_id
                        needs_queue=True
            active[key]=(task,phase,run)
            if needs_queue and not dsh:
                label='执行进度' if phase=='开发与审查' else phase
                self.messages.queue_message(task['bot'],task['tenant'],key,task['root'],{'text':f"{task['issue']}：{label}进度已建立。",'format':'markdown'})
        with self.tasks.connection() as db:
            rows=[dict(row) for row in db.execute('SELECT * FROM progress_runs WHERE finished=0')]
        for row in rows:
            task=self.tasks.task(row['task_id'])
            if not task: continue
            if task['channel']=='dsh':
                # DSH progress is durable in progress_runs; no remote update, just lifecycle close-out.
                current=active.get(row['id'])
                if not current or current[2]['state']=='reconcile':
                    with self.tasks.connection() as db:
                        db.execute('UPDATE progress_runs SET finished=1 WHERE id=?',(row['id'],))
                continue
            with self.messages.connect() as db:
                sent=db.execute('SELECT state,remote_id,payload FROM outbox WHERE app=? AND tenant=? AND id=?',
                                (task['bot'],task['tenant'],row['id'])).fetchone()
            if not sent or sent['state']!='sent' or not sent['remote_id']: continue
            current=active.get(row['id']); recent,mtime=_recent_activity(row['run_path'])
            if json.loads(sent['payload']).get('format')!='markdown':
                if not current:
                    with self.tasks.connection() as db:
                        db.execute('UPDATE progress_runs SET finished=1 WHERE id=?',(row['id'],))
                continue
            if current and current[2]['state']=='reconcile':
                status='执行中断，结果待核对'
            elif current:
                run=current[2]
                alive=bool(run['pid'] and run['process_marker'] and self.is_alive(run['pid'],run['process_marker']))
                status='运行中' if alive else '进程已停止，正在核对结果'
                if mtime and alive:
                    age=max(0,int((self.clock()-mtime)//60))
                    if age>=2: status+=f'；已 {age} 分钟没有新输出'
            else:
                status={'queued':'已进入开发队列','running':'已进入下一阶段','waiting':'等待人工处理',
                        'merged':'已合并','blocked':'已阻塞','unknown':'执行结果待核对',
                        'spec':'等待答复或下一轮分析'}.get(task['state'],task['state'])
            label=row['phase']
            if label=='开发与审查':
                label=(_job_stage(current[2].get('event_path')) or '阶段待确认') if current and status.startswith('运行中') else '执行进度'
            lines=[f"{task['issue']} · {label}",f'状态：{status}']
            if mtime: lines.append('最近输出：'+datetime.fromtimestamp(mtime).strftime('%H:%M:%S'))
            if recent: lines.extend(['','最近执行过程：',*recent])
            text='\n'.join(lines)
            parts=_message_parts(text)
            pending_parts=False
            if len(parts)>1:
                groups=[]; group=[]
                for item in recent:
                    if not item:
                        if group: groups.append('\n'.join(group)); group=[]
                    else: group.append(item)
                if group: groups.append('\n'.join(group))
                for group in groups:
                    digest=hashlib.sha256(group.encode()).hexdigest()
                    for index,part in enumerate(_message_parts(group)):
                        part_id=hashlib.sha256(f"{row['id']}:activity:{digest}:{index}".encode()).hexdigest()[:40]
                        self.messages.queue_message(task['bot'],task['tenant'],part_id,task['root'],{'text':part,'format':'markdown'})
                        with self.messages.connect() as db:
                            delivery=db.execute('SELECT state FROM outbox WHERE app=? AND tenant=? AND id=?',
                                                (task['bot'],task['tenant'],part_id)).fetchone()
                        if not delivery or delivery['state']!='sent': pending_parts=True
                text='\n'.join(lines[:3])+'\n\n最近执行过程较长，完整内容分条发送。'
            if self.last_text.get(row['id']) != text:
                try: self.channel.update(task['bot'],task['tenant'],sent['remote_id'],text)
                except MessageEditLimit:
                    next_id=hashlib.sha256((row['id']+':next').encode()).hexdigest()[:40]
                    with self.tasks.connection() as db:
                        db.execute('UPDATE progress_runs SET finished=1 WHERE id=?',(row['id'],))
                        db.execute('INSERT OR IGNORE INTO progress_runs(id,task_id,phase,run_path) VALUES(?,?,?,?)',
                                   (next_id,row['task_id'],row['phase'],row['run_path']))
                    label='执行进度' if row['phase']=='开发与审查' else row['phase']
                    self.messages.queue_message(task['bot'],task['tenant'],next_id,task['root'],{'text':f"{task['issue']}：{label}进度已建立。",'format':'markdown'})
                    continue
                except Exception as exc:
                    import sys
                    print(f'progress update: {type(exc).__name__}',file=sys.stderr,flush=True)
                    continue
                self.last_text[row['id']]=text
            if (not current or current[2]['state']=='reconcile') and not pending_parts:
                with self.tasks.connection() as db:
                    db.execute('UPDATE progress_runs SET finished=1 WHERE id=?',(row['id'],))
