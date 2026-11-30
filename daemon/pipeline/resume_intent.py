"""Recognize the two explicit commands for resuming an interrupted task."""


def wants_resume(config, text):
    return text in ('恢复','继续')
