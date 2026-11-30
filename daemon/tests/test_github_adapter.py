import subprocess
import unittest
import json
from pipeline.github import GitHub, GitHubError

class FakeRunner:
    def __init__(self, login='dev'):
        self.calls=[]; self.login=login
    def __call__(self, argv, **kwargs):
        self.calls.append((argv,kwargs))
        if argv[1:3] == ['api','user']:
            return subprocess.CompletedProcess(argv,0,self.login+'\n','')
        if argv[1:3] == ['issue','create']:
            return subprocess.CompletedProcess(argv,0,'https://github.com/a/repo/issues/42\n','')
        if argv[1:3] == ['issue','view'] and '--json' in argv and argv[argv.index('--json')+1]=='number,title,body':
            created=next(args for args,_ in self.calls if args[1:3]==['issue','create'])
            return subprocess.CompletedProcess(argv,0,json.dumps({'number':42,'title':created[created.index('--title')+1],
                                       'body':created[created.index('--body')+1]}),'')
        return subprocess.CompletedProcess(argv,0,'','')

class GitHubAdapterTest(unittest.TestCase):
    def test_created_since_paginates_filters_pull_requests_and_preserves_issue_author(self):
        def run(argv,**kwargs):
            path=argv[2]
            if path=='user': data='dev'
            elif path.endswith('&page=1'):
                page=[{'number':i,'created_at':'2026-11-13T00:02:00Z','updated_at':'2026-11-13T00:02:00Z',
                       'state':'open','title':'t','body':'b','user':{'login':'alice'}} for i in range(1,101)]
                page[0]['pull_request']={}; data=json.dumps(page)
            else:
                data=json.dumps([{'number':101,'created_at':'2026-11-13T00:01:00Z',
                                  'updated_at':'2026-11-13T00:01:00Z','state':'closed','title':'x','body':'',
                                  'user':{'login':'bob'}}])
            return subprocess.CompletedProcess(argv,0,data,'')
        gh=GitHub({'p':{'repo':'a/repo','identity':'dev','gh_config_dir':'/tmp/gh'}},run)
        result=gh.created_since('p','a/repo','2026-11-13T00:00:00Z')
        self.assertEqual(len(result),100); self.assertEqual(result[0]['author'],'alice')
        self.assertEqual(result[-1]['state'],'closed')

    def test_issue_snapshot_reads_all_comment_pages(self):
        def run(argv,**kwargs):
            path=argv[2]
            if path=='user': data='dev'
            elif '/comments?' in path:
                items=([{'id':i,'body':str(i),'user':{'login':'a'}} for i in range(100)]
                       if path.endswith('&page=1') else [{'id':100,'body':'last','user':{'login':'b'}}])
                data=json.dumps(items)
            else:
                data=json.dumps({'number':1,'created_at':'2026-11-13T00:00:00Z','updated_at':'2026-11-13T00:01:00Z',
                                 'state':'open','title':'需求','body':'正文','user':{'login':'alice'}})
            return subprocess.CompletedProcess(argv,0,data,'')
        gh=GitHub({'p':{'repo':'a/repo','identity':'dev','gh_config_dir':'/tmp/gh'}},run)
        result=gh.issue_snapshot('p','a/repo#1')
        self.assertEqual(len(result['comments']),101); self.assertEqual(result['author'],'alice')
    def test_readback_network_retry_does_not_create_issue_twice(self):
        from unittest.mock import patch
        runner=FakeRunner(); count=0
        def run(argv,**kwargs):
            nonlocal count
            if argv[1:3]==['issue','view']:
                count+=1
                if count==1: raise subprocess.CalledProcessError(1,argv,stderr='connection timed out')
            return runner(argv,**kwargs)
        gh=GitHub({'p':{'repo':'a/repo','identity':'dev','gh_config_dir':'/tmp/gh'}},run)
        with patch('pipeline.read_retry.time.sleep'):
            self.assertEqual(gh.create_issue('p','需求','u','1'),'a/repo#42')
        self.assertEqual(count,2)
        self.assertEqual(sum(1 for args,_ in runner.calls if args[1:3]==['issue','create']),1)
    def test_issue_lookup_retries_network_without_retrying_writes(self):
        from unittest.mock import patch
        calls=[]
        def run(argv,**kwargs):
            calls.append(argv)
            if argv[1:3]==['api','user']:
                if sum(1 for c in calls if c[1:3]==['api','user'])==1:
                    raise subprocess.CalledProcessError(1,argv,stderr='error connecting to api.github.com')
                return subprocess.CompletedProcess(argv,0,'dev','')
            if argv[1:3]==['issue','list']:
                return subprocess.CompletedProcess(argv,0,'[]','')
            if argv[1:3]==['issue','create']:
                raise subprocess.CalledProcessError(1,argv,stderr='connection reset')
            return subprocess.CompletedProcess(argv,0,'','')
        gh=GitHub({'p':{'repo':'a/repo','identity':'dev','gh_config_dir':'/tmp/gh'}},run)
        with patch('pipeline.read_retry.time.sleep'):
            self.assertEqual(gh.issue_context('p','a/repo'),[])
            with self.assertRaises(GitHubError): gh.create_issue('p','需求','u','1')
        self.assertEqual(sum(1 for c in calls if c[1:3]==['api','user']),3)
        self.assertEqual(sum(1 for c in calls if c[1:3]==['issue','create']),1)
    def test_created_issue_readback_mismatch_is_uncertain(self):
        runner=FakeRunner()
        def run(argv,**kwargs):
            result=runner(argv,**kwargs)
            if argv[1:3]==['issue','view']:
                result.stdout=json.dumps({'number':42,'title':'different','body':'different'})
            return result
        gh=GitHub({'p':{'repo':'a/repo','identity':'dev','gh_config_dir':'/tmp/gh'}},run)
        with self.assertRaises(GitHubError): gh.create_issue('p','需求','u','1')
        self.assertEqual(sum(1 for args,_ in runner.calls if args[1:3]==['issue','create']),1)

    def test_issue_inventory_includes_closed_issues(self):
        runner=FakeRunner()
        def run(argv,**kwargs):
            result=runner(argv,**kwargs)
            if argv[1:3]==['issue','list']: result.stdout=json.dumps([{'number':2,'title':'旧需求','state':'CLOSED'}])
            return result
        gh=GitHub({'p':{'repo':'a/repo','identity':'dev','gh_config_dir':'/tmp/gh'}},run)
        self.assertEqual(gh.issue_context('p','a/repo')[0]['state'],'CLOSED')
        args=next(args for args,_ in runner.calls if args[1:3]==['issue','list'])
        self.assertIn('all',args)
    def test_creation_uses_isolated_credentials_and_records_requester(self):
        runner = FakeRunner()
        gh = GitHub({'p': {'repo':'a/repo','identity':'dev','gh_config_dir':'/tmp/gh-dev'}},runner)
        self.assertEqual(gh.create_issue('p','改进\n内容','ou_user','request-1'),'a/repo#42')
        args, opts = next((args,opts) for args,opts in runner.calls if args[1:3]==['issue','create'])
        self.assertEqual(opts['env']['GH_CONFIG_DIR'],'/tmp/gh-dev')
        self.assertEqual(args[0:3],['gh','issue','create'])
        self.assertIn('ou_user',args[args.index('--body')+1])
    def test_single_repository_needs_no_explicit_default(self):
        runner=FakeRunner()
        gh=GitHub({'p': {'repositories':['a/repo'],'identity':'dev','gh_config_dir':'/tmp/gh'}},runner)
        self.assertEqual(gh.create_issue('p','需求','u','1'),'a/repo#42')

    def test_attachment_repository_must_be_allowed(self):
        runner=FakeRunner()
        def run(argv,**kwargs):
            result=runner(argv,**kwargs)
            if argv[1:3]==['api','repos/a/repo']: result.stdout='123\n'
            return result
        gh=GitHub({'p':{'repo':'a/repo','identity':'dev','gh_config_dir':'/tmp/gh'}},run)
        self.assertEqual(gh.repository_id('p','a/repo'),'123')
        with self.assertRaises(GitHubError): gh.repository_id('p','other/repo')

    def test_attachment_links_are_read_from_issue_and_comments(self):
        import json
        runner=FakeRunner()
        def run(argv,**kwargs):
            result=runner(argv,**kwargs)
            if argv[1:3]==['issue','view']:
                result.stdout=json.dumps({'body':'[file](https://github.com/user-attachments/files/1/test.log)',
                                          'comments':[{'body':'https://github.com/user-attachments/assets/abc'}]})
            return result
        gh=GitHub({'p':{'repo':'a/repo','identity':'dev','gh_config_dir':'/tmp/gh'}},run)
        self.assertEqual(len(gh.attachment_urls('p','a/repo#1')),2)

    def test_explicit_repository_overrides_project_default(self):
        runner=FakeRunner()
        def run(argv,**kwargs):
            result=runner(argv,**kwargs)
            if argv[1:3]==['issue','create']:
                result.stdout='https://github.com/a/other/issues/42\n'
            return result
        gh=GitHub({'p':{'repositories':['a/repo','a/other'],'default_repository':'a/repo','identity':'dev','gh_config_dir':'/tmp/gh'}},run)
        self.assertEqual(gh.create_issue('p','需求','u','1',repository='a/other'),'a/other#42')
        with self.assertRaises(GitHubError): gh.create_issue('p','需求','u','2',repository='b/else')

    def test_wrong_identity_prevents_issue_creation(self):
        runner=FakeRunner('someone-else')
        gh=GitHub({'p': {'repo':'a/repo','identity':'dev','gh_config_dir':'/tmp/gh-dev'}},runner)
        with self.assertRaises(GitHubError): gh.create_issue('p','需求','u','1')
        self.assertEqual(len(runner.calls),1)

if __name__ == '__main__': unittest.main()
