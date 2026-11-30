"""Deliver queued messages; retry network uncertainty within channel deduplication."""
import time
from urllib.error import URLError


def deliver_one(store, worker, send, clock=time.time, retry_window=0):
    now=clock()
    message=store.claim_message(worker,now=now)
    if message is None: return None
    try:
        remote=send(message['app'],message['tenant'],message['root'],message['payload'],message['id'])
        if not remote: raise ValueError('missing remote message id')
        state='sent'
    except (TimeoutError,ConnectionError,URLError,OSError):
        if retry_window and now-message['first_attempt'] < retry_window:
            delay=min(60,5*2**min(message['attempts']-1,4))
            store.retry_message(message['app'],message['tenant'],message['id'],worker,now+delay)
            return 'retry'
        remote=None; state='reconcile'
    except Exception:
        remote=None; state='reconcile'
    store.finish_message(message['app'],message['tenant'],message['id'],worker,state,remote)
    return state
