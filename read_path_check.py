#!/usr/bin/env python3
"""Compare reviewed read forms on a pinned local public repository, offline."""
import argparse
import itertools
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

from import_world import import_world
from score import classify_request, classify_requests

HERE = Path(__file__).resolve().parent


def first_difference(actual, expected):
    for field in ('stdout', 'stderr', 'exit_code'):
        if actual[field] == expected[field]:
            continue
        if field == 'exit_code':
            return f'exit: computer={actual[field]} bash={expected[field]}'
        for number, (a, b) in enumerate(itertools.zip_longest(
                actual[field].splitlines(keepends=True),
                expected[field].splitlines(keepends=True)), 1):
            if a != b:
                return f'{field}:{number}: computer={a!r} bash={b!r}'
    return '-'


def check(source, revision, cases, scratch, computer=HERE/'computer.py', output=None):
    source = source.resolve(strict=True)
    if not re.fullmatch(r'[0-9a-f]{40}', revision):
        raise ValueError('requires a full pinned commit')
    with tempfile.TemporaryDirectory(prefix='read-path-', dir=scratch) as temporary:
        root = Path(temporary)
        tree = root/'tree'
        env = {'PATH': os.environ.get('PATH', '/usr/bin:/bin'), 'LC_ALL': 'C',
               'LANG': 'C', 'TZ': 'UTC', 'HOME': str(root), 'TMPDIR': str(root),
               'GIT_CONFIG_NOSYSTEM': '1', 'GIT_CONFIG_GLOBAL': '/dev/null',
               'GIT_TERMINAL_PROMPT': '0', 'GIT_OPTIONAL_LOCKS': '0',
               'GIT_NO_REPLACE_OBJECTS': '1', 'GIT_PAGER': 'cat', 'PAGER': 'cat',
               'GOPROXY': 'off', 'GOSUMDB': 'off',
               **{k: os.environ[k] for k in ('GOCACHE', 'GOPATH', 'GOMODCACHE') if k in os.environ}}
        # Source must be a local path; --no-local makes --depth effective.
        def git(*args):
            return subprocess.check_output(['git', '-c', 'core.hooksPath=/dev/null',
                                            *args], env=env, stderr=subprocess.PIPE)
        git('clone', '--quiet', '--no-local', '--no-checkout', '--depth=5',
            str(source), str(tree))
        git('-C', str(tree), 'fetch', '--quiet', '--depth=5', 'origin', revision)
        git('-C', str(tree), 'checkout', '--quiet', '--detach', revision)
        assert git('-C', str(tree), 'rev-parse', 'HEAD').decode().strip() == revision
        world = root/'world.json'
        world.write_text(json.dumps(import_world(tree, revision)))
        # Build trusted parser once, outside the measured command streams.
        subprocess.run([str(computer.parent/'parser/parse'), '--build'], check=True, env=env)
        print(f'Pinned commit: {revision}; depth: 5; exact stdout/stderr/exit; LC_ALL=C')
        print('form | result | first difference')
        requests = []
        unexpected = 0
        for case in cases:
            form = case['command']
            recording = root/'request.json'
            actual_process = subprocess.run([sys.executable, str(computer), '--record', str(recording), str(world), form],
                                            capture_output=True, env=env, timeout=30)
            expected_process = subprocess.run(['bash', '--noprofile', '--norc', '-c', form],
                                              cwd=tree, capture_output=True, env=env, timeout=30)
            def result(process):
                return dict(stdout=process.stdout.decode('utf-8'), stderr=process.stderr.decode('utf-8'),
                            exit_code=process.returncode)
            actual, expected = result(actual_process), result(expected_process)
            recorded = json.loads(recording.read_text())
            assert recorded['actual'] == actual, 'recorded result differs from process streams/status'
            request = dict(id=case['id'], **recorded, expected=expected,
                           attribution=dict(responsible='computer',
                           reason='Same command on the same pinned public tree, compared with Bash.'))
            reason = case.get('refusal')
            if reason:
                request['attribution'] = dict(responsible='input', reason=reason)
                request['refusal'] = f'computer: refused form: {form}; {reason}\n'
            requests.append(request)
            status = classify_request(request)['status']
            unexpected += status != ('refusal' if reason else 'match')
            detail = first_difference(actual, expected)
            if status == 'refusal':
                detail = (reason or 'unaccounted refusal') + '; ' + detail
            print(f'{form} | {status} | {detail}', flush=True)
        report = classify_requests(requests, [case['id'] for case in cases])
        print('Totals: ' + ', '.join(f'{n} {k}' for k, n in report['counts'].items()))
        if output is not None:
            output.write_text(json.dumps(report, indent=2)+'\n')
        return int(bool(unexpected))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('repository', type=Path)
    parser.add_argument('commit')
    parser.add_argument('--output', type=Path, help='optional exact comparison JSON report')
    parser.add_argument('--cases', type=Path, default=HERE/'conformance/read_path.json')
    parser.add_argument('--scratch', type=Path, required=True, help='existing directory outside checkout')
    parser.add_argument('--computer', type=Path, default=HERE/'computer.py', help='trusted comparison implementation')
    args = parser.parse_args()
    corpus = json.loads(args.cases.read_text())
    commands = [case['command'] for case in corpus['cases']]
    ids = [case['id'] for case in corpus['cases']]
    if len(ids) != len(set(ids)) or len(commands) != len(set(commands)) or not commands:
        parser.error('cases must contain distinct IDs and forms')
    return check(args.repository, args.commit, corpus['cases'], args.scratch.resolve(), args.computer.resolve(), args.output)


if __name__ == '__main__':
    sys.exit(main())
