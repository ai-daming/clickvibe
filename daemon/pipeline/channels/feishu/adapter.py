"""Normalize raw Feishu message events; no network side effects."""
import json

USER_MESSAGE_TYPES = ('text', 'post', 'image', 'file')


def _mention_open_id(mention):
    ident = mention.get('id')
    if isinstance(ident, dict):
        return ident.get('open_id')
    if mention.get('id_type') == 'open_id':
        return ident
    return None


def _post_text(content, bot_open_id, bot_mention_keys):
    lines = [content.get('title') or '']
    mentioned = False
    for paragraph in content.get('content') or content.get('content_v2') or []:
        parts = []
        for node in paragraph:
            tag = node.get('tag')
            if tag in ('text', 'md', 'code_block'):
                parts.append(node.get('text') or '')
            elif tag == 'a':
                href = node.get('href') or ''
                label = node.get('text') or href
                parts.append(f'[{label}]({href})' if href and href != label else label)
            elif tag == 'at':
                user_id = node.get('user_id')
                if user_id and (user_id == bot_open_id or user_id in bot_mention_keys):
                    mentioned = True
                else:
                    name = node.get('user_name') or user_id
                    if name:
                        parts.append('@' + name.removeprefix('@'))
        lines.append(''.join(parts))
    return '\n'.join(lines).strip(), mentioned


def normalize_event(raw, bot_open_id=None):
    try:
        header, event = raw['header'], raw['event']
        sender, message = event['sender'], event['message']
        kind=message.get('message_type')
        if sender.get('sender_type') != 'user' or kind not in USER_MESSAGE_TYPES:
            return None
        event_id, tenant = header['event_id'], header['tenant_key']
        message_id, chat_id = message['message_id'], message['chat_id']
        sender_id = sender['sender_id']['open_id']
        content=json.loads(message['content'])
        attachment=None
        text=''
        if kind=='text':
            text=content['text']
        elif kind in ('image','file'):
            key=content['image_key' if kind=='image' else 'file_key']
            if not isinstance(key,str) or not key: raise ValueError('empty attachment key')
            attachment={'type':kind,'key':key,'name':content.get('file_name')}
        if not all(isinstance(item, str) and item for item in (event_id, tenant, message_id, chat_id, sender_id)) or (kind=='text' and (not isinstance(text,str) or not text)):
            raise ValueError('empty event field')
    except (KeyError, TypeError, json.JSONDecodeError) as exc:
        raise ValueError('invalid message event') from exc
    mentions = message.get('mentions') or []
    own_mentions = [m for m in mentions if bot_open_id and _mention_open_id(m) == bot_open_id]
    bot_mention_keys = [m['key'] for m in own_mentions if m.get('key')]
    mentioned = bool(own_mentions)
    if kind == 'post':
        if not isinstance(content, dict):
            raise ValueError('invalid Feishu post content')
        text, mentioned_in_body = _post_text(content, bot_open_id, bot_mention_keys)
        if not text:
            return None
        mentioned = mentioned or mentioned_in_body
    else:
        for key in bot_mention_keys:
            text = text.replace(key, '').strip()
    return {'mentioned': mentioned, 'event_id': event_id, 'tenant': tenant, 'message_id': message_id, 'chat': chat_id,
            'sender': sender_id, 'root': message.get('root_id'), 'thread': message.get('thread_id'),
            'text': text, 'mentions': mentions, 'attachment':attachment}
