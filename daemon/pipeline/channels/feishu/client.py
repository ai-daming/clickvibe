"""Feishu message replies, using the platform's thread reply operation."""
import json
from urllib.parse import quote
from urllib.request import Request, urlopen
from urllib.error import HTTPError
from pipeline.errors import MessageEditLimit


class DeliveryError(Exception):
    pass


def _content(text,markdown):
    return {'zh_cn':{'content':[[{'tag':'md','text':text}]]}} if markdown else {'text':text}


def post_json(url, headers, body):
    request = Request(url, data=json.dumps(body, ensure_ascii=False).encode('utf-8'),
                      headers=headers, method='POST')
    with urlopen(request, timeout=15) as response:
        return json.load(response)


def put_json(url, headers, body):
    request = Request(url, data=json.dumps(body, ensure_ascii=False).encode('utf-8'),
                      headers=headers, method='PUT')
    with urlopen(request, timeout=15) as response:
        return json.load(response)


def delete_json(url, headers):
    request=Request(url,headers=headers,method='DELETE')
    with urlopen(request,timeout=15) as response:
        return json.load(response)


class FeishuClient:
    def __init__(self, base_url, token_provider, post=post_json, put=put_json, delete=delete_json):
        self.base_url = base_url.rstrip('/')
        self.token_provider = token_provider
        self.post = post
        self.put = put
        self.delete = delete

    def send_group(self, chat, text, delivery_id):
        if not chat or not delivery_id or len(delivery_id)>50:
            raise ValueError('group message requires chat and delivery id')
        url=f'{self.base_url}/open-apis/im/v1/messages?receive_id_type=chat_id'
        headers={'Authorization':'Bearer '+self.token_provider(),'Content-Type':'application/json; charset=utf-8'}
        body={'receive_id':chat,'msg_type':'text','content':json.dumps({'text':text},ensure_ascii=False),'uuid':delivery_id}
        result=self.post(url,headers,body)
        if result.get('code') is None:
            raise RuntimeError('Feishu send response lacks status; outcome unknown')
        if result.get('code')!=0:
            raise DeliveryError(f"Feishu send failed: {result.get('code','unknown')}")
        if not result.get('data',{}).get('message_id'):
            raise RuntimeError('Feishu send response lacks message id; outcome unknown')
        return result['data']['message_id']

    def add_reaction(self, message_id, emoji):
        url=f'{self.base_url}/open-apis/im/v1/messages/{quote(message_id,safe="")}/reactions'
        headers={'Authorization':'Bearer '+self.token_provider(),'Content-Type':'application/json; charset=utf-8'}
        result=self.post(url,headers,{'reaction_type':{'emoji_type':emoji}})
        reaction_id=result.get('data',{}).get('reaction_id')
        if result.get('code')!=0 or not reaction_id:
            raise DeliveryError(f"Feishu reaction failed: {result.get('code','unknown')}")
        return reaction_id

    def remove_reaction(self, message_id, reaction_id):
        url=f'{self.base_url}/open-apis/im/v1/messages/{quote(message_id,safe="")}/reactions/{quote(reaction_id,safe="")}'
        result=self.delete(url,{'Authorization':'Bearer '+self.token_provider()})
        if result.get('code')!=0:
            raise DeliveryError(f"Feishu reaction removal failed: {result.get('code','unknown')}")

    def update(self, message_id, text):
        url=f'{self.base_url}/open-apis/im/v1/messages/{quote(message_id,safe="")}'
        headers={'Authorization':'Bearer '+self.token_provider(),'Content-Type':'application/json; charset=utf-8'}
        try:
            result=self.put(url,headers,{'msg_type':'post','content':json.dumps(_content(text,True),ensure_ascii=False)})
        except HTTPError as exc:
            try: code=json.loads(exc.read()).get('code')
            except (ValueError,AttributeError): code=None
            if code==230072:
                exc.close()
                raise MessageEditLimit() from exc
            raise
        if result.get('code')==230072: raise MessageEditLimit()
        if result.get('code') != 0:
            raise DeliveryError(f"Feishu update failed: {result.get('code','unknown')}")

    def reply(self, root, text, delivery_id, mention=None, markdown=False):
        if not root or not delivery_id or len(delivery_id)>50:
            raise ValueError('reply requires root message and delivery id (max 50 chars)')
        url = f'{self.base_url}/open-apis/im/v1/messages/{quote(root, safe="")}/reply'
        headers = {'Authorization': 'Bearer '+self.token_provider(), 'Content-Type': 'application/json; charset=utf-8'}
        if mention:
            from xml.sax.saxutils import quoteattr
            text = f'<at user_id={quoteattr(mention)}>需求提出人</at> {text}'
        body = {'msg_type':'post' if markdown else 'text','content':json.dumps(_content(text,markdown),ensure_ascii=False),
                'reply_in_thread':True,'uuid':delivery_id}
        result = self.post(url,headers,body)
        if result.get('code') is None:
            raise RuntimeError('Feishu reply response lacks status; outcome unknown')
        if result.get('code') != 0:
            raise DeliveryError(f"Feishu reply failed: {result.get('code', 'unknown')}")
        if not result.get('data',{}).get('message_id'):
            raise RuntimeError('Feishu reply response lacks message id; outcome unknown')
        return result['data']

class TokenProvider:
    def __init__(self, base_url, app_id, secret, post=post_json, clock=None):
        import time
        import threading
        self.base_url, self.app_id, self.secret = base_url.rstrip('/'), app_id, secret
        self.post, self.clock = post, clock or time.time
        self.token, self.expires = None, 0
        self.lock = threading.Lock()

    def __call__(self):
        with self.lock:
            now = self.clock()
            if self.token and now < self.expires:
                return self.token
            response = self.post(self.base_url+'/open-apis/auth/v3/tenant_access_token/internal',
                                 {'Content-Type':'application/json; charset=utf-8'},
                                 {'app_id':self.app_id,'app_secret':self.secret})
            token, lifetime = response.get('tenant_access_token'), response.get('expire')
            if response.get('code') != 0 or not token or not isinstance(lifetime,int) or lifetime <= 0:
                raise DeliveryError(f"Feishu token failed: {response.get('code', 'unknown')}")
            self.token, self.expires = token, now + max(1, lifetime - 30)
            return token
