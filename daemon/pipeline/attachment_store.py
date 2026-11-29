"""Keep user-sent resources in the pipeline state directory."""
import hashlib
from pathlib import Path
from pipeline.channels.feishu.resource import download_resource


def save_attachment(root,channel,intake,message):
    attachment=message['attachment']; ident=hashlib.sha256(message['message_id'].encode()).hexdigest()[:32]
    folder=Path(root)/'attachments'/str(intake['id'])/ident
    name=Path((attachment.get('name') or 'image').replace('\\','/')).name
    if name in ('','.','..'): name='attachment'
    name=name[:200]
    client=channel.clients[(intake['bot'],intake['tenant'])]
    path=download_resource(client.base_url,client.token_provider,message['message_id'],attachment['key'],
                           attachment['type'],folder/name)
    if attachment['type']=='image' and not path.suffix:
        with path.open('rb') as f: head=f.read(12)
        if head.startswith(b'\x89PNG\r\n\x1a\n'): suffix='.png'
        elif head.startswith(b'\xff\xd8\xff'): suffix='.jpg'
        elif head.startswith((b'GIF87a',b'GIF89a')): suffix='.gif'
        elif head.startswith(b'RIFF') and head[8:12]==b'WEBP': suffix='.webp'
        else: raise ValueError('unsupported image format')
        new=path.with_suffix(suffix); path.replace(new); path=new
    return path
