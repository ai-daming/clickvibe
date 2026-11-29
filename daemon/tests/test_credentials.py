import unittest
from pipeline.credentials import identity_env

class CredentialsTest(unittest.TestCase):
    def test_git_and_gh_use_same_project_profile(self):
        env=identity_env({'GH_TOKEN':'wrong','GITHUB_TOKEN':'wrong','PATH':'/bin'},'/accounts/dev')
        self.assertNotIn('GH_TOKEN',env)
        self.assertNotIn('GITHUB_TOKEN',env)
        self.assertEqual(env['GH_CONFIG_DIR'],'/accounts/dev')
        pairs=[(env[f'GIT_CONFIG_KEY_{i}'],env[f'GIT_CONFIG_VALUE_{i}']) for i in range(int(env['GIT_CONFIG_COUNT']))]
        self.assertIn(('credential.helper',''),pairs)
        self.assertIn(('credential.helper','!gh auth git-credential'),pairs)
        self.assertIn(('url.https://github.com/.insteadOf','git@github.com:'),pairs)

    def test_git_resolves_ssh_origin_using_selected_https_helper(self):
        import subprocess, tempfile
        from pathlib import Path
        with tempfile.TemporaryDirectory() as tmp:
            subprocess.run(['git','init','-q',tmp],check=True)
            subprocess.run(['git','-C',tmp,'remote','add','origin','git@github.com:owner/repo.git'],check=True)
            import os
            env=identity_env(os.environ,str(Path(tmp)/'gh'))
            url=subprocess.check_output(['git','-C',tmp,'remote','get-url','origin'],env=env,text=True).strip()
            helpers=subprocess.check_output(['git','-C',tmp,'config','--get-all','credential.helper'],env=env,text=True).splitlines()
            self.assertEqual(url,'https://github.com/owner/repo.git')
            self.assertEqual(helpers[-1],'!gh auth git-credential')

if __name__=='__main__': unittest.main()
