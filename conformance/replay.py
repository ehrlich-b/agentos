#!/usr/bin/env python3
"""Record public-tree Bash goldens and score command-line implementations.

Every case gets a fresh detached clone. An implementation is an argv JSON array,
with {command} replaced by one argument, never interpreted by a parent shell.
This runner executes only reviewed cases, never arbitrary transcript commands.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile

HERE = Path(__file__).resolve().parent


def sha(data):
    return hashlib.sha256(data).hexdigest()


def env_for(tree, scratch):
    return {**{k:os.environ[k] for k in ('PATH','JUST_BASH_MODULE') if k in os.environ},
            'LC_ALL': 'C', 'LANG': 'C', 'TZ': 'UTC',
            'GIT_CONFIG_NOSYSTEM': '1', 'GIT_LFS_SKIP_SMUDGE': '1', 'GIT_CONFIG_GLOBAL': '/dev/null',
            'GIT_TERMINAL_PROMPT': '0', 'GIT_OPTIONAL_LOCKS': '0',
            'GIT_PAGER': 'cat', 'PAGER': 'cat', 'TERM': 'dumb',
            'HOME': str(scratch), 'TMPDIR': str(scratch), 'PWD': str(tree)}


def execute(source, commit, case, implementation, scratch):
    relative = Path(case.get('cwd', ''))
    if relative.is_absolute() or '..' in relative.parts:
        raise ValueError('working directory escapes clone')
    with tempfile.TemporaryDirectory(prefix='replay-', dir=scratch) as d:
        root = Path(d)
        tree = root/'tree'
        environment = env_for(tree, root)
        try:
            subprocess.run(['git', 'clone', '--quiet', '--shared', '--no-checkout', str(source), str(tree)], check=True, capture_output=True, env=environment)
            subprocess.run(['git', '-C', str(tree), 'checkout', '--quiet', '--detach', commit], check=True, capture_output=True, env=environment)
        except subprocess.CalledProcessError:
            raise RuntimeError('cannot reconstruct the pinned input tree') from None
        for key, value in case.get('files', {}).items():
            target = tree/key
            if Path(key).is_absolute() or '..' in Path(key).parts:
                raise ValueError('fixture escapes clone')
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(value)
        argv = [arg.replace('{command}', case['command']) for arg in implementation]
        try:
            proc = subprocess.run(argv, cwd=tree/relative, env=env_for(tree, root), capture_output=True, timeout=8)
        except subprocess.TimeoutExpired:
            return {'stdout': '', 'stderr': '', 'exit_code': 124, 'infrastructure_error': 'timeout'}
        return {'stdout': proc.stdout if case.get('raw_output') else proc.stdout.decode('utf-8'),
                'stderr': proc.stderr if case.get('raw_output') else proc.stderr.decode('utf-8'),
                'exit_code': proc.returncode}


def require_output_free(result):
    assert result == {'stdout':'','stderr':'','exit_code':0}, 'private-tree replay produced output or failed; refuse retention'


def record(args):
    corpus = json.loads(args.cases.read_text())
    goldens, exclusions = [], []
    for case in corpus['cases']:
        # Explicitly exclude known environmental dependencies even if a pair of
        # adjacent runs happens to match (clock granularity can hide variance).
        if case.get('exclude'):
            exclusions.append({'id': case['id'], 'reason': case['exclude']})
            continue
        a = execute(args.source, corpus['commit'], case, args.implementation, args.scratch)
        b = execute(args.source, corpus['commit'], case, args.implementation, args.scratch)
        if getattr(args, 'output_free', False):
            require_output_free(a)
            require_output_free(b)
        if a != b or 'infrastructure_error' in a:
            exclusions.append({'id': case['id'], 'reason': 'two fresh clones disagree or execution unavailable'})
            continue
        goldens.append({'id': case['id'], **a})
    assert goldens, 'no deterministic cases were recorded'
    data = {'version': 1, 'public_repo': corpus['public_repo'], 'commit': corpus['commit'],
            'cases_sha256': sha(args.cases.read_bytes()), 'goldens': goldens, 'exclusions': exclusions}
    args.output.write_text(json.dumps(data, indent=2)+'\n')
    print(json.dumps({'recorded': len(goldens), 'excluded': exclusions}))


def score(args):
    corpus = json.loads(args.cases.read_text())
    golden = json.loads(args.goldens.read_text())
    assert golden['cases_sha256'] == sha(args.cases.read_bytes())
    assert golden['commit'] == corpus['commit']
    expected = {r['id']: {k:r[k] for k in ('stdout', 'stderr', 'exit_code')} for r in golden['goldens']}
    assert expected and len(expected) == len(golden['goldens']), 'empty or duplicate goldens'
    ids = [r['id'] for r in corpus['cases']]
    assert len(ids) == len(set(ids)) and set(expected) <= set(ids), 'invalid case IDs'
    assert set(expected) | {r['id'] for r in golden['exclusions']} == set(ids), 'unaccounted cases'
    rows = []
    for case in corpus['cases']:
        if case['id'] not in expected:
            continue
        actual = execute(args.source, corpus['commit'], case, args.implementation, args.scratch)
        want = expected[case['id']]
        row = {'id':case['id'], 'kind':case['kind'], 'pass':actual == want,
               'fields':{k: actual.get(k) == want[k] for k in want},
               'observed_occurrences':case.get('observed_occurrences',0)}
        if 'infrastructure_error' in actual:
            row['infrastructure_error'] = actual['infrastructure_error']
        rows.append(row)
    groups = {}
    for kind in ['all', 'observed', 'probe']:
        selected = [r for r in rows if kind == 'all' or r['kind'] == kind]
        n, passed = len(selected), sum(r['pass'] for r in selected)
        groups[kind] = {'passed': passed, 'total': n, 'share': passed/n if n else None}
    data = {'version':1, 'label':args.label, 'commit':corpus['commit'],
            'cases_sha256':sha(args.cases.read_bytes()), 'goldens_sha256':sha(args.goldens.read_bytes()),
            'groups':groups, 'cases':rows, 'exclusions':golden['exclusions'],
            'limitations':['Exact stdout, stderr and status; no normalization of error messages.',
                'Observed cases transplant selected CallExprs; original dirty historical trees and dependencies are unavailable.',
                'Probe cases test proposed semantics, not observed corpus frequency.',
                'A host-backed interpreter control may execute real utilities; it is not a kernel-free implementation score.']}
    if args.output:
        args.output.write_text(json.dumps(data,indent=2)+'\n')
    print(json.dumps({'label':args.label,'groups':groups, 'mismatches':[r['id'] for r in rows if not r['pass']]}))
    if args.require_perfect and groups['all']['passed'] != groups['all']['total']:
        raise SystemExit(1)
    if any('infrastructure_error' in row for row in rows):
        raise SystemExit(1)


def main():
    import sys
    if len(sys.argv)>1 and sys.argv[1] in ('whole-record','whole-score'):
        import whole
        whole.main(sys.argv[1:])
        return
    p=argparse.ArgumentParser(description=__doc__)
    p.add_argument('mode',choices=['record','score'])
    p.add_argument('--source',type=Path,required=True,help='local clone of the pinned public repository')
    p.add_argument('--scratch',type=Path,required=True,help='existing directory outside checkout')
    p.add_argument('--cases',type=Path,default=HERE/'cases.json')
    p.add_argument('--goldens',type=Path,default=HERE/'goldens.json')
    p.add_argument('--implementation',type=json.loads,default=['bash','--noprofile','--norc','-c','{command}'])
    p.add_argument('--label',default='real-bash')
    p.add_argument('--output',type=Path)
    p.add_argument('--require-perfect',action='store_true')
    a=p.parse_args()
    a.source=a.source.resolve();a.scratch=a.scratch.resolve()
    if a.mode=='record':
        if not a.output:p.error('record requires --output')
        record(a)
    else:score(a)

if __name__=='__main__':main()
