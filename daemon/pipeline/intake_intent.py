"""Interpret completion in context without requiring a fixed phrase."""
import json
from pathlib import Path
import subprocess
from pipeline.intake_context import fresh_checkout,attachment_views
from contextlib import nullcontext
from pipeline.intake_model import parse_result
from pipeline.read_retry import ReadOperationError,run_read


def interpret(config,text,history,run=subprocess.run,active=False,repository=None,attachments=None,role=None,routed_argv=None):
    """``role`` is the explicit intake entry (backend/model/thinking); without
    it the inherited legacy intake path runs exactly as before. ``routed_argv``
    is the non-pi backend argv from role_agent (read-only posture preserved
    there: codex --sandbox read-only, claude --permission-mode plan)."""
    try:
        settings=json.loads(Path(config['config']).read_text(encoding='utf-8'))
        command=[settings.get('agent_cli','pi'),'-p','--mode','json',*(['--no-tools'] if active else ['--tools','read,grep,find,ls']),
                 '--no-session','--no-extensions',
                 '--no-skills','--no-context-files','--no-mcp']
        model=role.get('model') if role else settings.get('spec_model')
        if model: command.extend(['--model',model])
        if routed_argv: command=list(routed_argv)
        mode=('当前需求可能已进入分析或开发；不要承诺已经暂停、完成或实施。' if active else '')
        prompt=(mode+'你只做只读调查，不写文件或操作 GitHub。根据需要读取项目相关代码和用户提供的附件（包括图片）；有 readable_path 时读取提取的正文，read_error 表示无法完整提取。'
                '没读到或无法理解的材料不要声称已理解。代码与既有实现是事实，不是用户已确认的新要求。'
                '判断用户在需求收集对话中的最新发言：仅在明确表示已提供完需求、可以开始分析，'
                '或明确要求直接按现有 Issue 开始时为 complete；明确取消为 cancel；'
                '明确表示还没说完、暂停开始或还有材料要发送为 hold；普通补充信息为 supplement；意思不清为 unclear。'
                '结合上一句助手问题理解简短答复：对“是否已经说完”的肯定答复属于 complete，'
                '对“直接处理还是补充”的明确直接处理答复也属于 complete；不限定固定措辞。'
                '对机器人提出的“沿用已有 Issue 还是新建”的明确选择也属于 complete。'
                '不得从沉默、普通补充或“先这样”推断完成。'
                '当发言是补充时，结合上下文自然回应；存在需要用户判断的关键歧义时，可以简洁追问，'
                '优先一次问一个，不要反复追问或阻断用户继续补充。要求等待时尊重等待。'
                '不要编造事实或声称开始开发，也不要催促用户结束。'
                '仅输出 JSON，格式为 {"intent":"complete|cancel|hold|supplement|unclear","reply":"回应或空字符串"}。\n')
        with (nullcontext(None) if active else fresh_checkout(config,repository)) as repo, attachment_views(attachments) as views:
            if not repo:
                prompt+='\n当前目标仓库尚未确定或不可用，不能声称已调查项目代码。'
            context={'history':history,'message':text,'attachments':views}
            def invoke(args,**kwargs):
                return parse_result(run(args,**kwargs).stdout)
            parsed=run_read(invoke,[*command,prompt+json.dumps(context,ensure_ascii=False)],operation='需求理解模型',attempts=2,
                            capture_output=True,text=True,timeout=120,check=True,cwd=repo)
        value=parsed.get('intent')
        value=value if value in ('complete','cancel','hold','supplement','unclear') else 'unclear'
        reply=parsed.get('reply','')
        return {'intent':value,'reply':reply.strip() if isinstance(reply,str) else ''}
    except ReadOperationError as exc:
        return {'intent':'unclear','reply':f'{exc}。消息已保留，请稍后重试或继续补充。'}
    except (OSError,ValueError,TypeError,KeyError,AttributeError,subprocess.SubprocessError):
        return {'intent':'unclear','reply':''}


def classify(config,text,history,run=subprocess.run):
    return interpret(config,text,history,run=run)['intent']
