#!/usr/bin/env python3
"""Rebuild the shipped desk world from a small, reproducible Git repository."""
import argparse
import copy
import json
from pathlib import Path
import subprocess
import tempfile

from import_world import import_world


HERE = Path(__file__).resolve().parent
DESK = dict(version=1, name='desk', listing_mode='virtual', directories=['', 'notes'],
            files={'notes/hello.txt': 'Hello from desk.\n'},
            objects={'counter/value': {'count': 2}},
            methods={'counter/value': ['get', 'set', 'update']})
GIT_ENV = dict(PATH='/usr/bin:/bin', LC_ALL='C', TZ='UTC',
               GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL='/dev/null',
               GIT_AUTHOR_NAME='Bryan Ehrlich', GIT_AUTHOR_EMAIL='ehrlich.bryan@gmail.com',
               GIT_COMMITTER_NAME='Bryan Ehrlich', GIT_COMMITTER_EMAIL='ehrlich.bryan@gmail.com',
               GIT_AUTHOR_DATE='2026-11-12T12:00:00+0000',
               GIT_COMMITTER_DATE='2026-11-12T12:00:00+0000')


def build_repository(directory):
    """Populate an empty directory and return its deterministic commit ID."""
    root = Path(directory)
    root.mkdir(parents=True, exist_ok=True)

    def git(*args):
        return subprocess.check_output(
            ['git', '--no-pager', '-c', 'core.hooksPath=/dev/null',
             '-c', 'commit.gpgSign=false', '-C', str(root), *args], env=GIT_ENV).decode().strip()

    git('init', '-q', '--initial-branch=main', '--object-format=sha1', '--template=')
    for directory in DESK['directories']:
        (root / directory).mkdir(parents=True, exist_ok=True)
    for name, content in DESK['files'].items():
        (root / name).write_text(content, encoding='utf-8')
        (root / name).chmod(0o644)
    git('add', '--', *DESK['files'])
    git('commit', '-qm', 'Create the desk world.')
    return git('rev-parse', 'HEAD')


def build_world():
    temporary = HERE / '.test-tmp'
    temporary.mkdir(exist_ok=True)
    with tempfile.TemporaryDirectory(prefix='desk-world-', dir=temporary) as directory:
        head = build_repository(directory)
        world = import_world(directory, head)
    for key in ('name', 'listing_mode', 'directories', 'objects', 'methods'):
        world[key] = copy.deepcopy(DESK[key])
    return world


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('output', nargs='?', type=Path, default=HERE / 'WORLD.json')
    args = parser.parse_args()
    args.output.write_text(json.dumps(build_world(), ensure_ascii=False, indent=2) + '\n',
                           encoding='utf-8')


if __name__ == '__main__':
    main()
