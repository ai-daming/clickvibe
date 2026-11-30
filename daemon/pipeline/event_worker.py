"""Process persisted channel events, retaining uncertain effects for inspection."""
from pipeline.dispatch import BindingInProgress
import time


def process_one(store, worker, dispatch, on_reconcile=None, clock=time.time):
    event = store.claim_event(worker,now=clock())
    if event is None:
        return None
    error_type=None
    try:
        dispatch(event['app'],event['payload'])
        result='done'
    except BindingInProgress:
        result='retry'
    except Exception as exc:
        error_type=type(exc).__name__
        result='reconcile'
    store.finish_event(event['app'],event['tenant'],event['event_id'],worker,'pending' if result=='retry' else result,
                       error_type=error_type,next_attempt=clock()+1 if result=='retry' else 0)
    if result=='reconcile' and on_reconcile:
        on_reconcile(event)
    return result
