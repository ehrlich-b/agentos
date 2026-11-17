#!/usr/bin/env python3
"""Trusted offline replay of ordered read records against explicitly public worlds."""
import argparse
import copy
from datetime import datetime
import hashlib
import json
from pathlib import Path
import re
import sys

from computer import Computer, Failure, HERE


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def decode(data):
    def unique(pairs):
        result = {}
        for key, value in pairs:
            if key in result:
                raise ValueError('replay: duplicate JSON key')
            result[key] = value
        return result
    return json.loads(data, object_pairs_hook=unique)


def pinned_revision(value):
    return isinstance(value, str) and re.fullmatch('[0-9a-f]{40}', value) is not None


def records_from(data):
    """Validate the whole stream before running anything; never sort a recording."""
    document = decode(data)
    if not isinstance(document, dict) or set(document) != {'version', 'records'} or type(document['version']) is not int or document['version'] != 1:
        raise ValueError('replay: invalid record envelope')
    records = document['records']
    if not isinstance(records, list):
        raise ValueError('replay: records must be a list')
    sequences, previous_time = {}, None
    for record in records:
        if not isinstance(record, dict) or set(record) != {'session', 'sequence', 'time', 'world_revision', 'command'}:
            raise ValueError('replay: invalid record fields')
        session, sequence, time = record['session'], record['sequence'], record['time']
        if not isinstance(session, str) or not re.fullmatch('[A-Za-z0-9_-]{1,80}', session):
            raise ValueError('replay: invalid session identifier')
        if type(sequence) is not int or sequence != sequences.get(session, 0) + 1:
            raise ValueError('replay: session sequence must start at one and be contiguous')
        if not isinstance(time, str) or not re.fullmatch(r'\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z', time):
            raise ValueError('replay: time must be UTC RFC3339 seconds')
        stamp = datetime.fromisoformat(time.replace('Z', '+00:00'))
        if previous_time is not None and stamp < previous_time:
            raise ValueError('replay: time goes backwards')
        if not pinned_revision(record['world_revision']):
            raise ValueError('replay: world revision must be a full commit')
        if not isinstance(record['command'], str) or not record['command'].strip() or len(record['command'].encode()) > 262144:
            raise ValueError('replay: invalid command')
        sequences[session], previous_time = sequence, stamp
    return records


class ReadComputer(Computer):
    """The existing interpreter with a smaller, preflighted read-only surface."""
    READS = {'cat', 'ls', 'pwd', 'cd', 'head', 'tail', 'sed', 'grep', 'rg', 'find',
             'wc', 'sort', 'uniq', 'cut', 'tr', 'test', '[', 'printf', 'echo',
             'true', 'false', 'git'}

    def validate(self, node):
        super().validate(node)
        if not isinstance(node, dict):
            return
        kind = node.get('type')
        if kind == 'Redirect' and node['Op'] not in ('<', '<<', '<<-', '<<<'):
            raise Failure('replay: read-only command refused', 126)
        if kind == 'CallExpr' and node['Args']:
            parts = node['Args'][0]['Parts']
            if len(parts) != 1 or parts[0]['type'] not in ('Lit', 'SglQuoted') or parts[0]['Value'] not in self.READS:
                raise Failure('replay: read-only command refused', 126)

    def dispatch(self, name, args, stdin):
        if name not in self.READS or name == 'git' and (not args or args[0] not in ('log', 'show', 'ls-files', 'diff', 'status', 'rev-parse')):
            raise Failure('replay: read-only command refused', 126)
        if name == 'sed':
            # Validate flags before the normal dispatcher can see -i.
            self.options(args, {'-n', '-E'}, {'-e'})
        return super().dispatch(name, args, stdin)


