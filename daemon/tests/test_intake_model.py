import json
import unittest
from pipeline.intake_model import parse_result


class IntakeModelTest(unittest.TestCase):
    def test_final_answer_follows_tool_call_and_intermediate_text(self):
        events=[{'type':'message_end','message':{'role':'assistant','content':[{'type':'text','text':'我先查看代码'},
                    {'type':'toolCall','id':'t','name':'read'}]}},
                {'type':'message_end','message':{'role':'toolResult','content':[{'type':'text','text':'代码'}]}},
                {'type':'message_end','message':{'role':'assistant','content':[{'type':'text','text':'```json\n{"title":"需求","body":"正文"}\n```'}]}}]
        self.assertEqual(parse_result('\n'.join(json.dumps(x,ensure_ascii=False) for x in events))['title'],'需求')
