"""Compose the channel-neutral workflow and per-bot Feishu adapters."""
from pathlib import Path
from pipeline.config import validate
from pipeline.store import Store as MessageStore
from pipeline.core import Store as TaskStore, Pipeline
from pipeline.github import GitHub
from pipeline.runner import PipelineRunner
from pipeline.role_router import RoleRouter, repo_project_map
from pipeline.dispatch import Dispatcher
from pipeline.spec_worker import SpecWorker
from pipeline.development import DevelopmentWorker
from pipeline.channels.feishu.channel import FeishuChannel
from pipeline.channels.feishu.client import FeishuClient,TokenProvider
from pipeline.channels.feishu.listener import EventReceiver
from pipeline.repository_selection import select_repository
from pipeline.progress import ProgressReporter
from pipeline.process_identity import is_alive
from pipeline.resume_intent import wants_resume
from pipeline.reactions import ReactionManager
from pipeline.intake import IntakeStore
from pipeline.intake_flow import IntakeFlow
from pipeline.intake_intent import interpret
from pipeline.intake_promotion import promote
from pipeline.intake_summary import summarize,SummaryError
from pipeline.github import GitHubError
from pipeline.attachment_store import save_attachment
from pipeline.github_assets import AttachmentPublisher
from pipeline.attachment_followup import AttachmentFollowup
from pipeline.manual_attachments import check_manual,read_asset
from pipeline.intake_notes import sync_manual_notes
from pipeline.discovery import Discovery
from pipeline.dsh_outcomes import DshOutcomes
from pipeline.issue_watch import IssueWatch
from pipeline.parent_link import ParentLink
from pipeline.sub_issues import SubIssueBatches
from pipeline.issue_dependencies import DependencyWatcher
from pipeline.task_history import TaskHistory
from pipeline.intake_history import read_history
from pipeline.post_merge import resume_merged
from pipeline.manual_postmerge import ManualPostMergeResume
from pipeline.stats import StatsRecorder

ROOT=Path(__file__).resolve().parent.parent


