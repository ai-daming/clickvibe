"""Verify manually attached originals before releasing Spec."""
import hashlib
from pathlib import Path
from urllib.parse import urlparse
from urllib.request import Request,build_opener,HTTPRedirectHandler


def _allowed(url):
    parsed=urlparse(url); host=(parsed.hostname or '').lower()
    return parsed.scheme=='https' and (host=='github.com' or host.endswith('.githubusercontent.com'))


class _Redirects(HTTPRedirectHandler):
    def redirect_request(self,req,fp,code,msg,headers,newurl):
        if not _allowed(newurl): raise ValueError('attachment redirected outside GitHub')
        redirected=super().redirect_request(req,fp,code,msg,headers,newurl)
        if redirected and urlparse(newurl).hostname!='github.com':
            redirected.remove_header('Authorization')
        return redirected


def read_asset(url,limit,token=None):
    if not _allowed(url): raise ValueError('attachment URL is not on GitHub')
    headers={'User-Agent':'issue-pipeline'}
    if token and urlparse(url).hostname=='github.com': headers['Authorization']='Bearer '+token
    with build_opener(_Redirects()).open(Request(url,headers=headers),timeout=30) as response:
        return response.read(limit+1)


def check_manual(store,ident,get_urls,read=read_asset,sync_notes=None):
    intake=store.get(ident)
    if not intake or intake['state']!='manual_upload': return False
    attachments=store.attachments(ident)
    pending=[item for item in attachments if item['upload_state']=='manual_required']
    urls=get_urls(intake['issue'])
    for item in pending:
        original=Path(item['path']).read_bytes(); digest=hashlib.sha256(original).digest()
        for url in urls:
            try: remote=read(url,len(original))
            except (OSError,ValueError): continue
            if len(remote)==len(original) and hashlib.sha256(remote).digest()==digest:
                store.mark_manual_uploaded(ident,item['message_id'],url)
                break
    if sync_notes: sync_notes(intake)
    return store.complete_manual_upload(ident)
