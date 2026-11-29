"""Prepare a readable issue from a completed discussion without publishing it."""
import json
from pathlib import Path
import subprocess
import logging
from pipeline.intake_context import fresh_checkout,attachment_views
from pipeline.intake_model import parse_result
from pipeline.read_retry import ReadOperationError,run_read


class SummaryError(Exception):
    pass


class SummaryQuestion(Exception):
    pass


def summarize(config, intake, records, attachments, run=subprocess.run, existing_issues=None, role=None, routed_argv=None):
    stage='读取项目配置'
    try:
        settings=json.loads(Path(config['config']).read_text(encoding='utf-8'))
        command=[settings.get('agent_cli','pi'),'-p','--mode','json','--tools','read,grep,find,ls','--no-session','--no-extensions',
                 '--no-skills','--no-context-files','--no-mcp']
        model=role.get('model') if role else settings.get('spec_model')
        if model: command.extend(['--model',model])
        if routed_argv: command=list(routed_argv)
        conversation=[]
        if intake.get('initial_reply'):
            conversation.append({'sender':'assistant','text':intake['initial_reply']})
        for item in records:
            conversation.append({'sender':item['sender'],'text':item['text']})
            if item.get('assistant_reply'):
                conversation.append({'sender':'assistant','text':item['assistant_reply']})
        skill=Path(__file__).resolve().parent.parent/'skills/gh-issue/SKILL.md'
        prompt=('你只做只读调查与草拟，禁止执行写入。请阅读 '+str(skill)+' 中创建 Issue 的规则；'
                '检查目标仓库的 AGENTS.md、Issue 模板和约定（不存在则按 skill 的最小语义），'
                '结合已有 Issue 列表和相关代码判断是否可能重复，并在正文记录相关线索与不确定性；'
                '如果发现确有同一目标的既有 Issue 且讨论中尚未决定新建还是沿用，返回 question 向用户询问；'
                '若用户已经知道并明确要求新建，不重复询问。'
                '若用户明确选择沿用某个已有 Issue，返回 existing_issue，值为 owner/repo#编号。'
                '读取与需求相关的附件，包括图片；有 readable_path 时读取提取的正文，read_error 表示无法完整提取。不要凭文件名猜测。若附件不能读取或理解，明确指出。'
                '把需求讨论整理为 GitHub Issue 的标题和正文。区分提出的问题、已确认目标、'
                '可核验的验收要求、待确认或待调查事项及直接依赖；对未确认内容保留未知，不要杜撰事实、方案或用户决定。'
                '用户直接明确提出的要求属于已知要求，不要因为没有额外确认而降级为待确认；'
                '但用户明确表示不确定的观察须保留不确定性。只把真正未决定的细节列为待确认。'
                '正文面向需求提出人，简洁表达问题、目标和可验证行为；不要写完整实施方案、技术设计或测试清单，'
                '也不要把图片上没有明确表达的意图当成事实。代码只作必要的现状证据，技术细节留给后续 Spec。'
                '验收要求只能来自用户明确要求或可直接推导的结果，不要自行规定内容更新方式、权限或未确认的操作；'
                '未知的事项写为待确认。引用 Issue 清单时不能把最大的编号当作数量，也不要声称做过未做的检查。'
                '讨论只是初步需求，后续 Spec 会继续查证和提问。只引用实际读到的内容，不得假装完成调查。'
                '原始对话和附件由程序另行保留，不要重复输出。仅返回 JSON 对象：可以建单时 title、body 为非空字符串，body 为 Markdown；'
                '确需先问时 question 是问题文本，选择沿用时返回 existing_issue；这两种情况下 title、body 可省略。\n')
        stage='检出最新代码和读取附件'
        with fresh_checkout(config,intake.get('repository')) as repo, attachment_views(attachments) as views:
            if intake.get('repository') and not repo:
                raise ValueError('repository checkout is unavailable')
            context={'initial':intake['request_text'],'conversation':conversation,'existing_issues':existing_issues,'attachments':views}
            stage='调用需求整理模型'
            def invoke(args,**kwargs):
                nonlocal stage
                result=run(args,**kwargs)
                stage='解析需求整理模型结果'
                return parse_result(result.stdout)
            data=run_read(invoke,[*command,prompt+json.dumps(context,ensure_ascii=False)],operation=stage,attempts=2,
                          capture_output=True,text=True,timeout=120,check=True,cwd=repo)
        if isinstance(data.get('question'),str) and data['question'].strip():
            raise SummaryQuestion(data['question'].strip())
        if isinstance(data.get('existing_issue'),str) and data['existing_issue'].strip():
            return {'existing_issue':data['existing_issue'].strip()}
        title=data['title'].strip(); body=data['body'].strip()
        if not title or not body or '\n' in title: raise ValueError('empty or invalid summary')
        return {'title':title[:120],'body':body}
    except ReadOperationError as exc:
        raise SummaryError(str(exc)) from exc
    except (OSError,ValueError,TypeError,KeyError,AttributeError,subprocess.SubprocessError) as exc:
        logging.warning('%s失败: error=%s',stage,type(exc).__name__)
        reason='模型返回格式无效或缺少必要内容' if stage=='解析需求整理模型结果' else f'{type(exc).__name__}，请查看服务诊断记录'
        raise SummaryError(f'{stage}失败：{reason}') from exc
