"""Extract the final agent answer from pi's structured event stream."""
import json
import subprocess


class ModelProviderError(subprocess.SubprocessError):
    def __init__(self,message):
        self.stderr=message or ''
        super().__init__('model provider returned an error')


def parse_result(output):
    text=output.strip()
    try:
        data=json.loads(text)
        if isinstance(data,dict) and 'type' not in data:
            return data
    except ValueError:
        pass
    final=None
    for line in text.splitlines():
        try: event=json.loads(line)
        except ValueError: continue
        if event.get('type')=='message_end' and event.get('message',{}).get('role')=='assistant':
            message=event['message']
            if message.get('stopReason')=='error':
                raise ModelProviderError(message.get('errorMessage',''))
            blocks=event['message'].get('content') or []
            values=[b.get('text','') for b in blocks if b.get('type')=='text']
            if values: final='\n'.join(values).strip()
    if final is None: raise ValueError('model output has no final answer')
    if final.startswith('```'):
        lines=final.splitlines()
        if len(lines)>=3 and lines[-1].strip()=='```': final='\n'.join(lines[1:-1]).strip()
    value=json.loads(final)
    if not isinstance(value,dict): raise ValueError('model result must be an object')
    return value
