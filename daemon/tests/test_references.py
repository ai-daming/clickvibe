import unittest
from pipeline.references import issue_reference

class ReferenceTest(unittest.TestCase):
    def test_bare_issue_number_uses_project_default(self):
        p={'repositories':['a/one','a/two'],'default_repository':'a/two'}
        self.assertEqual(issue_reference(p,'请处理 #123'),('a/two',123))
    def test_full_reference_does_not_also_match_bare_number(self):
        p={'repositories':['a/one','a/two'],'default_repository':'a/two'}
        self.assertEqual(issue_reference(p,'处理 a/one#123'),('a/one',123))
    def test_bare_issue_number_without_default_requires_clarification(self):
        with self.assertRaises(ValueError): issue_reference({'repositories':['a/one','a/two']},'处理 #123')

if __name__=='__main__': unittest.main()
