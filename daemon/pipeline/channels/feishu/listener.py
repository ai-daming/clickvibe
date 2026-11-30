"""Persist SDK message events promptly; processing happens in another worker."""
import json
from pipeline.channels.feishu.adapter import normalize_event


class EventReceiver:
    def __init__(self, store, bots):
        self.store, self.bots = store, bots

    def receive(self, bot, raw):
        cfg = self.bots[bot]
        normalized = normalize_event(raw, cfg['open_id'])
        if normalized is None:
            return False
        if normalized['tenant'] != cfg['tenant']:
            raise ValueError('event tenant does not match configured application')
        return self.store.receive_event(bot, normalized['tenant'], normalized['event_id'], normalized)

    def callback(self, bot, sdk):
        def receive(data):
            # SDK callback must return only after durable persistence.
            raw = json.loads(sdk.JSON.marshal(data))
            self.receive(bot, raw)
        return receive


def run_connection(bot, settings, receiver, sdk, history=None):
    """Run one connection per process: SDK 1.x start() uses a module-global event loop."""
    handler = sdk.EventDispatcherHandler.builder('', '').register_p2_im_message_receive_v1(
        receiver.callback(bot,sdk)).build()
    class ObservedClient(sdk.ws.Client):
        async def _connect(self):
            await super()._connect()
            if history: history.connected(bot)
    client = ObservedClient(settings['app_id'],settings['app_secret'],event_handler=handler,
                           domain=settings['domain'],auto_reconnect=True,log_level=sdk.LogLevel.WARNING)
    if history:
        client.on_reconnecting=lambda:history.prepare(bot=bot,hold=True)
    client.start()


def listener_process(name, settings, database):
    """Importable spawn target for services started with ``python -m pipeline``."""
    import os
    import lark_oapi as sdk
    from pipeline.store import Store
    from pipeline.task_history import TaskHistory
    bot=dict(settings)
    bot['app_secret']=os.environ[bot['app_secret_env']]
    receiver=EventReceiver(Store(database),{name:bot})
    history=TaskHistory(receiver.store,read=None)
    run_connection(name,bot,receiver,sdk,history=history)
