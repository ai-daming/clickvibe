"""Resolve the project checkout for read-only intake investigation."""
import json
from pathlib import Path
from contextlib import contextmanager
import os
import subprocess
import tempfile
import shutil
import zipfile
import xml.etree.ElementTree as ET
from pipeline.credentials import identity_env
from pipeline.read_retry import run_read


def checkout(config, repository=None):
    settings=json.loads(Path(config['config']).read_text(encoding='utf-8'))
    repos=settings.get('repos') or {}
    if not repository:
        allowed=config.get('repositories') or ([config['repo']] if config.get('repo') else [])
        repository=allowed[0] if len(allowed)==1 else None
    match=next((v for k,v in repos.items() if repository and k.casefold()==repository.casefold()),{})
    path=match.get('main_repo_path') or (settings.get('main_repo_path') if not repos else None)
    return str(Path(path).resolve()) if path and Path(path).is_dir() else None


@contextmanager
def fresh_checkout(config, repository=None):
    """Inspect the current remote branch in isolation, never the active checkout."""
    source=checkout(config,repository)
    if not source:
        yield None
        return
    settings=json.loads(Path(config['config']).read_text(encoding='utf-8'))
    repos=settings.get('repos') or {}
    if not repository:
        allowed=config.get('repositories') or ([config['repo']] if config.get('repo') else [])
        repository=allowed[0] if len(allowed)==1 else None
    target=next((v for k,v in repos.items() if repository and k.casefold()==repository.casefold()),{})
    branch=target.get('base_branch') or settings.get('base_branch')
    if not branch: raise ValueError('target branch is unavailable')
    env=identity_env(os.environ,config['gh_config_dir']) if config.get('gh_config_dir') else os.environ.copy()
    env['GIT_TERMINAL_PROMPT']='0'
    remote=subprocess.run(['git','-C',source,'remote','get-url','origin'],env=env,text=True,capture_output=True,timeout=10,check=True).stdout.strip()
    with tempfile.TemporaryDirectory(prefix='issue-intake-checkout-') as tmp:
        dest=str(Path(tmp)/'repo')
        run_read(subprocess.run,['git','-c','http.lowSpeedLimit=1000','-c','http.lowSpeedTime=15',
                        'clone','--quiet','--no-tags','--depth','1','--single-branch',
                        '--reference-if-able',source,'--dissociate','--branch',branch,remote,dest],
                       operation='检出最新代码',before_retry=lambda:shutil.rmtree(dest,ignore_errors=True),
                       env=env,text=True,capture_output=True,timeout=60,check=True)
        yield dest


@contextmanager
def attachment_views(attachments):
    """Expose readable views of documents while retaining their original paths."""
    with tempfile.TemporaryDirectory(prefix='issue-intake-attachments-') as tmp:
        views=[]
        for index,item in enumerate(attachments or []):
            view={'name':item['name'],'path':item.get('path')}
            path=Path(item['path']) if item.get('path') else None
            if path and path.suffix.lower() in ('.pdf','.docx'):
                text_path=Path(tmp)/f'{index}.txt'
                try:
                    if path.suffix.lower()=='.pdf':
                        subprocess.run(['pdftotext','-layout',str(path),str(text_path)],capture_output=True,timeout=20,check=True)
                    else:
                        with zipfile.ZipFile(path) as doc:
                            root=ET.fromstring(doc.read('word/document.xml'))
                        ns={'w':'http://schemas.openxmlformats.org/wordprocessingml/2006/main'}
                        paragraphs=[''.join(n.text or '' for n in p.findall('.//w:t',ns)) for p in root.findall('.//w:p',ns)]
                        text_path.write_text('\n'.join(paragraphs),encoding='utf-8')
                    if text_path.stat().st_size:
                        view['readable_path']=str(text_path)
                    else:
                        view['read_error']='未提取到文字；可能需要识别图片或扫描件'
                except (OSError,ValueError,KeyError,zipfile.BadZipFile,ET.ParseError,subprocess.SubprocessError):
                    view['read_error']='文档文本提取失败，需说明无法读取'
            views.append(view)
        yield views
