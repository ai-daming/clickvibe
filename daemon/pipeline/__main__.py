"""Single-host service entry point. Configure applications before running."""
import argparse
import hashlib
import json
import multiprocessing
import os
from pathlib import Path
import signal
import sys
import threading
import time

from pipeline.app import build_components
from pipeline.channels.feishu.listener import listener_process
from pipeline.delivery import deliver_one
from pipeline.event_worker import process_one
from pipeline.manual_merge import check_waiting, poll_manual_candidates
from pipeline.process_identity import is_alive
from pipeline.recovery import reconcile_stopped
from pipeline.spec_recovery import recover_spec
from pipeline.store import Store
from pipeline.service_lock import service_lock


def run_service(config):
    bots=config.get('bots') or {}
    stop=threading.Event()
    def request_stop(*_): stop.set()
    signal.signal(signal.SIGTERM,request_stop)
    signal.signal(signal.SIGINT,request_stop)
    components=build_components(config,os.environ)
    components['task_history'].prepare(hold=True)
    for name in bots:
        components['task_history'].prepare(bot=name,hold=True)
    components['tasks'].recover_bindings()
    control_api = None
    from pipeline.api import start_control_api
    control_api, control_port = start_control_api(config, os.environ, components, components['tasks'])
    if control_api is not None:
        print(f'control API listening on port {control_port}', file=sys.stderr, flush=True)
    components['events'].recover_event_claims(set(),retry_safe=True)
    components['events'].recover_message_claims(set(),retry_window=3540)
    if components['intakes']:
        components['intakes'].recover_bindings()
        components['intakes'].recover_promotions()
        components['intakes'].recover_uploads()
        components['intakes'].recover_notes()
        components['intakes'].prepare_history_recovery()
    uncertain_events=components['events'].reconciling_events()
    uncertain_messages=components['events'].reconciling_messages()
    if uncertain_events or uncertain_messages:
        print(f"需要核对的事件：{len(uncertain_events)}；消息：{len(uncertain_messages)}",file=sys.stderr,flush=True)
    if stop.is_set(): return
    ctx=multiprocessing.get_context('spawn')
    listeners={}
    def start_listener(name):
        p=ctx.Process(target=listener_process,args=(name,config['bots'][name],config['database']),daemon=True)
        p.start()
        return p
    for name in bots:
        listeners[name]={'process':start_listener(name),'retry_at':0,'failures':0}
    github_verify=components['development_worker'].verify_merge
    initial_ids={j['id'] for j in components['tasks'].running_jobs()}
    initial_specs={j['task_id'] for j in components['tasks'].running_specs()}
    def work(label,action):
        while not stop.is_set():
            try:
                result=action()
                if result is None or result == 'retry': stop.wait(.5)
                elif result in ('unknown','reconcile'):
                    print(f'{label}: outcome requires reconciliation',file=sys.stderr,flush=True)
            except Exception as exc:
                print(f'{label}: {type(exc).__name__}',file=sys.stderr,flush=True)
                stop.wait(1)
    def recover():
        reconcile_stopped(components['tasks'],components['events'],is_alive,github_verify,initial_ids,details=components['development_worker'].details,watch=components['watch'])
        recover_spec(components['tasks'],components['pipeline'],is_alive,initial_specs,watch=components['watch'])
        if initial_ids:
            current={j['id'] for j in components['tasks'].running_jobs()}
            initial_ids.intersection_update(current)
        if initial_specs:
            current_specs={j['task_id'] for j in components['tasks'].running_specs()}
            initial_specs.intersection_update(current_specs)
        stop.wait(1)
        return None
    def notify_event_problem(event):
        payload=event['payload']
        root=payload.get('root') or payload.get('message_id')
        if not root: return
        key=hashlib.sha256(f"event-error:{event['app']}:{event['tenant']}:{event['event_id']}".encode()).hexdigest()[:40]
        components['events'].queue_message(event['app'],event['tenant'],key,root,
            {'text':'处理暂时中断，结果需要核对；已保留记录，避免重复操作。','mention':payload.get('sender')})

    def check_manual_merges():
        check_waiting(components['tasks'],components['events'],github_verify,details=components['development_worker'].details,watch=components['watch'])
        try:
            poll_manual_candidates(components['tasks'],components['github'])
        except Exception as exc:
            print(f'manual candidates: {type(exc).__name__}',file=sys.stderr,flush=True)
        stop.wait(30)
        return None
    def update_progress():
        components['progress'].tick()
        stop.wait(5)
        return None
    def update_reactions():
        components['reactions'].sync()
        result=components['reactions'].deliver_one()
        stop.wait(1 if result is None else .25)
        return result
    actions=[('manual-merge',check_manual_merges),
             ('progress',update_progress),
             ('recovery',recover)]
    if bots:
        actions.extend([('reactions',update_reactions),
                        ('event',lambda:process_one(components['events'],'event',components['dispatcher'].receive,on_reconcile=notify_event_problem)),
                        ('outbox',lambda:deliver_one(components['events'],'outbox',components['channel'].send,retry_window=3540))])
    if components['discovery_routes']:
        def scan_issues():
            for route in components['discovery_routes']:
                if stop.is_set(): break
                try:
                    components['discovery'].scan(route)
                except Exception as exc:
                    print(f"issue discovery {route['repo']}: {type(exc).__name__}",file=sys.stderr,flush=True)
            stop.wait(components['poll_interval_seconds'])
            return None
        def admit_issue():
            result=components['discovery'].admit_one()
            if result is None: stop.wait(1)
            return result
        actions.extend([('issue-discovery',scan_issues),('issue-admission',admit_issue)])
    def watch_issues():
        for ident in components['watch'].active():
            if stop.is_set(): break
            try: components['watch'].check(ident)
            except Exception as exc:
                print(f'issue watch task {ident}: {type(exc).__name__}',file=sys.stderr,flush=True)
        stop.wait(components['poll_interval_seconds'])
        return None
    actions.append(('issue-watch',watch_issues))
    def wake_dependencies():
        """#199：有限依赖扫描——只重读 dependency_gates 中待唤醒任务的事实；
        唤醒是持久条件更新，外部合并也只唤醒一次。"""
        try:
            components['dependency_watcher'].tick()
        except Exception as exc:
            print(f'dependency wake: {type(exc).__name__}',file=sys.stderr,flush=True)
        stop.wait(15)
        return None
    actions.append(('dependency-wake',wake_dependencies))
    def restore_task_history():
        for ident in components['task_history'].pending():
            if stop.is_set(): break
            try: components['task_history'].recover_one(ident)
            except Exception as exc:
                print(f'task history {ident}: {type(exc).__name__}',file=sys.stderr,flush=True)
        stop.wait(1)
        return None
    if bots:
        actions.append(('task-history',restore_task_history))
        if components['manual_postmerge']:
            actions.append(('manual-postmerge',components['manual_postmerge'].run_one))
    if bots and components['intakes']:
        def promote_intakes():
            for intake in components['intakes'].ready_intakes():
                components['dispatcher'].intake.promote_ready(intake)
            stop.wait(1)
            return None
        def restore_intake_history():
            from pipeline.intake_history import read_history
            for intake in components['intakes'].recovery_pending():
                try:
                    client=components['channel'].clients[(intake['bot'],intake['tenant'])]
                    messages=read_history(client,intake,bot_open_id=bots[intake['bot']]['open_id'])
                    components['intakes'].import_history(intake['id'],messages)
                except Exception as exc:
                    print(f'intake history recovery: {type(exc).__name__}',file=sys.stderr,flush=True)
                    key=hashlib.sha256(f"intake-history-recovery:{intake['id']}:{intake['last_input']}".encode()).hexdigest()[:40]
                    components['events'].queue_message(intake['bot'],intake['tenant'],key,intake['root'],
                        {'text':'正在恢复话题历史；新消息已保留，恢复完成后继续处理。','mention':intake['requester']})
            stop.wait(15)
            return None
        def remind_intakes():
            components['intakes'].queue_reminders()
            stop.wait(15)
            return None
        actions.append(('intake-reminders',remind_intakes))
        actions.append(('intake-history',restore_intake_history))
        actions.append(('intake-promotion',promote_intakes))
    actions.extend((f'spec-{i}',lambda i=i:components['spec_worker'].run_one(f'spec-{i}')) for i in range(components['workers']))
    actions.extend((f'development-{i}',lambda i=i:components['development_worker'].run_one(f'development-{i}'))
                   for i in range(components['workers']))
    threads=[threading.Thread(target=work,args=item,daemon=True) for item in actions]
    for thread in threads: thread.start()
    try:
        while not stop.wait(2):
            now=time.monotonic()
            for name,item in listeners.items():
                process=item['process']
                if process.is_alive():
                    continue
                if not item['retry_at']:
                    components['task_history'].prepare(bot=name,hold=True)
                    item['failures']+=1
                    delay=min(60,2**min(item['failures'],6))
                    item['retry_at']=now+delay
                    print(f"listener {name} exited; retry in {delay}s",file=sys.stderr,flush=True)
                elif now>=item['retry_at']:
                    item['process']=start_listener(name)
                    item['retry_at']=0
    finally:
        stop.set()
        if control_api is not None:
            try: control_api.shutdown()
            except Exception: pass
        for item in listeners.values():
            if item['process'].is_alive(): item['process'].terminate()
        for item in listeners.values(): item['process'].join(timeout=5)



