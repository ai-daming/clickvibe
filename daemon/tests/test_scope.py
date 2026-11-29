import unittest
from pipeline.scope import session_scope, workspace_scope

class ScopeTest(unittest.TestCase):
    def test_same_number_in_different_repositories_and_enterprises_does_not_collide(self):
        base={'channel':'feishu','bot':'b1','tenant':'t1','issue':'a/repo#7'}
        repo={**base,'issue':'b/repo#7'}
        tenant={**base,'tenant':'t2'}
        self.assertNotEqual(session_scope(base),session_scope(repo))
        self.assertNotEqual(workspace_scope(base),workspace_scope(repo))
        self.assertNotEqual(session_scope(base),session_scope(tenant))
        self.assertNotEqual(workspace_scope(base),workspace_scope(tenant))

if __name__=='__main__': unittest.main()
