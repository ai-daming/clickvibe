"""Configuration for the optional control API.

Configured through the optional ``control_api`` stanza in the service config::

    "control_api": {
      "node_id": "fusion-node-a",
      "host": "127.0.0.1",
      "port": 7857,
      "token_env": "DAEMON_CONTROL_TOKEN",
      "event_retention": 10000
    }

Omitting the stanza keeps the legacy behaviour: the HTTP service stays disabled.
There is no capacity override: slot capacity follows the scheduler's validated
``workers`` setting. ``port: 0`` is preserved (dynamic port, useful in tests).
"""
import re

NODE_ID_RE = re.compile(r'[A-Za-z0-9][A-Za-z0-9._-]*')
DEFAULT_HOST = '127.0.0.1'


class ControlApiConfig:
    def __init__(self, node_id, host, port, token, event_retention=10000):
        self.node_id = node_id
        self.host = host
        self.port = port
        self.token = token
        self.event_retention = event_retention

    @classmethod
    def from_config(cls, config, environ):
        stanza = config.get('control_api')
        if stanza is None or stanza == {}:
            return None
        if not isinstance(stanza, dict):
            raise ValueError('control_api must be an object')
        node_id = stanza.get('node_id')
        if not isinstance(node_id, str) or not NODE_ID_RE.fullmatch(node_id):
            raise ValueError('control_api.node_id must match [A-Za-z0-9][A-Za-z0-9._-]*')
        host = stanza.get('host') or DEFAULT_HOST
        if not isinstance(host, str) or not host:
            raise ValueError('control_api.host must be a non-empty string')
        port = stanza.get('port')
        if port is None:
            port = 7857
        if type(port) is not int or not 0 <= port <= 65535:
            raise ValueError('control_api.port must be an integer in 0..65535')
        env_name = stanza.get('token_env')
        if not isinstance(env_name, str) or not env_name.strip():
            raise ValueError('control_api.token_env must name an environment variable')
        token = environ.get(env_name)
        if not isinstance(token, str) or not token.strip():
            raise ValueError(f'control API token environment variable {env_name} is missing or blank')
        retention = stanza.get('event_retention')
        if retention is None:
            retention = 10000
        if type(retention) is not int or retention < 1:
            raise ValueError('control_api.event_retention must be a positive integer')
        return cls(node_id=node_id, host=host, port=port, token=token,
                   event_retention=retention)