def main():
    parser=argparse.ArgumentParser(description='Issue Pipeline service')
    parser.add_argument('--config',required=True)
    actions=parser.add_mutually_exclusive_group()
    actions.add_argument('--status',action='store_true',help='查看本地任务及待核对状态')
    actions.add_argument('--retry-event',nargs=3,metavar=('BOT','TENANT','EVENT'))
    actions.add_argument('--retry-message',nargs=3,metavar=('BOT','TENANT','MESSAGE'))
    actions.add_argument('--resume-spec',type=int,metavar='TASK')
    actions.add_argument('--resume-job',type=int,metavar='JOB')
    actions.add_argument('--resume-merged',type=int,metavar='TASK')
    actions.add_argument('--resolve-unmerged',type=int,metavar='JOB')
    actions.add_argument('--attach-issue',nargs=2,metavar=('TASK','OWNER/REPO#ISSUE'))
    actions.add_argument('--bind-thread',nargs=3,metavar=('TASK','ROOT','THREAD'))
    actions.add_argument('--retry-discovery',metavar='OWNER/REPO#ISSUE')
    actions.add_argument('--discovery-root',nargs=2,metavar=('OWNER/REPO#ISSUE','ROOT'))
    args=parser.parse_args()
    with Path(args.config).open(encoding='utf-8') as f: config=json.load(f)
    database=Path(config['database'])
    if args.status:
        from pipeline.status import snapshot
        print(json.dumps(snapshot(database),ensure_ascii=False,indent=2))
        return
    if args.retry_event or args.retry_message or args.resume_spec or args.resume_job or args.resume_merged or args.resolve_unmerged or args.attach_issue or args.bind_thread or args.retry_discovery or args.discovery_root:
        if not database.exists(): raise ValueError('state database does not exist')
        if args.retry_event: Store(database).retry_event(*args.retry_event)
        elif args.retry_message: Store(database).retry_uncertain_message(*args.retry_message)
        else:
            from pipeline.core import Store as TaskStore
            tasks=TaskStore(database)
            if args.retry_discovery or args.discovery_root:
                from pipeline.discovery import resolve_unknown
                if args.discovery_root: resolve_unknown(tasks,*args.discovery_root)
                else: resolve_unknown(tasks,args.retry_discovery)
            elif args.resume_spec: tasks.release_spec(args.resume_spec,is_alive)
            elif args.resume_job: tasks.release_job(args.resume_job,is_alive)
            elif args.resolve_unmerged:
                from pipeline.github import GitHub
                with tasks.connection() as db:
                    job=db.execute("SELECT * FROM jobs WHERE id=? AND state='reconcile' AND merge_in_progress=1",(args.resolve_unmerged,)).fetchone()
                if not job: raise ValueError('job is not awaiting merge reconciliation')
                task=tasks.task(job['task_id'])
                if not task or not task['pr']: raise ValueError('PR number is unavailable; inspect execution records first')
                repo=task['issue'].rsplit('#',1)[0]
                if GitHub(config['projects']).is_merged(task['project'],repo,task['pr']):
                    raise ValueError('PR is merged; use --resume-merged after reviewing the result')
                tasks.release_job(args.resolve_unmerged,is_alive,confirmed_unmerged=True)
            elif args.resume_merged:
                import uuid
                from pipeline.github import GitHub
                from pipeline.post_merge import resume_merged
                outcome=resume_merged(tasks,GitHub(config['projects']),config['projects'],args.resume_merged,'operator:'+str(uuid.uuid4()),'operator')
                if outcome!='resumed': raise ValueError(f'cannot resume merged task: {outcome}')
            elif args.bind_thread:
                ident,root,thread=args.bind_thread
                tasks.resolve_binding(int(ident),root,thread)
            else:
                ident,issue=args.attach_issue
                task=tasks.task(int(ident))
                if not task: raise ValueError('unknown task')
                from pipeline.github import GitHub
                GitHub(config['projects']).verify_issue(task['project'],issue)
                tasks.resolve_issue(int(ident),issue)
        print('已更新待核对状态；运行中的服务会继续处理。')
        return
    database.parent.mkdir(parents=True,exist_ok=True)
    with service_lock(str(database)+'.lock'):
        run_service(config)

if __name__=='__main__': main()
