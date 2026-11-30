import json
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from pipeline.intake_intent import classify,interpret


class IntakeIntentTest(unittest.TestCase):
    def test_interpret_returns_contextual_acknowledgement(self):
        with tempfile.TemporaryDirectory() as tmp:
            config=Path(tmp)/'config.json'; config.write_text('{}')
            run=lambda *a,**k:SimpleNamespace(stdout='{"intent":"supplement","reply":"收到，要增加输入 tokens。"}')
            result=interpret({'config':str(config)},'增加输入 tokens',[],run=run)
            self.assertEqual(result,{'intent':'supplement','reply':'收到，要增加输入 tokens。'})

    def test_classifier_error_uses_safe_fallback(self):
        with tempfile.TemporaryDirectory() as tmp:
            config=Path(tmp)/'config.json'; config.write_text('{}')
            result=interpret({'config':str(config)},'细节',[],run=lambda *a,**k:SimpleNamespace(stdout='invalid'))
            self.assertEqual(result,{'intent':'unclear','reply':''})
    def test_semantic_classification_and_context(self):
        with tempfile.TemporaryDirectory() as tmp:
            config=Path(tmp)/'config.json'; config.write_text(json.dumps({'agent_cli':'pi','spec_model':'m'}))
            calls=[]
            def run(cmd,**kwargs):
                calls.append(cmd); return SimpleNamespace(stdout='{"intent":"complete"}')
            self.assertEqual(classify({'config':str(config)},'素材都给你了，可以开干',[],run=run),'complete')
            self.assertIn('素材都给你了',calls[0][-1])

    def test_failure_and_uncertainty_never_confirm(self):
        with tempfile.TemporaryDirectory() as tmp:
            config=Path(tmp)/'config.json'; config.write_text('{}')
            self.assertEqual(classify({'config':str(config)},'先这样吧',[],run=lambda *a,**k:SimpleNamespace(stdout='garbage')),'unclear')
