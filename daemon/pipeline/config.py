"""Validate nonsecret application-to-project routing configuration."""


def validate(config):
    if not isinstance(config, dict):
        raise ValueError('configuration must be an object')
    bots, projects = config.get('bots',{}), config.get('projects',{})
    if not isinstance(bots,dict) or not isinstance(projects,dict):
        raise ValueError('bots and projects must be objects')
    workers=config.get('workers',2)
    if type(workers) is not int or workers < 1:
        raise ValueError('workers must be a positive integer')
    if type(config.get('enable_intake',True)) is not bool:
        raise ValueError('enable_intake must be a boolean')
    interval=config.get('poll_interval_seconds',300)
    if type(interval) is not int or interval < 1:
        raise ValueError('poll_interval_seconds must be a positive integer')
    for name, bot in bots.items():
        if not bot.get('tenant') or not isinstance(bot.get('groups'),dict):
            raise ValueError(f'bot {name} requires tenant and groups')
        for project in bot['groups'].values():
            if project not in projects:
                raise ValueError(f'bot {name} references unknown project')
    routes=[]; discovery_repos=set()
    for name, project in projects.items():
        repos = project.get('repositories') or ([project['repo']] if project.get('repo') else [])
        default = project.get('default_repository') or project.get('repo')
        if not repos or not project.get('identity') or not project.get('gh_config_dir'):
            raise ValueError(f'project {name} requires repositories and execution identity')
        if default and default not in repos:
            raise ValueError(f'project {name} default repository is not allowed')
        discovery=project.get('auto_discovery')
        if discovery is None or discovery is False: continue
        if not isinstance(discovery,dict): raise ValueError(f'project {name} auto_discovery must be an object')
        channel=discovery.get('channel','feishu')
        if channel not in ('feishu','dsh'):
            raise ValueError(f'project {name} discovery channel must be feishu or dsh')
        bot=discovery.get('bot'); chat=discovery.get('chat')
        if channel=='dsh':
            if bot or chat:
                raise ValueError(f'project {name} dsh discovery must not specify bot or chat')
            bot=tenant=chat=''
        else:
            if bot not in bots or bots[bot]['groups'].get(chat)!=name:
                raise ValueError(f'project {name} discovery group must map to this project')
            tenant=bots[bot]['tenant']
        selected=discovery.get('repositories',repos)
        if not isinstance(selected,list) or not selected:
            raise ValueError(f'project {name} discovery repositories must be a nonempty list')
        allowed={r.casefold():r for r in repos}
        for repo in selected:
            if not isinstance(repo,str) or repo.casefold() not in allowed:
                raise ValueError(f'project {name} discovery repository is not allowed')
            canonical=allowed[repo.casefold()]; key=canonical.casefold()
            if key in discovery_repos: raise ValueError('repository has multiple discovery routes')
            discovery_repos.add(key)
            routes.append({'project':name,'repo':canonical,'channel':channel,'bot':bot,'tenant':tenant,'chat':chat})
    return {**config, 'bots':bots, 'workers':workers,'poll_interval_seconds':interval,'discovery_routes':routes}
