"""Route incoming messages; Spec and development are claimed by workers."""


class Orchestrator:
    def __init__(self, dispatcher):
        self.dispatcher=dispatcher

    def receive(self, bot, message):
        return self.dispatcher.receive(bot,message)