def public_worlds(data, directory):
    """Only trusted allowlist entries select local files; records never select paths."""
    allowlist = decode(data)
    if not isinstance(allowlist, dict) or set(allowlist) != {'version', 'public_repositories', 'worlds'} or type(allowlist['version']) is not int or allowlist['version'] != 1:
        raise ValueError('replay: invalid public allowlist')
    repositories, entries = allowlist['public_repositories'], allowlist['worlds']
    if not isinstance(repositories, list) or not all(isinstance(r, str) and re.fullmatch(r'https://[^\s/@]+/[^\s?#]+', r) for r in repositories) or not isinstance(entries, dict):
        raise ValueError('replay: invalid public allowlist')
    directory = Path(directory).resolve()
    worlds, hashes = {}, []
    for revision, entry in sorted(entries.items()):
        if not pinned_revision(revision) or not isinstance(entry, dict) or set(entry) != {'public_repository', 'file', 'sha256'}:
            raise ValueError('replay: invalid world grant')
        if entry['public_repository'] not in repositories:
            continue  # Do not even open worlds outside the public allowlist.
        name, expected = entry['file'], entry['sha256']
        if not isinstance(name, str) or not name or Path(name).is_absolute() or '..' in Path(name).parts or not isinstance(expected, str) or not re.fullmatch('[0-9a-f]{64}', expected):
            raise ValueError('replay: invalid world grant')
        try:
            path = (directory / name).resolve()
        except (OSError, RuntimeError):
            raise ValueError('replay: world grant is unavailable') from None
        if directory not in path.parents:
            raise ValueError('replay: world grant escapes input directory')
        try:
            raw = path.read_bytes()
        except OSError:
            raise ValueError('replay: world grant is unavailable') from None
        if sha256(raw) != expected:
            raise ValueError('replay: world input hash mismatch')
        world = decode(raw)
        if not isinstance(world, dict) or type(world.get('version')) is not int or world['version'] != 1 or not isinstance(world.get('files'), dict):
            raise ValueError('replay: invalid public world')
        if not all(isinstance(k, str) and isinstance(v, str) for k, v in world['files'].items()):
            raise ValueError('replay: invalid public world text')
        if not isinstance(world.get('provenance'), dict) or not isinstance(world.get('git'), dict):
            raise ValueError('replay: invalid public world revision')
        if world.get('listing_mode') != 'content-only' or world['provenance'].get('revision') != revision or world['git'].get('head') != revision:
            raise ValueError('replay: public world revision mismatch')
        if any(world.get(key) for key in ('secrets', 'objects', 'computers', 'methods')):
            raise ValueError('replay: public worlds must contain repository content only')
        worlds[revision] = world
        hashes.append(dict(world_revision=revision, public_repository=entry['public_repository'], sha256=expected, bytes=len(raw)))
    return worlds, hashes


def replay(records_data, allowlist_data, directory, parser=HERE/'parser/parse.bin'):
    records = records_from(records_data)
    worlds, hashes = public_worlds(allowlist_data, directory)
    parser_data = Path(parser).read_bytes()
    sessions, rows = {}, []
    totals = dict(replayed=0, refused=0, failed=0, unavailable=0)
    for record in records:
        session, revision = record['session'], record['world_revision']
        row = {key: record[key] for key in ('session', 'sequence', 'time', 'world_revision')}
        row['command_sha256'] = sha256(record['command'].encode())
        row['classification'] = 'unavailable'
        if revision not in worlds:
            row['reason'] = 'world revision is not publicly available'
        else:
            previous = sessions.get(session)
            if previous and previous[0] == revision:
                computer = previous[1].fork()
            else:
                computer = ReadComputer(worlds[revision], parser)
                if previous:
                    computer.cwd = previous[1].cwd
                    computer.variables = copy.deepcopy(previous[1].variables)
                    computer.status = previous[1].status
            if computer.cwd not in computer.dirs:
                row['reason'] = 'session directory is unavailable in this revision'
            else:
                result = computer.run(record['command'])
                if not result.exit_code:
                    row['classification'] = 'replayed'
                    sessions[session] = (revision, computer)
                elif result.stderr.startswith(('computer: unsupported form:', 'computer: refused form:', 'Permission denied:', 'replay: read-only command refused', 'bash:')):
                    row['classification'] = 'refused'
                    # Preserve the named listing contract, but do not echo other
                    # rejected input or paths into diagnostics.
                    if result.stderr != ('computer: refused form: ls -la; '
                                         'host metadata and .git are outside the imported content world\n'):
                        result.stdout, result.stderr = '', 'replay: read-only command refused\n'
                else:
                    row['classification'] = 'failed'
                    result.stdout, result.stderr = '', 'replay: read failed\n'
                    sessions[session] = (revision, computer)
                row['result'] = result.json()
        totals[row['classification']] += 1
        rows.append(row)
    return dict(version=1, inputs=dict(
        records=dict(sha256=sha256(records_data), bytes=len(records_data)),
        allowlist=dict(sha256=sha256(allowlist_data), bytes=len(allowlist_data)),
        parser=dict(sha256=sha256(parser_data), bytes=len(parser_data)), worlds=hashes),
        requests=rows, totals=totals)


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument('records', type=Path)
    cli.add_argument('allowlist', type=Path)
    args = cli.parse_args()
    try:
        result = replay(args.records.read_bytes(), args.allowlist.read_bytes(), args.allowlist.parent)
    except (OSError, ValueError, TypeError, KeyError, Failure):
        # Host file names and invalid input text are intentionally absent.
        print('replay: invalid or unavailable trusted input', file=sys.stderr)
        return 2
    print(json.dumps(result, indent=2, ensure_ascii=False))
    return 0


if __name__ == '__main__':
    sys.exit(main())
