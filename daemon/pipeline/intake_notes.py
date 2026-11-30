"""Publish additional intake messages without blindly repeating comments."""


def sync_manual_notes(store,intake,github):
    for item in store.messages(intake['id']):
        state=item['publication_state']
        if state=='sent': continue
        if state!='pending' or not store.claim_note(intake['id'],item['message_id']):
            raise RuntimeError('intake comment requires reconciliation')
        try:
            github.append_note(intake['issue'],item['text'],item['sender'],intake['project'])
            store.finish_note(intake['id'],item['message_id'],'sent')
        except Exception:
            store.finish_note(intake['id'],item['message_id'],'unknown')
            raise
