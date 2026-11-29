"""Build a child environment using the selected GitHub CLI identity for Git."""


def identity_env(source, gh_config_dir):
    env=dict(source)
    for key in ('GH_TOKEN','GITHUB_TOKEN','GH_ENTERPRISE_TOKEN','GITHUB_ENTERPRISE_TOKEN'):
        env.pop(key,None)
    env['GH_CONFIG_DIR']=gh_config_dir
    try: count=int(env.get('GIT_CONFIG_COUNT','0'))
    except ValueError as exc: raise ValueError('invalid inherited Git configuration') from exc
    entries=[('credential.helper',''),('credential.helper','!gh auth git-credential'),
             ('url.https://github.com/.insteadOf','git@github.com:'),
             ('url.https://github.com/.insteadOf','ssh://git@github.com/')]
    for offset,(key,value) in enumerate(entries,count):
        env[f'GIT_CONFIG_KEY_{offset}']=key
        env[f'GIT_CONFIG_VALUE_{offset}']=value
    env['GIT_CONFIG_COUNT']=str(count+len(entries))
    return env