def build_components(configuration, environ):
    config=validate(configuration)
    secrets={}
    for name,bot in config['bots'].items():
        env=bot.get('app_secret_env')
        if not env or not environ.get(env):
            raise ValueError(f'app secret environment variable missing for bot {name}')
        for field in ('app_id','open_id','domain'):
            if not bot.get(field): raise ValueError(f'bot {name} missing {field}')
        secrets[name]=environ[env]
    database=config['database']
    roles=RoleRouter(database,config,poll_interval_seconds=config['poll_interval_seconds'],workers=config['workers'])
    _repo_project=repo_project_map(config)
    roles.set_repos(list(dict.fromkeys(
        _repo for _cfg in config['projects'].values()
        for _repo in (_cfg.get('repositories') or ([_cfg['repo']] if _cfg.get('repo') else [])))),
        _repo_project)
    outbox=MessageStore(database); tasks=TaskStore(database)
    clients={}
    for name,bot in config['bots'].items():
        token=TokenProvider(bot['domain'],bot['app_id'],secrets[name])
        clients[(name,bot['tenant'])]=FeishuClient(bot['domain'],token)
    channel=FeishuChannel(clients,outbox)
    github=GitHub(config['projects'])
    stats_recorder=StatsRecorder(tasks)
    stats_recorder.observe_capacity(config['workers'])
    runner=PipelineRunner(ROOT/'skills/issue-pr-pipeline/run.sh',config['projects'],github._verify,register_process=tasks.register_process,register_spec_process=tasks.register_spec_process,state_dir=Path(database).parent,roles=roles,stats=stats_recorder,wave_engine=True)
    dsh=DshOutcomes(tasks)
    pipeline=Pipeline(tasks,github,channel,dsh=dsh)
    intake_store=IntakeStore(database)
    publisher=AttachmentPublisher(intake_store,github.repository_id,config['projects'])
    def resolve_intake_repository(intake,history):
        cfg=config['projects'][intake['project']]
        repos=cfg.get('repositories') or ([cfg['repo']] if cfg.get('repo') else [])
        if len(repos)==1: return repos[0]
        return select_repository(cfg,intake['request_text'],'\n'.join(item['text'] for item in history))
    def verify_manual_intake(intake):
        project=intake['project']; token=github.attachment_token(project)
        return check_manual(intake_store,intake['id'],lambda issue:github.attachment_urls(project,issue),
                            lambda url,limit:read_asset(url,limit,token),
                            sync_notes=lambda item:sync_manual_notes(intake_store,item,github))
    def intake_role(repository, readonly=True):
        """Explicit intake entry + routed argv at call time (hot next call).
        None keeps the inherited legacy intake path exactly."""
        if not repository: return None,None
        entry=roles.intake_entry(repository)
        if entry is None: return None,None
        return entry,roles.routed_command(entry,readonly=readonly)
    def summarize_intake(item,records,attachments):
        try:
            issues=github.issue_context(item['project'],item['repository'])
        except GitHubError as exc:
            raise SummaryError(f'检查已有 Issue 时{exc}') from exc
        except (ValueError,TypeError) as exc:
            raise SummaryError('查询 GitHub Issue 失败：返回数据格式无效') from exc
        entry,routed=intake_role(item.get('repository'))
        return summarize(config['projects'][item['project']],item,records,attachments,existing_issues=issues,
                         role=entry,routed_argv=routed)
    intake_flow=IntakeFlow(intake_store,channel,
        lambda intake,text,history:(lambda entry,routed: interpret(config['projects'][intake['project']],text,
                                            [{'sender':'requester','text':intake['request_text']},*history],
                                            repository=intake.get('repository'),attachments=intake_store.attachments(intake['id']),
                                            role=entry,routed_argv=routed))(*intake_role(intake.get('repository'))),
        lambda intake,history:promote(intake,intake_store,pipeline,publisher,
            summarize=summarize_intake),
        save_resource=lambda intake,message:save_attachment(Path(database).parent,channel,intake,message),
        resolve_repository=resolve_intake_repository,
        check_manual=verify_manual_intake)
    attachment_followup=AttachmentFollowup(intake_store,pipeline,
        lambda intake,message:save_attachment(Path(database).parent,channel,intake,message),publisher)
    watch=IssueWatch(tasks,github,config['projects'])
    # #199：原生 Sub-Issues 批量/树与依赖唤醒组件（复用同一 GitHub 客户端）。
    parent_link=ParentLink(github)
    sub_issues=SubIssueBatches(tasks,github,parent_link=parent_link,watch=watch)
    dependency_watcher=DependencyWatcher(tasks,github,config['projects'])
    history=TaskHistory(tasks,lambda task:read_history(channel.clients[(task['bot'],task['tenant'])],task,
                                                     bot_open_id=config['bots'][task['bot']]['open_id']))
    discovery=Discovery(tasks,github,channel,config['discovery_routes'],watch=watch,
                        auto_enabled=roles.auto_discovery_enabled)
    return {'workers':config['workers'],'events':outbox,'tasks':tasks,'channel':channel,'pipeline':pipeline,
            'roles':roles,'github':github,'runner':runner,
            'dsh_outcomes':dsh,
            'discovery':discovery,'watch':watch,'task_history':history,'discovery_routes':config['discovery_routes'],'poll_interval_seconds':config['poll_interval_seconds'],
            'parent_link':parent_link,'sub_issues':sub_issues,'dependency_watcher':dependency_watcher,
            'receiver':EventReceiver(outbox,config['bots']),
            'dispatcher':Dispatcher(config,pipeline,channel,select_repository=select_repository,resume_intent=wants_resume,intake=intake_flow,attachment_followup=attachment_followup,
                acknowledge_reply=lambda project,text:interpret(config['projects'][project],text,[],active=True)['reply'],
                resume_merged=lambda task,message:resume_merged(tasks,github,config['projects'],task['id'],message['message_id'],message['sender']),
                allow_new_intake=config.get('enable_intake',True)),
            'intakes':intake_store,
            'manual_postmerge':ManualPostMergeResume(tasks,intake_store,github,config['projects'],channel) if intake_store else None,
            'progress':ProgressReporter(tasks,outbox,channel,is_alive),
            'reactions':ReactionManager(tasks,outbox,channel),
            'spec_worker':SpecWorker(tasks,pipeline,runner,config['workers'],watch=watch,repo_cap=roles.slot_caps),
            'development_worker':DevelopmentWorker(tasks,outbox,runner,ROOT/'bin/merge-guard',github.is_merged,config['workers'],details=github.pr_details,watch=watch,repo_cap=roles.slot_caps)}
