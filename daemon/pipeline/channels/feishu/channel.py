"""Map a generic conversation reply to a specific Feishu bot and tenant."""
from hashlib import sha256


def _delivery_key(value):
    return sha256(str(value).encode('utf-8')).hexdigest()[:40]


class FeishuChannel:
    def __init__(self, clients, outbox=None):
        self.clients, self.outbox = clients, outbox

    def send_root(self, bot, tenant, chat, text, request_id):
        return self.clients[(bot,tenant)].send_group(chat,text,_delivery_key('discovery:'+request_id))

    def create_thread(self, bot, tenant, message, text, request_id):
        result = self.clients[(bot,tenant)].reply(message,text,_delivery_key('bind:'+request_id))
        thread = result.get('thread_id')
        if not thread:
            raise RuntimeError('thread id was not returned; binding requires reconciliation')
        return result.get('root_id') or message, thread

    def reply(self, binding, text, key):
        if not binding.get('root'):
            raise ValueError('conversation has no reply anchor')
        bot,tenant=binding['bot'],binding['tenant']
        if self.outbox:
            return self.outbox.queue_message(bot,tenant,_delivery_key(key),binding['root'],
                                             {'text':text,'mention':binding.get('requester')})
        return self.clients[(bot,tenant)].reply(binding['root'],text,_delivery_key(key))

    def send(self, bot, tenant, root, payload, key):
        result=self.clients[(bot,tenant)].reply(root,payload['text'],key,mention=payload.get('mention'),markdown=True)
        return result['message_id']

    def update(self, bot, tenant, message_id, text):
        return self.clients[(bot,tenant)].update(message_id,text)

    def add_reaction(self,bot,tenant,message,emoji):
        return self.clients[(bot,tenant)].add_reaction(message,emoji)

    def remove_reaction(self,bot,tenant,message,reaction_id):
        return self.clients[(bot,tenant)].remove_reaction(message,reaction_id)
