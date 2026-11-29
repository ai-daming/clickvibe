"""Upload original bytes to GitHub's user-attachment endpoint."""
import json
import mimetypes
import os
from pathlib import Path
import subprocess
import re
from urllib.parse import urlencode,urlparse
from pipeline.credentials import identity_env


def upload_asset(repository_id,path,name,gh_config_dir,run=subprocess.run):
    if not str(repository_id).isdigit(): raise ValueError('invalid repository id')
    path=Path(path)
    content_type=mimetypes.guess_type(name)[0] or 'application/octet-stream'
    params=urlencode({'name':Path(name).name,'content_type':content_type,'repository_id':str(repository_id)})
    url='https://uploads.github.com/user-attachments/assets?'+params
    command=['gh','api',url,'--hostname','github.com','--method','POST',
             '--header','Content-Type: application/octet-stream','--header','Accept: application/vnd.github+json',
             '--input',str(path)]
    result=run(command,env=identity_env(os.environ,gh_config_dir),capture_output=True,text=True,check=True,timeout=120)
    asset=json.loads(result.stdout).get('url')
    parsed=urlparse(asset if isinstance(asset,str) else '')
    if parsed.scheme!='https' or parsed.hostname not in ('github.com','user-images.githubusercontent.com','private-user-images.githubusercontent.com'):
        raise ValueError('GitHub returned no valid attachment URL')
    return asset


class AttachmentPublisher:
    def __init__(self,store,repository_id,projects,upload=upload_asset):
        self.store,self.repository_id,self.projects,self.upload=store,repository_id,projects,upload

    def __call__(self,intake,attachments):
        if not attachments: return {'published':[],'manual':[]}
        project=intake['project']; cfg=self.projects[project]
        repo=intake.get('repository') or (intake['issue'].rsplit('#',1)[0] if intake.get('issue') else None)
        repo=repo or cfg.get('default_repository') or cfg.get('repo')
        if not repo: raise ValueError('repository must be resolved before attachment upload')
        repository_id=self.repository_id(project,repo)
        published=[]; manual=[]
        for item in attachments:
            if item['upload_state']=='manual_required':
                manual.append(item); continue
            if item['upload_state']=='pending' and Path(item['name']).suffix.lower() not in ('.png','.jpg','.jpeg','.gif','.webp'):
                self.store.require_manual_upload(intake['id'],item['message_id'])
                manual.append(item); continue
            if item['upload_state']=='uploaded': url=item['asset_url']
            else:
                if not self.store.claim_upload(intake['id'],item['message_id']):
                    raise RuntimeError('attachment upload requires reconciliation')
                try:
                    url=self.upload(repository_id,item['path'],item['name'],cfg['gh_config_dir'])
                    if not self.store.finish_upload(intake['id'],item['message_id'],url):
                        raise RuntimeError('attachment upload state changed')
                except subprocess.CalledProcessError as exc:
                    if re.search(r'HTTP (?:400|403|404|413|415|422)\b',str(exc.stderr or '')):
                        self.store.require_manual_upload(intake['id'],item['message_id'])
                        manual.append(item)
                        continue
                    self.store.unknown_upload(intake['id'],item['message_id'])
                    raise
                except Exception:
                    self.store.unknown_upload(intake['id'],item['message_id'])
                    raise
            published.append({'name':item['name'],'sender':item['sender'],'url':url})
        return {'published':published,'manual':manual}
