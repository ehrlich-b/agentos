#!/usr/bin/env python3
"""Trusted, offline importer. Never called by a model command."""
import json
import os
from pathlib import Path
import re
import subprocess
import sys


def import_world(repo, revision):
    repo = Path(repo).resolve()
    env = {'PATH':'/usr/bin:/bin', 'LC_ALL':'C', 'TZ':'UTC', 'GIT_CONFIG_NOSYSTEM':'1',
           'GIT_CONFIG_GLOBAL':'/dev/null', 'GIT_OPTIONAL_LOCKS':'0', 'GIT_NO_REPLACE_OBJECTS':'1'}
    def git(*args):
        return subprocess.check_output(['git','--no-pager','-c','core.hooksPath=/dev/null',
                                        '-c','core.fsmonitor=false','-c','diff.external=',
                                        '-C',str(repo),*args], env=env)
    if not re.fullmatch(r'[0-9a-f]{7,40}', revision):
        raise ValueError('import requires a pinned hex revision')
    head = git('rev-parse',revision+'^{commit}').decode().strip()
    order = git('rev-list',head).decode().splitlines()
    commits = {}
    for sha in order:
        files = {}
        for record in git('ls-tree','-r','-z',sha).split(b'\0'):
            if not record:
                continue
            meta, raw_key = record.split(b'\t',1)
            mode, kind, oid = meta.split()
            key = raw_key.decode('utf-8')
            # Symlinks and submodules grant no ambient host authority.
            if kind != b'blob' or mode not in (b'100644',b'100755'):
                continue
            try:
                files[key] = git('cat-file','blob',oid.decode()).decode('utf-8')
            except UnicodeError:
                raise ValueError('binary blob needs an explicit binary provider: '+key)
        fields = git('show','-s','--format=%s%x00%b%x00%an%x00%P',sha).decode().strip('\n').split('\x00')
        commits[sha] = dict(sha=sha,subject=fields[0],body=fields[1],author=fields[2],parents=fields[3].split(), files=files,
                            # Union every parent edge, including merge resolutions,
                            # deletions and both sides of renames. NULs preserve paths.
                            changed=list(dict.fromkeys(key.decode('utf-8') for key in
                                git('diff-tree','--root','-m','--no-renames','--no-commit-id',
                                    '--name-only','-r','-z',sha).split(b'\0') if key)),
                            log=git('show','-s','--format=medium',sha).decode(),
                            show=git('show','--no-ext-diff','--no-textconv','--format=medium',sha).decode(),
                            patch=git('show','--no-ext-diff','--no-textconv','--format=',sha).decode(),
                            name_status=git('diff-tree','--root','--no-commit-id','--name-status','-r',sha).decode(),
                            stat=git('show','--format=','--stat',sha).decode())
    return dict(version=1,name='read',listing_mode='content-only',directories=[''],files=commits[head]['files'],
                objects={},git=dict(head=head,commits=commits), provenance=dict(revision=head,provider='pinned git objects'))


if __name__ == '__main__':
    if len(sys.argv) != 4:
        sys.exit('usage: import_world.py REPO HEX_REV OUTPUT.json')
    Path(sys.argv[3]).write_text(json.dumps(import_world(sys.argv[1],sys.argv[2]),ensure_ascii=False))
