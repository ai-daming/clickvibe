"""Download a user-sent message resource without mistaking partial files for success."""
import os
import tempfile
from pathlib import Path
from urllib.parse import quote, urlencode
from urllib.request import Request, urlopen


def download_resource(base_url,token_provider,message_id,key,kind,destination,open_url=urlopen):
    if kind not in ('image','file'): raise ValueError('unsupported resource type')
    url=(base_url.rstrip('/')+'/open-apis/im/v1/messages/'+quote(message_id,safe='')+'/resources/'
         +quote(key,safe='')+'?'+urlencode({'type':kind}))
    request=Request(url,headers={'Authorization':'Bearer '+token_provider()})
    destination=Path(destination); destination.parent.mkdir(parents=True,exist_ok=True)
    fd,tmp=tempfile.mkstemp(dir=destination.parent,prefix='.resource-')
    try:
        with os.fdopen(fd,'wb') as output, open_url(request,timeout=30) as response:
            content_type=response.headers.get('Content-Type','') if getattr(response,'headers',None) else ''
            if 'application/json' in content_type:
                raise ValueError('resource endpoint returned JSON instead of file data')
            while True:
                chunk=response.read(1024*1024)
                if not chunk: break
                output.write(chunk)
        os.replace(tmp,destination)
    finally:
        if os.path.exists(tmp): os.unlink(tmp)
    return destination
