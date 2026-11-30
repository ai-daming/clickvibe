import tempfile
import time
import unittest
from pathlib import Path
from pipeline.core import Store as TaskStore
from pipeline.store import Store as MessageStore
from pipeline.progress import ProgressReporter


class Channel:
    def __init__(self): self.updates=[]
    def update(self, bot, tenant, remote_id, text): self.updates.append((remote_id,text))


class ProgressTest(unittest.TestCase):
    def test_recent_commands_are_grouped_limited_and_fenced(self):
        from pipeline.progress import _recent_activity
        with tempfile.TemporaryDirectory() as tmp:
            log=Path(tmp)/'log'
            log.write_text('分析正文\n'+''.join(f'[09:45:0{n}] 🔧 bash\n  command: echo {n}\n' for n in range(4)))
            recent,_=_recent_activity(log); rendered='\n'.join(recent)
            self.assertIn('分析正文',rendered)
            self.assertNotIn('echo 0',rendered)
            self.assertIn('09:45:03 · 执行命令\n\n```bash\necho 3\n```',rendered)
            self.assertNotIn('使用工具：bash',rendered)

    def test_long_command_and_embedded_fence_are_shown_in_full(self):
        from pipeline.progress import _recent_activity
        with tempfile.TemporaryDirectory() as tmp:
            log=Path(tmp)/'log'
            command='echo ``` ~~~ '+('x'*230)+' END'
            log.write_text('[09:45:22] 🔧 bash\n  command: '+command+'\n')
            recent,_=_recent_activity(log); rendered='\n'.join(recent)
            self.assertIn('````bash\n'+command+'\n````',rendered)
            self.assertNotIn('（命令已截断）',rendered)

    def test_stream_filter_multiline_command_round_trips_to_progress(self):
        import json, subprocess
        from pipeline.progress import _recent_activity
        source=(Path(__file__).parents[1]/'skills/issue-pr-pipeline/run.sh').read_text()
        function=source[source.index('stream_filter()'):source.index('\nrun_agent()')]
        command='cd /tmp\nprintf "%s\\n" "first"\nprintf "%s\\n" "second"'
        event=json.dumps({'type':'tool_execution_start','toolName':'bash','args':{'command':command}})+'\n'
        output=subprocess.run(['bash','-c',function+'\nstream_filter'],input=event,text=True,capture_output=True,check=True).stdout
        with tempfile.TemporaryDirectory() as tmp:
            log=Path(tmp)/'log'; log.write_text(output)
            recent,_=_recent_activity(log); rendered='\n'.join(recent)
            self.assertIn('```bash\n'+command+'\n```',rendered)
            self.assertEqual(rendered.count('执行命令'),1)

    def test_recent_activity_reads_complete_command_across_64kb_boundary(self):
        import json
        from pipeline.progress import _recent_activity
        command='printf '+('长'*40000)+' END'
        with tempfile.TemporaryDirectory() as tmp:
            log=Path(tmp)/'log'
            log.write_text('[09:45:22] 🔧 bash\n  command_json: '+json.dumps(command,ensure_ascii=False)+'\n')
            recent,_=_recent_activity(log)
            self.assertIn(command,'\n'.join(recent))

    def test_long_progress_is_sent_in_durable_bounded_parts(self):
        import json
        from pipeline.channels.feishu.client import _content
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); tasks=TaskStore(root/'db'); messages=MessageStore(root/'db'); channel=Channel()
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u','project':'p','text':'需求','issue':'a/b#14'})
            tasks.bind(task['id'],'root','thread'); tasks.claim_spec('w')
            command='printf '+('长\\"'*12000)+' END'
            log=root/'log'; log.write_text('[09:45:22] 🔧 bash\n  command_json: '+json.dumps(command,ensure_ascii=False)+'\n')
            tasks.register_spec_process(task['id'],'w',1,123,'marker','event',str(log))
            p=ProgressReporter(tasks,messages,channel,is_alive=lambda *args:True)
            p.tick(); item=messages.claim_message('sender'); messages.finish_message('b','t',item['id'],'sender','sent','root-progress')
            p.tick()
            queued_before=[message['id'] for message in messages.pending_messages()]
            ProgressReporter(tasks,messages,channel,is_alive=lambda *args:True).tick()
            self.assertEqual(queued_before,[message['id'] for message in messages.pending_messages()])
            items=[]
            while item:=messages.claim_message('sender'):
                items.append(item)
                body={'msg_type':'post','content':json.dumps(_content(item['payload']['text'],True),ensure_ascii=False),'reply_in_thread':True,'uuid':item['id']}
                self.assertLess(len(json.dumps(body,ensure_ascii=False).encode()),30000)
                messages.finish_message('b','t',item['id'],'sender','sent','part-'+str(len(items)))
            self.assertGreater(len(items),1)
            combined=''.join(item['payload']['text'] for item in items)
            self.assertIn('printf ',combined); self.assertIn(' END',combined)
            self.assertEqual(combined.count('长'),command.count('长'))
            for item in items:
                self.assertEqual(item['payload']['text'].count('```') % 2,0)
            again=ProgressReporter(tasks,messages,channel,is_alive=lambda *args:True); again.tick()
            self.assertEqual(messages.pending_messages(),[])
            with log.open('a') as stream:
                stream.write('[09:45:23] 🔧 bash\n  command: echo next\n')
            again.tick()
            new_messages=messages.pending_messages()
            self.assertFalse(any('长' in json.loads(item['payload'])['text'] for item in new_messages))

    def test_markdown_written_by_tool_keeps_table_structure(self):
        import json, subprocess
        from pipeline.progress import _recent_activity
        source=(Path(__file__).parents[1]/'skills/issue-pr-pipeline/run.sh').read_text()
        function=source[source.index('stream_filter()'):source.index('\nrun_agent()')]
        report='# 审查报告\n\n| 项目 | 结果 |\n| --- | --- |\n| 测试 | 通过 |\n'
        event=json.dumps({'type':'tool_execution_start','toolName':'write','args':{'content':report,'path':'/tmp/report.md'}})+'\n'
        output=subprocess.run(['bash','-c',function+'\nstream_filter'],input=event,text=True,capture_output=True,check=True).stdout
        with tempfile.TemporaryDirectory() as tmp:
            log=Path(tmp)/'log'; log.write_text(output)
            recent,_=_recent_activity(log); rendered='\n'.join(recent)
            self.assertIn('path: /tmp/report.md',rendered)
            self.assertIn(report.rstrip(),rendered)
            self.assertNotIn('content: # 审查报告',rendered)

    def test_edit_tool_renders_all_markdown_changes_without_json_truncation(self):
        import json, subprocess
        from pipeline.progress import _recent_activity
        source=(Path(__file__).parents[1]/'skills/issue-pr-pipeline/run.sh').read_text()
        function=source[source.index('stream_filter()'):source.index('\nrun_agent()')]
        edits=[{'oldText':'## 原内容\n\n'+('旧'*230), 'newText':'## 新内容\n\n| 项目 | 结果 |\n| --- | --- |\n| 更新 | 完成 |'},
               {'oldText':'第二处原文', 'newText':'第二处新文'}]
        event=json.dumps({'type':'tool_execution_start','toolName':'edit','args':{'edits':edits,'path':'/tmp/report.md'}},ensure_ascii=False)+'\n'
        output=subprocess.run(['bash','-c',function+'\nstream_filter'],input=event,text=True,capture_output=True,check=True).stdout
        with tempfile.TemporaryDirectory() as tmp:
            log=Path(tmp)/'log'; log.write_text(output)
            recent,_=_recent_activity(log); rendered='\n'.join(recent)
            self.assertIn('path: /tmp/report.md',rendered)
            for edit in edits:
                self.assertIn(edit['oldText'],rendered)
                self.assertIn(edit['newText'],rendered)
            self.assertNotIn('edits: [{',rendered)

    def test_long_written_markdown_is_shown_in_full(self):
        import json
        from pipeline.progress import _recent_activity
        with tempfile.TemporaryDirectory() as tmp:
            log=Path(tmp)/'log'
            content='# 报告\n'+('长'*7000)+' END'
            log.write_text('[09:45:22] 🔧 write\n  content_json: '+json.dumps(content,ensure_ascii=False)+'\n  path: /tmp/report.md\n')
            recent,_=_recent_activity(log); rendered='\n'.join(recent)
            self.assertIn(content,rendered)
            self.assertNotIn('（内容已截断）',rendered)

    def test_agent_model_error_is_emitted_for_the_current_invocation(self):
        import json, shlex, subprocess
        source=(Path(__file__).parents[1]/'skills/issue-pr-pipeline/run.sh').read_text()
        functions=source[source.index('stream_filter()'):source.index('\nexpect_line()')]
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); (root/'prompts').mkdir(); (root/'prompts/spec-common.md').write_text('common')
            event={'type':'message_end','message':{'role':'assistant','stopReason':'error',
                                                   'errorMessage':'402: insufficient_balance','content':[]}}
            agent=root/'agent'; agent.write_text('#!/bin/sh\nprintf \'%s\\n\' '+shlex.quote(json.dumps(event))+'\n'); agent.chmod(0o755)
            script='''set -o pipefail
WORK="$1"; SKILL_DIR="$1"; AGENT_CLI="$1/agent"; SPEC_MODEL=""; issue=1
render_prompt() { printf prompt > "$2"; }
emit_event() { printf '%s|%s|%s\\n' "$1" "$2" "$3" > "$WORK/events"; }
'''+functions+'''\nrun_agent template spec "$WORK" "$WORK/output"'''
            result=subprocess.run(['bash','-c',script,'test',str(root)],capture_output=True,text=True)
            self.assertNotEqual(result.returncode,0)
            self.assertEqual((root/'events').read_text().strip(),'model|error|402: insufficient_balance')

    def test_live_event_log_is_outside_agent_work_directory(self):
        import shlex, subprocess
        source=(Path(__file__).parents[1]/'skills/issue-pr-pipeline/run.sh').read_text()
        functions=source[source.index('stream_filter()'):source.index('\nexpect_line()')]
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); work=root/'work'; work.mkdir(); tmpdir=root/'tmp'; tmpdir.mkdir()
            agent=root/'agent'
            agent.write_text('#!/bin/sh\nfind '+shlex.quote(str(root))+" -name '*agent-events*' > "+shlex.quote(str(root/'found'))+'\n')
            agent.chmod(0o755)
            script='''set -o pipefail
WORK="$1/work"; TMPDIR="$1/tmp"; AGENT_CLI="$1/agent"; CODING_MODEL=""; issue=1
render_prompt() { printf prompt > "$2"; }
emit_event() { :; }
'''+functions+'''\nrun_agent template coding "$WORK" "$WORK/output"'''
            subprocess.run(['bash','-c',script,'test',str(root)],capture_output=True,text=True,check=True)
            found=(root/'found').read_text().splitlines()
            self.assertEqual(len(found),1)
            self.assertEqual(Path(found[0]).parent,tmpdir)


    def test_job_stage_changes_in_one_message_and_recovers_from_event_file(self):
        import json
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); tasks=TaskStore(root/'db'); messages=MessageStore(root/'db'); channel=Channel()
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u','project':'p','text':'需求','issue':'a/b#14'})
            tasks.bind(task['id'],'root','thread'); tasks.ready(task['id'],'contract',1); job=tasks.claim('worker',1)
            log=root/'log'; log.write_text('working'); events=root/'events'; events.write_text('')
            tasks.register_process(job['id'],'worker',123,'marker',str(events),str(log))
            progress=ProgressReporter(tasks,messages,channel,is_alive=lambda *args:True)
            progress.tick(); item=messages.claim_message('sender'); messages.finish_message('b','t',item['id'],'sender','sent','remote')
            progress.tick(); self.assertIn('阶段待确认',channel.updates[-1][1])
            for stage,status,expected in [('coding','started','开发中'),('coding','pr','开发中'),
                                          ('review','started','代码审查中'),('review','APPROVE','代码审查中'),
                                          ('merge','started','合并中'),('coding','started','开发中')]:
                with events.open('a') as f: f.write(json.dumps({'stage':stage,'status':status})+'\n')
                progress.tick(); self.assertIn(' · '+expected,channel.updates[-1][1])
                self.assertEqual(channel.updates[-1][0],'remote')
            progress=ProgressReporter(tasks,messages,channel,is_alive=lambda *args:True)
            progress.tick(); self.assertIn(' · 开发中',channel.updates[-1][1])
            with events.open('a') as f: f.write('{"stage":"review"')
            progress.tick(); self.assertIn('阶段待确认',channel.updates[-1][1])
            self.assertEqual(len(messages.pending_messages()),0)

    def test_existing_development_progress_keeps_its_outbox_message(self):
        import hashlib,json
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); tasks=TaskStore(root/'db'); messages=MessageStore(root/'db'); channel=Channel()
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u','project':'p','text':'需求','issue':'a/b#14'})
            tasks.bind(task['id'],'root','thread'); tasks.ready(task['id'],'contract',1); job=tasks.claim('worker',1)
            log=root/'log'; log.write_text('working'); events=root/'events'; events.write_text('{"stage":"review","status":"started"}\n')
            tasks.register_process(job['id'],'worker',123,'marker',str(events),str(log))
            p=ProgressReporter(tasks,messages,channel,is_alive=lambda *args:True)
            key=hashlib.sha256(json.dumps([task['id'],'开发与审查',str(log)],ensure_ascii=False).encode()).hexdigest()[:40]
            with tasks.connection() as db:
                db.execute('INSERT INTO progress_runs(id,task_id,phase,run_path) VALUES(?,?,?,?)',(key,task['id'],'开发与审查',str(log)))
            messages.queue_message('b','t',key,'root',{'text':'a/b#14：开发与审查进度已建立。','format':'markdown'})
            item=messages.claim_message('sender'); messages.finish_message('b','t',item['id'],'sender','sent','remote')
            p.tick(); self.assertIn('代码审查中',channel.updates[-1][1]); self.assertEqual(channel.updates[-1][0],'remote')

    def test_recent_markdown_table_keeps_header_when_rows_are_long(self):
        from pipeline.progress import _recent_activity
        with tempfile.TemporaryDirectory() as tmp:
            log=Path(tmp)/'log'
            rows='\n'.join(f'| item-{n} | '+('x'*240)+' |' for n in range(12))
            log.write_text('## 结果\n| 指标 | 详情 |\n| --- | --- |\n'+rows+'\n')
            recent,_=_recent_activity(log)
            self.assertIn('| 指标 | 详情 |',recent)
            self.assertIn('| --- | --- |',recent)
            self.assertTrue(any('item-11' in line and line.endswith('|') for line in recent))

    def test_markdown_table_without_outer_pipes_keeps_header(self):
        from pipeline.progress import _recent_activity
        with tempfile.TemporaryDirectory() as tmp:
            log=Path(tmp)/'log'
            log.write_text('指标 | 值\n--- | ---\n'+'\n'.join(f'行{n} | {n}' for n in range(12)))
            recent,_=_recent_activity(log)
            self.assertEqual(recent[:2],['指标 | 值','--- | ---'])
    def test_live_legacy_text_progress_continues_as_new_markdown_message(self):
        import hashlib,json
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=TaskStore(path); messages=MessageStore(path); channel=Channel()
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u','project':'p','text':'需求','issue':'a/b#14'})
            tasks.bind(task['id'],'root','thread'); tasks.claim_spec('w')
            log=Path(tmp)/'log'; log.write_text('## 结论\n\n| 指标 | 值 |\n| --- | --- |\n| tokens | 5 |\n')
            tasks.register_spec_process(task['id'],'w',1,123,'marker','event',str(log))
            progress=ProgressReporter(tasks,messages,channel,is_alive=lambda *args:True)
            key=hashlib.sha256(json.dumps([task['id'],'Spec',str(log)],ensure_ascii=False).encode()).hexdigest()[:40]
            with tasks.connection() as db:
                db.execute('INSERT INTO progress_runs(id,task_id,phase,run_path) VALUES(?,?,?,?)',(key,task['id'],'Spec',str(log)))
            messages.queue_message('b','t',key,'root',{'text':'a/b#14：Spec进度已建立。'})
            old=messages.claim_message('sender'); messages.finish_message('b','t',old['id'],'sender','sent','old-text')
            progress.tick(); new=messages.claim_message('sender')
            self.assertNotEqual(new['id'],key); self.assertEqual(new['payload']['format'],'markdown')
            self.assertEqual(channel.updates,[])
            messages.finish_message('b','t',new['id'],'sender','sent','new-post'); progress.tick()
            self.assertIn('| 指标 | 值 |',channel.updates[-1][1])
    def test_edit_limit_continues_in_a_new_progress_message(self):
        from pipeline.errors import MessageEditLimit
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=TaskStore(path); messages=MessageStore(path)
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u','project':'p','text':'需求','issue':'a/b#14'})
            tasks.bind(task['id'],'root','thread'); tasks.claim_spec('w')
            log=Path(tmp)/'log'; log.write_text('working'); tasks.register_spec_process(task['id'],'w',1,123,'marker','event',str(log))
            class Limited(Channel):
                def update(self,bot,tenant,remote,text):
                    if remote=='old': raise MessageEditLimit()
                    super().update(bot,tenant,remote,text)
            channel=Limited(); p=ProgressReporter(tasks,messages,channel,is_alive=lambda *args:True)
            p.tick(); item=messages.claim_message('sender'); messages.finish_message('b','t',item['id'],'sender','sent','old')
            p.tick(); p.tick(); item=messages.claim_message('sender'); self.assertIsNotNone(item)
            messages.finish_message('b','t',item['id'],'sender','sent','new'); p.tick()
            self.assertEqual(channel.updates[-1][0],'new')

    def test_waiting_reconciliation_is_reported_after_restart(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=TaskStore(path); messages=MessageStore(path); channel=Channel()
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u','project':'p','text':'需求','issue':'a/b#14'})
            tasks.bind(task['id'],'root','thread'); tasks.claim_spec('w')
            log=Path(tmp)/'log'; log.write_text('[09:45:22] 🔧 bash\n  command: git status\n',encoding='utf-8')
            tasks.register_spec_process(task['id'],'w',1,123,'marker','event',str(log))
            tasks.mark_spec_uncertain(task['id'],'w',1)
            p=ProgressReporter(tasks,messages,channel,is_alive=lambda *args:False)
            p.tick(); item=messages.claim_message('sender'); messages.finish_message('b','t',item['id'],'sender','sent','remote')
            p.tick(); self.assertIn('执行中断，结果待核对',channel.updates[-1][1])
            again=ProgressReporter(tasks,messages,channel,is_alive=lambda *args:False)
            again.tick(); self.assertEqual(len(channel.updates),1)

    def test_live_spec_updates_one_message_and_reports_stale_activity(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=TaskStore(path); messages=MessageStore(path); channel=Channel()
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u','project':'p','text':'需求','issue':'a/b#14'})
            tasks.bind(task['id'],'root','thread'); claim=tasks.claim_spec('w')
            log=Path(tmp)/'log'; log.write_text('[09:45:22] 🔧 bash\n  command: git log --oneline -5\n',encoding='utf-8')
            tasks.register_spec_process(task['id'],'w',1,123,'marker',str(Path(tmp)/'events'),str(log))
            now=log.stat().st_mtime
            progress=ProgressReporter(tasks,messages,channel,is_alive=lambda *args:True,clock=lambda:now)
            progress.tick(); pending=messages.pending_messages(); self.assertEqual(len(pending),1)
            item=messages.claim_message('sender',now=now); messages.finish_message('b','t',item['id'],'sender','sent','remote1')
            progress.tick(); self.assertIn('```bash\ngit log --oneline -5\n```',channel.updates[-1][1]); self.assertIn('最近输出：',channel.updates[-1][1]); self.assertIn('运行中',channel.updates[-1][1]); self.assertNotIn('0 分钟',channel.updates[-1][1])
            with log.open('a',encoding='utf-8') as output:
                output.write('[09:45:30] 🔧 read\n  path: src/app.py\n')
            progress.tick(); self.assertIn('src/app.py',channel.updates[-1][1])
            progress.clock=lambda:now+130; progress.tick()
            self.assertIn('2 分钟',channel.updates[-1][1]); self.assertEqual(len(messages.pending_messages()),0)
            tasks.finish_spec(task['id'],'w',1); progress.tick()
            self.assertIn('等待',channel.updates[-1][1])

    def test_stopped_process_is_not_reported_as_active(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=TaskStore(path); messages=MessageStore(path); channel=Channel()
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u','project':'p','text':'需求','issue':'a/b#1'})
            tasks.bind(task['id'],'root','thread'); tasks.claim_spec('w')
            log=Path(tmp)/'log'; log.write_text(''); tasks.register_spec_process(task['id'],'w',1,123,'marker','event',str(log))
            p=ProgressReporter(tasks,messages,channel,is_alive=lambda *args:False,clock=time.time)
            p.tick(); item=messages.claim_message('sender'); messages.finish_message('b','t',item['id'],'sender','sent','remote')
            p.tick(); self.assertIn('已停止',channel.updates[-1][1])
