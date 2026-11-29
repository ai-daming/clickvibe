"""Restore missed thread messages before processing newer intake events."""
import hashlib
import json
from urllib.parse import urlencode
from urllib.request import Request,urlopen
from pipeline.channels.feishu.adapter import USER_MESSAGE_TYPES, normalize_event


def read_history(client,intake,open_url=urlopen,*,bot_open_id=None):
    result=[]; page=None; seen_pages=set()
    while True:
        params={'container_id_type':'thread','container_id':intake['thread'],'page_size':50,'sort_type':'ByCreateTimeAsc'}
        if page: params['page_token']=page
        request=Request(client.base_url+'/open-apis/im/v1/messages?'+urlencode(params),
                        headers={'Authorization':'Bearer '+client.token_provider()})
        with open_url(request,timeout=15) as response: data=json.load(response)
        if data.get('code')!=0: raise ValueError('Feishu history request failed')
        body=data.get('data',{})
        for msg in body.get('items',[]):
            if msg.get('deleted') or msg.get('message_id')==intake['request_message']: continue
            sender=msg.get('sender') or {}
            if sender.get('sender_type')!='user' or msg.get('msg_type') not in USER_MESSAGE_TYPES: continue
            message_id=msg['message_id']
            event_id='history:'+hashlib.sha256(message_id.encode()).hexdigest()
            raw={'header':{'event_id':event_id,'tenant_key':intake['tenant']},
                 'event':{'sender':{'sender_type':'user','sender_id':{'open_id':sender['id']}},
                          'message':{'message_id':message_id,'chat_id':intake['chat'],
                                     'root_id':intake['root'],'thread_id':intake['thread'],
                                     'message_type':msg['msg_type'],'content':msg['body']['content'],
                                     'mentions':msg.get('mentions') or []}}}
            normalized=normalize_event(raw,bot_open_id)
            if normalized: result.append(normalized)
        if not body.get('has_more'): break
        page=body.get('page_token')
        if not page or page in seen_pages: raise ValueError('incomplete Feishu history pagination')
        seen_pages.add(page)
    return result
