"""Interpret a repository clarification using the configured Spec model."""
import json
import subprocess
from pathlib import Path


def select_repository(config, original, answer, run=subprocess.run):
    repos=config.get('repositories') or ([config['repo']] if config.get('repo') else [])
    direct=[r for r in repos if r.casefold() in answer.casefold()]
    if len(direct)==1:
        return direct[0]
    try:
        settings=json.loads(Path(config['config']).read_text(encoding='utf-8'))
        command=[settings.get('agent_cli','pi'),'-p','--no-tools','--no-session','--no-extensions',
                 '--no-skills','--no-context-files']
        if settings.get('spec_model'):
            command.extend(['--model',settings['spec_model']])
        prompt=('根据需求、回答和候选仓库，判断用户指的是哪个仓库；不要猜测。'
                '只输出 JSON 对象 {"repository":"owner/name"}，不确定时值为 null。\n'
                +json.dumps({'repositories':repos,'request':original,'answer':answer},ensure_ascii=False))
        result=run([*command,prompt],text=True,capture_output=True,timeout=60,check=True)
        value=json.loads(result.stdout.strip()).get('repository')
        return next((r for r in repos if isinstance(value,str) and r.casefold()==value.casefold()),None)
    except (OSError,ValueError,KeyError,TypeError,subprocess.SubprocessError):
        return None
