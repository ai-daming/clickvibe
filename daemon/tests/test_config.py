import unittest
from pipeline.config import validate

class ConfigurationTest(unittest.TestCase):
    def test_discovery_requires_unambiguous_project_group_and_positive_interval(self):
        cfg={'bots':{'bot':{'tenant':'t','groups':{'chat':'p'}}},
             'projects':{'p':{'repo':'a/r','identity':'dev','gh_config_dir':'/gh',
                              'auto_discovery':{'bot':'bot','chat':'chat'}}}}
        result=validate(cfg)
        self.assertEqual(result['poll_interval_seconds'],300)
        self.assertEqual(result['discovery_routes'][0]['repo'],'a/r')
        cfg['poll_interval_seconds']=0
        with self.assertRaises(ValueError): validate(cfg)
        cfg['poll_interval_seconds']=300; cfg['projects']['p']['auto_discovery']['chat']='other'
        with self.assertRaises(ValueError): validate(cfg)

    def test_duplicate_repository_discovery_routes_are_rejected(self):
        cfg={'bots':{'b':{'tenant':'t','groups':{'g':'p','h':'q'}}},
             'projects':{name:{'repo':'a/r','identity':'dev','gh_config_dir':'/gh',
                               'auto_discovery':{'bot':'b','chat':chat}}
                         for name,chat in [('p','g'),('q','h')]}}
        with self.assertRaises(ValueError): validate(cfg)
    def test_multiple_projects_per_bot_and_multiple_enterprises(self):
        config={'bots':{'one':{'tenant':'t1','groups':{'a':'p1','b':'p2'}},
                        'two':{'tenant':'t2','groups':{'c':'p3'}}},
                'projects':{'p1':{'repo':'a/x','identity':'dev1','gh_config_dir':'/p1'},
                            'p2':{'repo':'a/y','identity':'dev1','gh_config_dir':'/p1'},
                            'p3':{'repo':'b/z','identity':'dev2','gh_config_dir':'/p3'}}}
        self.assertEqual(validate(config)['workers'],2)
    def test_invalid_group_project_is_rejected(self):
        with self.assertRaises(ValueError):
            validate({'bots':{'bot':{'tenant':'t','groups':{'chat':'missing'}}},'projects':{}})
    def test_project_supports_multiple_repositories(self):
        cfg={'bots':{}, 'projects':{'p':{'repositories':['a/x','a/y'],
              'default_repository':'a/x','identity':'dev','gh_config_dir':'/dev'}}}
        self.assertEqual(validate(cfg)['projects']['p']['default_repository'],'a/x')

    def test_worker_count_must_be_positive(self):
        with self.assertRaises(ValueError): validate({'bots':{},'projects':{},'workers':0})

if __name__ == '__main__': unittest.main()
