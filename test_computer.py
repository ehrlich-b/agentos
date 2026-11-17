#!/usr/bin/env python3
"""Small boundary, semantics and rollback tests for the message interpreter."""
import copy
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock
from command_definition import Definition, RG, SearchArguments
from unittest.mock import patch
from computer import Computer, Failure, main
from import_world import import_world
from replay_reads import replay, sha256
from make_world import DESK, GIT_ENV, build_repository, build_world
from world import load_world

PARSER = Path(os.environ.get('COMPUTER_PARSER',str(Path(__file__).parent/'parser/parse'))).resolve()


class WorldGrants(unittest.TestCase):
    def tiny(self, **fields):
        return dict(version=1, files={'note': 'hello\n'}, **fields)

    def git_world(self):
        world = self.tiny()
        sha = 'a' * 40
        commit = dict(sha=sha, parents=[], changed=['note'], files=dict(world['files']),
                      **{key: '' for key in ('subject', 'body', 'author', 'log', 'show',
                                            'patch', 'name_status', 'stat')})
        world['git'] = dict(head=sha, commits={sha: commit})
        return world

    def rejected(self, manifest, diagnostic):
        before = copy.deepcopy(manifest)
        # Even resolving the trusted parser must wait for grant validation.
        with patch('computer.Path.resolve', side_effect=AssertionError('host resolution')), \
                patch('computer.subprocess.run') as process, patch('computer.parse') as parse:
            with self.assertRaisesRegex(ValueError, 'WORLD.*' + diagnostic):
                Computer(manifest, '/etc/unused-parser')
            process.assert_not_called()
            parse.assert_not_called()
        self.assertEqual(manifest, before)

    def test_reference_namespaces(self):
        for field in ('files', 'directories', 'objects', 'computers', 'methods', 'sealed'):
            for key in ('/etc/passwd', '../outside', 'a/../../outside', 'bad\x00key',
                        '.', 'a/./b', 'a//b', 'a/', ''):
                if key == '' and field == 'directories':
                    continue  # Only the directory namespace has a root key.
                with self.subTest(field=field, key=key):
                    world = self.tiny()
                    world[field] = ([key] if field in ('directories', 'sealed') else
                                    {key: 'text' if field == 'files' else
                                     self.tiny() if field == 'computers' else
                                     [] if field == 'methods' else {}})
                    self.rejected(world, field)

    def test_shapes_and_text_values(self):
        for manifest in (None, [], 1, True, {}, {'version': True, 'files': {}},
                         {'version': 2, 'files': {}}, {'version': 1, 'files': []}):
            with self.subTest(manifest=manifest):
                self.rejected(manifest, 'manifest')
        for field in ('directories', 'sealed', 'secrets', 'objects', 'methods', 'computers', 'git'):
            for value in (None, 'not a container', 9):
                with self.subTest(field=field, value=value):
                    self.rejected(self.tiny(**{field: value}), field)
        for value in (None, 3, True, {}, [], b'bytes', '\ud800'):
            world = self.tiny()
            world['files']['note'] = value
            with self.subTest(value=value):
                self.rejected(world, 'files')
        world = self.tiny()
        world['files'][7] = 'text'
        self.rejected(world, 'key')
        self.rejected(self.tiny(directories=[7]), 'directories')
        self.rejected(self.tiny(secrets=[{}]), 'secrets')
        self.rejected(self.tiny(listing_mode='host'), 'listing_mode')

    def test_file_directory_collisions(self):
        self.rejected(dict(version=1, files={'a': '', 'a/b': ''}), 'collision')
        self.rejected(self.tiny(directories=['note']), 'collision')
        self.rejected(self.tiny(directories=['note/child']), 'collision')

    def test_git_grants_and_consistency(self):
        changes = [
            ('missing head', lambda w, c: w['git'].update(head='b' * 40), 'head'),
            ('head type', lambda w, c: w['git'].update(head=[]), 'head'),
            ('commits type', lambda w, c: w['git'].update(commits=[]), 'commits'),
            ('sha mismatch', lambda w, c: c.update(sha='b' * 40), 'sha'),
            ('file mismatch', lambda w, c: c['files'].update(note='other'), 'head'),
            ('extra file', lambda w, c: c['files'].update(extra='other'), 'head'),
            ('missing file', lambda w, c: c['files'].clear(), 'head'),
            ('file type', lambda w, c: c.update(files={'note': 1}), 'files'),
            ('parents type', lambda w, c: c.update(parents='abc'), 'parents'),
            ('parent ref', lambda w, c: c.update(parents=['../outside']), 'parents'),
            ('changed ref', lambda w, c: c.update(changed=['/etc/passwd']), 'changed'),
            ('changed type', lambda w, c: c.update(changed={}), 'changed'),
            ('log type', lambda w, c: c.update(log=[]), 'log'),
        ]
        for label, change, diagnostic in changes:
            with self.subTest(label=label):
                world = self.git_world()
                change(world, world['git']['commits'][world['git']['head']])
                self.rejected(world, diagnostic)
        for key in ('/etc/passwd', '../outside', 'bad\x00key'):
            world = self.git_world()
            old = copy.deepcopy(next(iter(world['git']['commits'].values())))
            old.update(sha='b' * 40, files={key: 'historical'})
            world['git']['commits'][old['sha']] = old
            self.rejected(world, 'files')
        world = self.git_world()
        world['git']['commits']['../outside'] = {}
        self.rejected(world, 'commits key')
        # Pinned shallow imports may omit ancestors; their ids remain data.
        world = self.git_world()
        world['git']['commits'][world['git']['head']]['parents'] = ['b' * 40]
        self.assertEqual(load_world(world), world)

    def test_git_ancestry_requires_supplied_commits(self):
        for supplied_parent in (False, True):
            world = self.git_world()
            world['objects'] = {}
            head = world['git']['head']
            child = world['git']['commits'][head]
            child.update(parents=['b' * 40], stat='granted edge stat\n')
            if supplied_parent:
                world['git']['commits']['b' * 40] = dict(
                    child, sha='b' * 40, parents=['c' * 40], files={})
                refs = ['HEAD~2', 'HEAD^^', 'HEAD^~1', 'HEAD~3', 'c' * 40, 'ccccccc']
            else:
                refs = ['HEAD~1', 'HEAD^', 'HEAD~2', 'b' * 40, 'bbbbbbb']
            before = copy.deepcopy(world)
            c = Computer(world, PARSER)
            for ref in refs:
                for command in (f'git diff --stat {ref} HEAD',
                                f'git diff --stat HEAD {ref}', f'git show {ref}',
                                f'git ls-tree --name-only {ref}'):
                    with self.subTest(supplied_parent=supplied_parent, command=command):
                        actual = c.run(command)
                        self.assertEqual(actual.stdout, '')
                        self.assertEqual(actual.exit_code, 128)
                        self.assertIn('fatal: bad revision', actual.stderr)
            if supplied_parent:
                for ref in ('HEAD~1', 'HEAD^', 'b' * 40, 'bbbbbbb'):
                    actual = c.run(f'git diff --stat {ref} HEAD')
                    self.assertEqual((actual.stdout, actual.stderr, actual.exit_code),
                                     ('granted edge stat\n', '', 0))
            self.assertEqual(c.world, before)
            self.assertEqual(world, before)

    def test_git_root_has_no_parent(self):
        c = Computer(self.git_world(), PARSER)
        for ref in ('HEAD^', 'HEAD~1', 'HEAD~2'):
            with self.subTest(ref=ref):
                actual = c.run(f'git diff --stat {ref} HEAD')
                self.assertEqual(actual.stdout, '')
                self.assertEqual(actual.exit_code, 128)
                self.assertIn('fatal: bad revision', actual.stderr)

    def test_children_checked_before_any_command(self):
        for child in (None, {}, [], {'version': 1, 'files': {'/etc/passwd': 'bad'}},
                      self.tiny(objects={'../outside': {}}), self.tiny(directories=['/etc'])):
            with self.subTest(child=child):
                self.rejected(self.tiny(computers={'unused': child}), 'computers')
        self.rejected(self.tiny(computers={'one': self.tiny(
            computers={'two': self.tiny(directories=['../outside'])})}), 'computers')

    def test_method_grants_and_json_payloads(self):
        self.rejected(self.tiny(methods={'missing': ['get']}), 'supplied object')
        for methods in ('get', ['execute'], [None]):
            self.rejected(self.tiny(objects={'value': {}}, methods={'value': methods}), 'methods')
        for value in (object(), float('nan'), float('inf')):
            world = self.tiny(objects={'value': value})
            # Non-JSON values can lack equality after deepcopy; validate directly.
            with self.assertRaisesRegex(ValueError, 'WORLD.*JSON'):
                load_world(world)
        world = self.tiny()
        world['computers'] = {'cycle': world}
        with self.assertRaisesRegex(ValueError, 'WORLD.*cyclic'):
            load_world(world)
        self.assertIs(world['computers']['cycle'], world)

    def test_valid_dot_space_names_and_isolated_forks(self):
        world = dict(version=1, files={'.config/space name': 'hello\n', 'a..b': 'dots'},
                     directories=['empty dir/deep'], objects={'.counter/value name':
                     {'/literal': '../data', 'count': 2}},
                     methods={'.counter/value name': ['get', 'update']},
                     computers={'.child name': self.tiny()},
                     sealed=['future file'], secrets=['literal/../secret'])
        before = copy.deepcopy(world)
        c = Computer(world, PARSER)
        for command, output in [("cat '.config/space name'", 'hello\n'),
                                ("cd 'empty dir/deep'; pwd; cd /", '/empty dir/deep\n'),
                                ("query '.counter/value name' --select count", '[{"count":2}]\n'),
                                ("ssh '.child name' 'cat note'", 'hello\n')]:
            result = c.run(command)
            self.assertEqual((result.stdout, result.stderr, result.exit_code), (output, '', 0))
        fork = c.fork()
        self.assertEqual(fork.run("echo changed > '.config/space name'").exit_code, 0)
        self.assertEqual(fork.run("send '.counter/value name' update --json '{\"count\":9}'").exit_code, 0)
        fork.world['computers']['.child name']['files']['note'] = 'changed'
        self.assertIs(fork.policy_world.files, fork.files)
        self.assertEqual(c.world, before)
        self.assertEqual(world, before)
        self.assertNotEqual(fork.world, c.world)
        self.assertEqual(load_world(json.dumps(world)), world)

    def test_cli_uses_the_same_boundary_before_parsing(self):
        for serialized, diagnostic in [
                (json.dumps(self.tiny(directories=['/etc'])), 'directories'),
                (json.dumps(self.tiny(computers={'unused': None})), 'computers'),
                ('{"version":1,"files":{"a":"one","a":"two"}}', 'duplicate key'),
                ('{', 'JSON')]:
            with self.subTest(serialized=serialized), \
                    patch('sys.argv', ['computer.py', 'manifest.json', '$(invalid command']), \
                    patch('computer.Path.read_text', return_value=serialized), \
                    patch('computer.Path.resolve', side_effect=AssertionError('host resolution')), \
                    patch('computer.subprocess.run') as process, patch('computer.parse') as parse, \
                    patch('sys.stderr', new_callable=io.StringIO) as stderr:
                with self.assertRaises(SystemExit) as exit:
                    main()
                self.assertEqual(exit.exception.code, 2)
                self.assertRegex(stderr.getvalue(), 'computer: WORLD.*' + diagnostic)
                self.assertNotIn('Traceback', stderr.getvalue())
                process.assert_not_called()
                parse.assert_not_called()

class TextBoundaries(unittest.TestCase):
    FIXTURES = {'ascii': 'ab\ncd\n', 'utf8': 'é€😀\nz', 'crlf': 'a\r\nb\r\n',
                'empty': '', 'unterminated': 'one\ntwo', 'no-newline': 'é',
                'other-separators': 'a\rb\v\f\u0085\u2028\u2029c\nend'}

    def setUp(self):
        self.c = Computer(dict(version=1, files=dict(self.FIXTURES)), PARSER)

    def reference(self, tool, args, text):
        # Bytes throughout: text=True would silently normalize CRLF and cannot
        # represent the partial UTF-8 sequences that require explicit refusal.
        real = subprocess.run([tool, *args], input=text.encode('utf-8'),
                              capture_output=True, env={'PATH': '/usr/bin:/bin', 'LC_ALL': 'C'})
        self.assertEqual((real.stderr, real.returncode), (b'', 0))
        return real.stdout

    def test_byte_limits_against_real_tools(self):
        checks = refusals = 0
        for fixture, text in self.FIXTURES.items():
            size = len(text.encode('utf-8'))
            # Every cut through these tiny fixtures, plus exact/one-over,
            # negative zero, GNU head exclusions and tail's one-based +N.
            limits = sorted({str(n) for n in range(size + 2)} |
                            {'-' + str(n) for n in range(size + 2)} |
                            {'+' + str(n) for n in range(size + 2)})
            for tool in ('head', 'tail'):
                for limit in limits:
                    with self.subTest(fixture=fixture, tool=tool, limit=limit):
                        expected = self.reference(tool, ['-c', limit], text)
                        actual = self.c.run(f'{tool} -c {limit} {fixture}')
                        piped = self.c.run(f'cat {fixture} | {tool} -c {limit}')
                        self.assertEqual(piped.json(), actual.json())
                        try:
                            expected.decode('utf-8')
                        except UnicodeDecodeError:
                            refusals += 1
                            self.assertEqual(actual.exit_code, 2)
                            self.assertEqual(actual.stdout, '')
                            self.assertEqual(actual.stderr, f'computer: refused form: {tool} -c {limit}; '
                                             'byte slice is not valid UTF-8; binary output is unsupported\n')
                        else:
                            self.assertEqual((actual.stdout.encode('utf-8'), actual.stderr, actual.exit_code),
                                             (expected, '', 0))
                        checks += 1
        self.assertGreater(refusals, 0)
        print(f'Byte boundaries: {checks} real-tool comparisons; {refusals} named UTF-8 refusals.')

    def test_line_limits_against_real_tools(self):
        checks = 0
        for fixture, text in self.FIXTURES.items():
            count = text.count('\n') + int(bool(text) and not text.endswith('\n'))
            limits = sorted({str(n) for n in range(count + 2)} |
                            {'-' + str(n) for n in range(count + 2)} |
                            {'+' + str(n) for n in range(count + 2)})
            for tool in ('head', 'tail'):
                for limit in limits:
                    with self.subTest(fixture=fixture, tool=tool, limit=limit):
                        expected = self.reference(tool, ['-n', limit], text)
                        actual = self.c.run(f'{tool} -n {limit} {fixture}')
                        self.assertEqual((actual.stdout.encode('utf-8'), actual.stderr, actual.exit_code),
                                         (expected, '', 0))
                        self.assertEqual(self.c.run(f'cat {fixture} | {tool} -n {limit}').json(), actual.json())
                        checks += 1
        print(f'Line boundaries: {checks} real-tool comparisons.')

    def test_wc_counts_lf_against_real_tool(self):
        for fixture, text in self.FIXTURES.items():
            with self.subTest(fixture=fixture):
                expected = self.reference('wc', ['-l'], text)
                actual = self.c.run(f'cat {fixture} | wc -l')
                self.assertEqual((actual.stdout.encode(), actual.stderr, actual.exit_code), (expected, '', 0))
                named = self.c.run(f'wc -l {fixture}')
                self.assertEqual((named.stdout, named.stderr, named.exit_code),
                                 (expected.decode().rstrip('\n') + f' {fixture}\n', '', 0))
                # The first default wc column must use the same newline count.
                self.assertEqual(self.c.run(f'wc {fixture}').stdout.split()[0], expected.decode().strip())

    def test_refused_slice_rolls_back_redirect_and_pipeline(self):
        before = copy.deepcopy(self.c.files)
        for command in ('head -c 1 no-newline > out', 'tail -c 1 no-newline > out',
                        'echo changed > out | head -c 1 no-newline'):
            with self.subTest(command=command):
                actual = self.c.run(command)
                self.assertEqual((actual.stdout, actual.exit_code), ('', 2))
                self.assertIn('binary output is unsupported', actual.stderr)
                self.assertEqual(self.c.files, before)

    def test_unsupported_count_forms_are_named(self):
        for tool in ('head', 'tail'):
            for args in ('-n 1 -c 1', '-c 1K', '-n invalid'):
                with self.subTest(tool=tool, args=args):
                    actual = self.c.run(f'{tool} {args} ascii')
                    self.assertEqual((actual.stdout, actual.exit_code), ('', 2))
                    self.assertIn('computer: unsupported form: ' + tool, actual.stderr)


# Synthetic qualification only: two small sessions, never a day of PM usage.
LIFECYCLE_FIXTURE = dict(
    files={'README.md': 'public root\n', 'docs/note.txt': 'public note\n'},
    calls=[('pm-a', 1, '1'*40, 'cd docs'),
           ('pm-b', 1, '1'*40, 'cat README.md'),
           ('pm-a', 2, '1'*40, 'cat note.txt'),
           ('pm-a', 3, '1'*40, 'cat note.txt'),
           ('pm-b', 2, '1'*40, 'ls -la'),
           ('pm-a', 4, '0'*40, 'cat note.txt'),
           ('pm-a', 5, '1'*40, 'pwd; cd /; cat README.md'),
           ('pm-b', 3, '1'*40, 'pwd')])


def replay_git(revision, files):
    commit = dict(sha=revision, parents=[], changed=list(files), files=copy.deepcopy(files),
                  **{key: '' for key in ('subject', 'body', 'author', 'log', 'show', 'patch', 'name_status', 'stat')})
    return dict(head=revision, commits={revision: commit})


class ReadReplay(unittest.TestCase):
    def setUp(self):
        temporary = Path(__file__).resolve().parent / '.test-tmp'
        temporary.mkdir(exist_ok=True)
        self.directory = tempfile.TemporaryDirectory(prefix='read-replay-', dir=temporary)
        self.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name)
        self.revision = '1'*40
        self.world = dict(version=1, listing_mode='content-only',
                          files=LIFECYCLE_FIXTURE['files'], directories=[''], objects={},
                          git=replay_git(self.revision, LIFECYCLE_FIXTURE['files']),
                          provenance=dict(revision=self.revision))
        self.world_data = json.dumps(self.world).encode()
        (self.root/'public.json').write_bytes(self.world_data)
        self.allowlist = dict(version=1, public_repositories=['https://example.org/public'],
            worlds={self.revision: dict(public_repository='https://example.org/public',
                                       file='public.json', sha256=sha256(self.world_data))})
        self.records = [dict(session=s, sequence=n, time=f'2026-11-13T00:00:{i:02d}Z',
                             world_revision=r, command=c)
                        for i, (s, n, r, c) in enumerate(LIFECYCLE_FIXTURE['calls'])]
        Computer(self.world, PARSER)  # Trusted prebuild, outside the replay stream.
        self.parser = PARSER.with_name('parse.bin') if PARSER == Path(__file__).resolve().parent/'parser/parse' else PARSER

    def replay(self, records=None, allowlist=None):
        return replay(json.dumps(dict(version=1, records=self.records if records is None else records)).encode(),
                      json.dumps(self.allowlist if allowlist is None else allowlist).encode(), self.root, self.parser)

    def test_two_session_lifecycle(self):
        actual = self.replay()
        self.assertEqual(actual, self.replay())
        self.assertEqual(actual['totals'], dict(replayed=6, refused=1, failed=0, unavailable=1))
        rows = actual['requests']
        self.assertEqual([(r['session'], r['sequence']) for r in rows],
                         [(r['session'], r['sequence']) for r in self.records])
        self.assertEqual(rows[1]['result']['stdout'], 'public root\n')
        self.assertEqual(rows[2]['result'], rows[3]['result'])
        self.assertEqual(rows[2]['result']['stdout'], 'public note\n')
        self.assertEqual(rows[4]['result']['stderr'], 'computer: refused form: ls -la; '
                         'host metadata and .git are outside the imported content world\n')
        self.assertNotIn('result', rows[5])
        self.assertEqual(rows[6]['result']['stdout'], '/docs\npublic root\n')
        self.assertEqual(rows[7]['result']['stdout'], '/\n')
        self.assertEqual(actual['inputs']['worlds'][0]['sha256'], sha256(self.world_data))
        encoded = json.dumps(actual)
        self.assertNotIn(str(self.root), encoded)
        self.assertNotIn('public.json', encoded)
        self.assertNotIn('files', actual)
        changed = copy.deepcopy(self.records)
        changed[0]['command'] += ' '
        self.assertNotEqual(self.replay(changed)['inputs']['records'], actual['inputs']['records'])

    def test_ordering_and_contract_preflight(self):
        for change in ('duplicate', 'gap', 'backwards', 'fields', 'session', 'revision', 'time', 'bool'):
            records = copy.deepcopy(self.records)
            if change == 'duplicate': records[2]['sequence'] = 1
            if change == 'gap': records[2]['sequence'] = 3
            if change == 'backwards': records[2]['time'] = '2026-11-12T00:00:00Z'
            if change == 'fields': records[0]['cwd'] = '/private/path'
            if change == 'session': records[0]['session'] = '/private/path'
            if change == 'revision': records[0]['world_revision'] = '/private/world.json'
            if change == 'time': records[0]['time'] = 'tomorrow'
            if change == 'bool': records[0]['sequence'] = True
            with self.subTest(change=change), patch('replay_reads.ReadComputer') as computer:
                with self.assertRaises(ValueError): self.replay(records)
                computer.assert_not_called()
        with self.assertRaises(ValueError):
            replay(b'{"version":1,"version":1,"records":[]}', b'{}', self.root, PARSER)

    def test_no_host_text_execution_or_mutation(self):
        # Build the fixed parser before observing child processes.
        Computer(self.world, PARSER)
        sentinel = self.root/'host-sentinel'
        forms = [f'touch {sentinel}', 'cat /etc/passwd', 'cat /proc/self/environ',
                 'cat ../../private/secret', 'python3 -c "print(1)"', 'bash -c pwd',
                 'ssh host pwd', 'git add .', 'echo changed > README.md',
                 "sed -i 's/public/private/' README.md", 'cat <(cat README.md)',
                 'echo "$(touch host-sentinel)"', 'cd docs; touch nope',
                 "send private/object get", "query private/object", 'echo hi &']
        records = [dict(session='boundary', sequence=i+1, time=f'2026-11-13T01:00:{i:02d}Z',
                        world_revision=self.revision, command=command)
                   for i, command in enumerate(forms + ['pwd; cat README.md'])]
        real_run = subprocess.run
        def parser_only(argv, **kwargs):
            self.assertEqual(argv, [str(self.parser)])
            self.assertFalse(kwargs.get('shell', False))
            return real_run(argv, **kwargs)
        with patch('computer.subprocess.run', side_effect=parser_only) as child:
            actual = self.replay(records)
        self.assertTrue(child.called)
        self.assertFalse(sentinel.exists())
        self.assertEqual(actual['requests'][-1]['result']['stdout'], '/\npublic root\n')
        self.assertEqual(actual['totals']['replayed'], 1)
        for row in actual['requests'][:-1]:
            self.assertNotEqual(row['classification'], 'replayed')
            self.assertEqual(row['result']['stdout'], '')
        self.assertNotIn('/private/', json.dumps(actual))
        self.assertNotIn('root:', json.dumps(actual))
        self.assertEqual((self.root/'public.json').read_bytes(), self.world_data)

    def test_allowlist_hash_and_private_world_boundary(self):
        private = dict(public_repository='https://example.org/private',
                       file='/private/never-open.json', sha256='0'*64)
        self.allowlist['worlds']['0'*40] = private
        actual = self.replay()
        self.assertEqual(actual['requests'][5]['classification'], 'unavailable')
        self.assertNotIn('/private/', json.dumps(actual))
        self.assertEqual(len(actual['inputs']['worlds']), 1)
        for entry in [dict(file='../private.json'), dict(file='/private/world.json'), dict(sha256='0'*64)]:
            allowlist = copy.deepcopy(self.allowlist)
            allowlist['worlds'][self.revision].update(entry)
            with self.subTest(entry=entry), self.assertRaises(ValueError): self.replay(allowlist=allowlist)
        allowlist = copy.deepcopy(self.allowlist)
        allowlist['worlds'][self.revision]['file'] = 'private-missing.json'
        with self.assertRaisesRegex(ValueError, '^replay: world grant is unavailable$'):
            self.replay(allowlist=allowlist)
        (self.root/'escape.json').symlink_to(self.root.parent/'private.json')
        allowlist = copy.deepcopy(self.allowlist)
        allowlist['worlds'][self.revision]['file'] = 'escape.json'
        with self.assertRaises(ValueError): self.replay(allowlist=allowlist)
        for mutation in [dict(provenance=None), dict(provenance=dict(revision='0'*40)), dict(secrets=['docs/note.txt']),
                         dict(computers={'private': self.world})]:
            world = dict(self.world, **mutation)
            raw = json.dumps(world).encode()
            (self.root/'public.json').write_bytes(raw)
            allowlist = copy.deepcopy(self.allowlist)
            allowlist['worlds'][self.revision]['sha256'] = sha256(raw)
            with self.subTest(mutation=mutation), self.assertRaises(ValueError): self.replay(allowlist=allowlist)

    def test_revision_switch_preserves_cwd_and_rejects_missing_directory(self):
        next_revision = '2'*40
        for keep_directory in (False, True):
            world = dict(self.world, files=({'docs/note.txt': 'next public note\n'} if keep_directory else {'README.md': 'next\n'}),
                         git=replay_git(next_revision, {'docs/note.txt': 'next public note\n'} if keep_directory else {'README.md': 'next\n'}), provenance=dict(revision=next_revision))
            raw = json.dumps(world).encode()
            (self.root/'next.json').write_bytes(raw)
            allowlist = copy.deepcopy(self.allowlist)
            allowlist['worlds'][next_revision] = dict(public_repository='https://example.org/public', file='next.json', sha256=sha256(raw))
            records = [self.records[0], dict(self.records[2], world_revision=next_revision)]
            actual = self.replay(records, allowlist)
            self.assertEqual(actual['requests'][1]['classification'], 'replayed' if keep_directory else 'unavailable')
            if keep_directory:
                self.assertEqual(actual['requests'][1]['result']['stdout'], 'next public note\n')

    def test_failed_read_keeps_session_state_and_refusal_is_atomic(self):
        commands = ['cd docs; grep absent note.txt', 'echo $?; pwd',
                    'cd /; git add .', 'pwd']
        records = [dict(session='failure', sequence=i+1, time=f'2026-11-13T02:00:{i:02d}Z',
                        world_revision=self.revision, command=c) for i, c in enumerate(commands)]
        actual = self.replay(records)
        self.assertEqual(actual['totals'], dict(replayed=2, failed=1, refused=1, unavailable=0))
        self.assertEqual(actual['requests'][1]['result']['stdout'], '1\n/docs\n')
        self.assertEqual(actual['requests'][3]['result']['stdout'], '/docs\n')

    def test_cli_input_errors_do_not_disclose_paths(self):
        script = Path(__file__).with_name('replay_reads.py')
        records = self.root/'records.json'
        allowlist = self.root/'allowlist.json'
        records.write_text(json.dumps(dict(version=1, records=self.records)))
        allowlist.write_text(json.dumps(self.allowlist))
        actual = subprocess.run([sys.executable, str(script), str(records), str(allowlist)],
                                capture_output=True, text=True)
        self.assertEqual(actual.returncode, 0, actual.stderr)
        self.assertEqual(json.loads(actual.stdout), self.replay())
        actual = subprocess.run([sys.executable, str(script), str(self.root/'private-missing'), str(allowlist)],
                                capture_output=True, text=True)
        self.assertEqual((actual.returncode, actual.stdout, actual.stderr),
                         (2, '', 'replay: invalid or unavailable trusted input\n'))


class ShippedWorld(unittest.TestCase):
    def setUp(self):
        self.root = Path(__file__).resolve().parent
        temporary = self.root / '.test-tmp'
        temporary.mkdir(exist_ok=True)
        self.directory = tempfile.TemporaryDirectory(prefix='shipped-world-', dir=temporary)
        self.addCleanup(self.directory.cleanup)
        self.checkout = Path(self.directory.name)
        self.head = build_repository(self.checkout)
        self.world = json.loads((self.root / 'WORLD.json').read_text())

    def computer(self, command):
        return subprocess.run([sys.executable, str(self.root / 'computer.py'),
                               str(self.root / 'WORLD.json'), command],
                              capture_output=True, text=True, check=False)

    def test_reproducible_world(self):
        self.assertEqual(self.head, self.world['git']['head'])
        self.assertEqual(build_world(), self.world)
        for key, value in DESK.items():
            self.assertEqual(self.world[key], value)

    def test_git_log_matches_real_git(self):
        real = subprocess.run(['git', 'log', '-1'], cwd=self.checkout, env=GIT_ENV,
                              capture_output=True, text=True, check=False)
        actual = self.computer('git log -1')
        self.assertEqual((real.stderr, real.returncode), ('', 0))
        self.assertEqual((actual.stdout, actual.stderr, actual.returncode),
                         (real.stdout, real.stderr, real.returncode))

    def test_ls_names_match_real_bash(self):
        real = subprocess.run(['bash', '--noprofile', '--norc', '-c', 'ls -la'],
                              cwd=self.checkout, env=GIT_ENV,
                              capture_output=True, text=True, check=False)
        actual = self.computer('ls -la')
        self.assertEqual((real.stderr, real.returncode), ('', 0))
        self.assertEqual((actual.stderr, actual.returncode), ('', 0))

        def names(output):
            return sorted(line.split(None, 8)[8] for line in output.splitlines()
                          if not line.startswith('total ') and line.split(None, 8)[8] != '.git')

        self.assertEqual(names(actual.stdout), names(real.stdout))

    def test_read_path_forms_on_shipped_world(self):
        # Compare each new text/selection form with bash on the shipped desk fixture.
        forms = ["grep -c Hello notes/hello.txt", "grep -c absent notes/hello.txt",
                 "grep -rn Hello .", "grep -rl Hello --include=*.txt . | head",
                 "grep -rl Hello --include=*.go . | head",
                 "find . -name '*.txt' | sort | head -20",
                 "cut -c1-80 notes/hello.txt | head -5", "git log --oneline -5", "git log -1 -p",
                 "git log -1 --format=%H", "git show --stat HEAD", "git ls-files | wc -l"]
        c = Computer(self.world, PARSER)
        before = copy.deepcopy(c.world)
        for form in forms:
            with self.subTest(form=form):
                real = subprocess.run(['bash', '--noprofile', '--norc', '-c', form],
                                      cwd=self.checkout, env=GIT_ENV, capture_output=True, text=True)
                actual = c.run(form)
                self.assertEqual((actual.stdout, actual.stderr, actual.exit_code),
                                 (real.stdout, real.stderr, real.returncode))
        self.assertEqual(c.world, before)
        self.assertFalse(any(m['operation'] == 'write' for m in c.messages))

    def test_content_world_long_listing_refusal(self):
        world = copy.deepcopy(self.world)
        world['listing_mode'] = 'content-only'
        actual = Computer(world, PARSER).run('ls -la')
        self.assertNotEqual(actual.exit_code, 0)
        self.assertEqual(actual.stdout, '')
        self.assertEqual(actual.stderr, 'computer: refused form: ls -la; '
                         'host metadata and .git are outside the imported content world\n')
        self.assertEqual(self.world['listing_mode'], 'virtual')
        self.assertEqual(Computer(self.world, PARSER).run('ls -la').exit_code, 0)


    def test_public_binding_preserves_reviewed_read_forms(self):
        from pm_observation import PublicReadComputer
        world = copy.deepcopy(self.world)
        world['listing_mode'] = 'content-only'
        general = Computer(world, PARSER)
        public = PublicReadComputer(world, PARSER, world['name'])
        corpus = json.loads((self.root/'conformance/read_path.json').read_text())
        before = copy.deepcopy(public.world)
        for case in corpus['cases']:
            with self.subTest(command=case['command']):
                self.assertEqual(public.run(case['command']).json(), general.run(case['command']).json())
        self.assertEqual(public.world, before)

    def test_first_parent_diff_stat(self):
        # Attach an empty parent to the shipped root snapshot. Its stored root
        # stat is the empty-tree-to-desk edge, with no host diff execution.
        world = copy.deepcopy(self.world)
        head = world['git']['head']
        parent = '0' * 40
        child = world['git']['commits'][head]
        child['parents'] = [parent]
        world['git']['commits'][parent] = dict(child, sha=parent, parents=[], files={})
        c = Computer(world, PARSER)
        actual = c.run('git diff --stat HEAD~1 HEAD')
        real = subprocess.run(['git', 'show', '--format=', '--stat', 'HEAD'],
                              cwd=self.checkout, env=GIT_ENV, capture_output=True, text=True)
        self.assertEqual((actual.stdout, actual.stderr, actual.exit_code),
                         (real.stdout, real.stderr, real.returncode))
        self.assertNotEqual(c.run('git diff --stat HEAD HEAD~1').exit_code, 0)
        child['parents'] = [parent, '1' * 40]
        self.assertNotEqual(Computer(world, PARSER).run('git diff --stat HEAD~1 HEAD').exit_code, 0)

    def test_read_path_difference_preserves_newlines_and_exit(self):
        from read_path_check import first_difference
        a = dict(stdout='one', stderr='', exit_code=0)
        b = dict(stdout='one\n', stderr='', exit_code=0)
        self.assertIn('stdout:1:', first_difference(a, b))
        self.assertIn('stdout:1:', first_difference(dict(a, stdout='one\r\n'), b))
        self.assertIn('stderr:1:', first_difference(a, dict(a, stderr='failed\n')))
        self.assertEqual(first_difference(a, dict(a, exit_code=1)), 'exit: computer=0 bash=1')


class GitOutputPolicy(unittest.TestCase):
    SECRET = 'SYNTHETIC_HISTORY_SECRET_7fa2'

    def world(self, text=None):
        text = self.SECRET if text is None else text
        files = {'public.txt': 'public control\n', 'protected.txt': text + '\n'}
        sha = 'a' * 40
        patch = 'diff --git a/protected.txt b/protected.txt\n+' + text + '\n'
        log = 'commit ' + sha + '\n\n    Safe subject\n'
        commit = dict(sha=sha, subject='Safe subject', body='', author='Public Author',
                      parents=[], files=copy.deepcopy(files), changed=['protected.txt'],
                      log=log, patch=patch, show=log + '\n' + patch,
                      stat=' protected.txt | 1 +\n', name_status='A\tprotected.txt\n')
        return dict(version=1, files=files, directories=[''], objects={},
                    secrets=[self.SECRET], git=dict(head=sha, branch='main', commits={sha: commit}))

    def denied(self, c, command, stdout=''):
        before = copy.deepcopy((c.world, c.dirs, c.revision, c.receipts))
        result = c.run(command)
        self.assertEqual(result.exit_code, 126, (command, result))
        self.assertEqual(result.stdout, stdout, command)
        self.assertNotIn(self.SECRET, result.stdout + result.stderr, command)
        self.assertIn('Permission denied:', result.stdout + result.stderr)
        self.assertEqual((c.world, c.dirs, c.revision, c.receipts), before)
        return result

    def merge_world(self, key='protected.txt', resolution=None):
        temporary = Path(os.environ.get('TMPDIR', str(Path(__file__).parent/'.test-tmp')))
        temporary.mkdir(exist_ok=True)
        directory = tempfile.TemporaryDirectory(prefix='merge-policy-', dir=temporary)
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)

        def git(*args, code=0):
            result = subprocess.run(['git', '-c', 'core.hooksPath=/dev/null',
                                     '-c', 'commit.gpgSign=false', '-C', str(root), *args],
                                    env=GIT_ENV, capture_output=True, text=True)
            self.assertEqual(result.returncode, code, result.stderr)
            return result.stdout.strip()

        git('init', '-q', '--initial-branch=main', '--object-format=sha1', '--template=')
        (root/'public.txt').write_text('public control\n')
        (root/key).write_text('base version\n')
        git('add', '.')
        git('commit', '-qm', 'Create merge fixture.')
        git('checkout', '-qb', 'side')
        (root/key).write_text('side version\n')
        git('commit', '-qam', 'Change side version.')
        git('checkout', '-q', 'main')
        (root/key).write_text('main version\n')
        git('commit', '-qam', 'Change main version.')
        git('merge', '--no-ff', 'side', code=1)
        (root/key).write_text((self.SECRET if resolution is None else resolution) + '\n')
        git('add', '.')
        git('commit', '-qm', 'Resolve merge conflict.')
        return import_world(root, git('rev-parse', 'HEAD'))

    def test_imported_merge_path_policy(self):
        world = self.merge_world()
        commit = world['git']['commits'][world['git']['head']]
        self.assertEqual(len(commit['parents']), 2)
        self.assertEqual(commit['changed'], ['protected.txt'])
        self.assertIn(self.SECRET, commit['patch'])
        # No configured secret strings: only the file's path policy can deny it.
        self.assertNotIn('secrets', world)
        commands = ['cat protected.txt', 'git show HEAD:protected.txt', 'git show',
                    'git log -1 -p', 'git log -1 --patch', 'git grep SYNTHETIC',
                    'git show --stat', 'git show --name-only', 'git log -1 --format=%H',
                    'git show 1>&2', 'git show > captured',
                    'set -o pipefail; git log -1 -p |& cat']
        for policy in ('label', 'repository'):
            c = Computer(world, PARSER)
            if policy == 'label':
                c.policy_world.file_labels['protected.txt'] = {'secret'}
            else:
                c.policy_world.pool = 'cheap'
                c.policy_world.file_repos['protected.txt'] = 'private'
            for command in commands:
                with self.subTest(policy=policy, command=command):
                    result = self.denied(c, command,
                                         'Permission denied: secrets\n' if '|&' in command
                                         and policy == 'label' else
                                         'Permission denied: cheap\n' if '|&' in command else '')
                    self.assertNotIn('protected.txt', result.stdout + result.stderr)
            result = c.run('git show HEAD:public.txt')
            self.assertEqual((result.stdout, result.stderr, result.exit_code),
                             ('public control\n', '', 0))
        # Public merge history still returns the actual stored combined patch.
        c = Computer(world, PARSER)
        for command, output in [('git show', commit['show']),
                                ('git log -1 -p', commit['log'] + '\n' + commit['patch'])]:
            with self.subTest(public=command):
                before = copy.deepcopy(c.world)
                result = c.run(command)
                self.assertEqual((result.stdout, result.stderr, result.exit_code), (output, '', 0))
                self.assertEqual(c.world, before)

    def test_legacy_merge_changed_list_and_parent_values(self):
        world = self.merge_world(resolution='resolved public bytes')
        commit = world['git']['commits'][world['git']['head']]
        # Previously imported worlds must remain safe without reimporting.
        commit['changed'] = []
        c = Computer(world, PARSER)
        c.policy_world.file_labels['protected.txt'] = {'secret'}
        for command in ['git show', 'git log -1 -p']:
            with self.subTest(command=command):
                self.denied(c, command)
        # A value removed from either parent is still an inspected read.
        for parent in commit['parents']:
            for deletion in (False, True):
                modified = copy.deepcopy(world)
                modified['secrets'] = [self.SECRET]
                modified['git']['commits'][parent]['files']['protected.txt'] = self.SECRET
                if deletion:
                    del modified['git']['commits'][modified['git']['head']]['files']['protected.txt']
                for command in ['git show', 'git log -1 -p']:
                    with self.subTest(parent=parent, deletion=deletion, command=command):
                        self.denied(Computer(modified, PARSER), command)

    def test_imported_merge_unusual_path(self):
        key = 'protected\nname.txt'
        world = self.merge_world(key=key)
        commit = world['git']['commits'][world['git']['head']]
        self.assertEqual(commit['changed'], [key])
        c = Computer(world, PARSER)
        c.policy_world.file_labels[key] = {'secret'}
        self.denied(c, 'git show')
        self.denied(c, 'git log -1 -p')

    def test_secret_bytes_api_and_cli(self):
        commands = ['cat protected.txt', 'git show HEAD:protected.txt', 'git show',
                    'git log -p', 'git grep -n SYNTHETIC', 'git show 1>&2',
                    'git show > captured', 'echo "$(git show)"',
                    'set -o pipefail; git show | cat',
                    'set -o pipefail; git show |& cat']
        world = self.world()
        temporary = Path(os.environ.get('TMPDIR', str(Path(__file__).parent/'.test-tmp')))
        temporary.mkdir(exist_ok=True)
        with tempfile.TemporaryDirectory(prefix='git-policy-', dir=temporary) as directory:
            manifest = Path(directory)/'world.json'
            manifest.write_text(json.dumps(world))
            for command in commands:
                with self.subTest(command=command):
                    expected = self.denied(Computer(world, PARSER), command,
                                           'Permission denied: secrets\n' if '|&' in command else '')
                    actual = subprocess.run([sys.executable, str(Path(__file__).with_name('computer.py')),
                                             str(manifest), command], capture_output=True, text=True)
                    self.assertEqual((actual.stdout, actual.stderr, actual.returncode),
                                     (expected.stdout, expected.stderr, 126))
                    self.assertNotIn(self.SECRET, actual.stdout + actual.stderr)

    def test_historical_content_and_deleted_paths(self):
        world = self.world()
        c = Computer(world, PARSER)
        c.files['protected.txt'] = 'now public\n'
        self.denied(c, 'git show HEAD:protected.txt')
        c = Computer(world, PARSER)
        c.files['protected.txt'] = 'now public\n'
        c.dirs.add('nested')
        self.assertEqual(c.run('cd nested').exit_code, 0)
        self.denied(c, 'git show HEAD:protected.txt')
        # The removed value survives only in the parent, not in the working tree.
        head = 'b' * 40
        parent = world['git']['head']
        old = world['git']['commits'][parent]
        child = copy.deepcopy(old)
        child.update(sha=head, parents=[parent], files={'public.txt': 'public control\n'},
                     patch='safe stored patch\n', show='safe stored show\n')
        world['git']['head'] = head
        world['git']['commits'] = {head: child, parent: old}
        world['files'] = copy.deepcopy(child['files'])
        for command in ['git show', 'git log -1 -p', 'git diff --stat HEAD~1 HEAD']:
            with self.subTest(command=command):
                self.denied(Computer(world, PARSER), command)

    def test_path_policy_and_git_reference_policy(self):
        for policy in ('label', 'repository'):
            c = Computer(self.world('harmless bytes'), PARSER)
            if policy == 'label':
                c.policy_world.file_labels['protected.txt'] = {'secret'}
            else:
                c.policy_world.pool = 'cheap'
                c.policy_world.file_repos['protected.txt'] = 'private'
            for command in ['cat protected.txt', 'git show HEAD:protected.txt', 'git show',
                            'git log -p', 'git log --format=%H', 'git grep harmless',
                            'git ls-tree --name-only HEAD', 'git ls-files']:
                with self.subTest(policy=policy, command=command):
                    self.denied(c, command)
            # Historical paths retain their labels even after worktree deletion.
            del c.files['protected.txt']
            self.denied(c, 'git show HEAD:protected.txt')
        c = Computer(self.world('harmless bytes'), PARSER)
        c.policy_world.file_labels['git/show'] = {'secret'}
        self.denied(c, 'git show HEAD:public.txt')

    def test_metadata_and_selection_content(self):
        for field, commands in [
            ('log', ['git log', 'git show -s']),
            ('subject', ['git log --oneline', 'git log --grep=absent']),
            ('body', ['git log --format=%b', 'git log --grep=absent']),
            ('author', ['git log --format=%an']),
            ('patch', ['git log -p', 'git log -S absent']),
            ('show', ['git show']), ('stat', ['git show --stat', 'git log --stat']),
            ('name_status', ['git show --name-status', 'git log --name-status'])]:
            world = self.world('harmless bytes')
            world['git']['commits'][world['git']['head']][field] = self.SECRET
            for command in commands:
                with self.subTest(field=field, command=command):
                    self.denied(Computer(world, PARSER), command)

    def test_working_tree_patch_and_public_controls(self):
        c = Computer(self.world('public version'), PARSER)
        c.files['protected.txt'] = self.SECRET + '\n'
        for command in ['git diff', 'git diff --name-only', 'git diff --check', 'git diff --quiet']:
            with self.subTest(command=command):
                self.denied(c, command)
        # Deleted original content is checked as well as the new value.
        c = Computer(self.world(), PARSER)
        c.files['protected.txt'] = 'public version\n'
        self.denied(c, 'git diff')
        c = Computer(self.world('public version'), PARSER)
        for command in ['cat public.txt', 'git show HEAD:public.txt', 'git show',
                        'git log -p', 'git log --oneline', 'git grep public', 'git diff']:
            with self.subTest(command=command):
                before = copy.deepcopy(c.world)
                result = c.run(command)
                self.assertEqual((result.stderr, result.exit_code), ('', 0))
                self.assertEqual(c.world, before)
        # A public blob remains readable even alongside a protected historical blob.
        result = Computer(self.world(), PARSER).run('git show HEAD:public.txt')
        self.assertEqual((result.stdout, result.stderr, result.exit_code), ('public control\n', '', 0))
        c = Computer(self.world('public version'), PARSER)
        c.dirs.add('nested')
        self.assertEqual(c.run('cd nested').exit_code, 0)
        result = c.run('git show HEAD:public.txt')
        self.assertEqual((result.stdout, result.stderr, result.exit_code), ('public control\n', '', 0))

    def test_cached_diff_policy_checks(self):
        for policy in ('label', 'repository', 'original-secret', 'current-secret'):
            for change in ('edit', 'delete'):
                if policy == 'current-secret' and change == 'delete':
                    continue
                c = Computer(self.world() if policy == 'original-secret'
                             else self.world('harmless bytes'), PARSER)
                if policy == 'label':
                    c.policy_world.file_labels['protected.txt'] = {'secret'}
                elif policy == 'repository':
                    c.policy_world.pool = 'cheap'
                    c.policy_world.file_repos['protected.txt'] = 'private'
                if change == 'delete':
                    del c.files['protected.txt']
                else:
                    c.files['protected.txt'] = (self.SECRET if policy == 'current-secret'
                                                else 'changed harmless bytes') + ' \n'
                for cached in ('', '--cached '):
                    for mode in ('--name-only', '--check', '--quiet', '--exit-code'):
                        command = 'git diff ' + cached + mode
                        with self.subTest(policy=policy, change=change, command=command):
                            result = self.denied(c, command)
                            self.assertNotIn('protected.txt', result.stdout + result.stderr)

    def test_cached_diff_public_controls(self):
        c = Computer(self.world('public version'), PARSER)
        for value, check_stdout, check_code in [('changed public bytes\n', '', 0),
                                               ('changed public bytes \n',
                                                'public.txt: trailing whitespace.\n', 2)]:
            c.files['public.txt'] = value
            for suffix, stdout, code in [('', '', 0), (' --quiet', '', 0),
                                         (' --name-only', 'public.txt\n', 0),
                                         (' --check', check_stdout, check_code)]:
                command = 'git diff --cached' + suffix
                with self.subTest(value=value, command=command):
                    before = copy.deepcopy(c.world)
                    result = c.run(command)
                    self.assertEqual((result.stdout, result.stderr, result.exit_code),
                                     (stdout, '', code))
                    self.assertEqual(c.world, before)


class TypedRg(unittest.TestCase):
    def setUp(self):
        self.c = Computer(dict(version=1, directories=['', 'src'], files={
            'a': 'Alpha\nbeta\nbeta\n', 'src/b.txt': 'beta\n',
            'space name': 'Alpha\n', '-dash': '--pre\n', '.hidden': 'beta\n'}), PARSER)

    def check(self, command, stdout='', code=0):
        result = self.c.run(command)
        self.assertEqual((result.stdout, result.stderr, result.exit_code), (stdout, '', code))

    def test_patterns_paths_and_terminator(self):
        for command, output in [
            ("rg '^beta$' a", 'beta\nbeta\n'),
            ("rg -F 'beta$' a", ''),
            ("rg -e Alpha 'space name'", 'Alpha\n'),
            ("rg a -e '^beta$'", 'beta\nbeta\n'),
            ("rg -n beta a src/b.txt", 'a:2:beta\na:3:beta\nsrc/b.txt:1:beta\n'),
            ("rg -e --pre -- -dash", '--pre\n'),
            ("rg -- --pre -dash", '--pre\n'),
            ("rg '' 'space name'", 'Alpha\n'),
            ("printf 'beta\\n' | rg beta", 'beta\n'),
            ("rg --hidden --glob '.hidden' beta .", '.hidden:beta\n')]:
            with self.subTest(command=command):
                self.check(command, output, int(command == "rg -F 'beta$' a"))
        self.assertEqual(RG.parse(['--', '-', 'a']).pattern, '-')
        invalid = self.c.run("rg '[' a")
        self.assertEqual(invalid.exit_code, 2)
        self.assertIn('invalid regular expression', invalid.stderr)

    def test_missing_and_invalid_values(self):
        for flag in ('-e', '-g', '--glob', '--include', '-m', '--max-count'):
            with self.subTest(flag=flag):
                result = self.c.run('rg beta ' + flag)
                self.assertEqual(result.exit_code, 2)
                self.assertIn('missing value for ' + flag, result.stderr)
        self.assertIn('missing pattern', self.c.run('rg -n').stderr)
        for value in ('no', '-1', '1.5', ''):
            result = self.c.run("rg --max-count='" + value + "' beta a")
            self.assertEqual(result.exit_code, 2)
            self.assertIn('--max-count', result.stderr)
        self.check('rg -m0 beta a', code=1)
        result = self.c.run('rg --hidden=yes beta a')
        self.assertEqual(result.exit_code, 2)
        self.assertIn('--hidden', result.stderr)

    def test_duplicates_normalize_across_aliases(self):
        args = RG.parse(['-e', 'absent', '-e', 'beta', '-m2', '--max-count=1',
                         '--glob=absent', '-g', 'a', 'a'])
        self.assertEqual(args, SearchArguments(pattern='beta', paths=('a',), max_count=1, glob='a'))
        self.check('rg -e absent -e beta -m2 --max-count=1 --glob=absent -g a a', 'beta\n')
        reverse = RG.parse(['--max-count=1', '-m2', '-g', 'absent', '--glob=a', 'beta', 'a'])
        self.assertEqual((reverse.max_count, reverse.glob), (2, 'a'))
        self.check('rg --max-count=1 -m2 -g absent --glob=a beta a', 'beta\nbeta\n')

    def test_bundles_and_attached_values(self):
        self.check('rg -niFm1 ALPHA a', '1:Alpha\n')
        self.check('rg -ni -ebeta -m 1 a', '2:beta\n')
        self.check('rg -RrE --no-heading --line-number --ignore-case Alpha a', '1:Alpha\n')
        self.check('rg -c beta a', '2\n')
        self.check('rg -l beta a', 'a\n')
        self.check('rg -q beta a', '')
        self.check('rg -Hh beta a', 'beta\nbeta\n')
        self.check('rg --files -gsrc/* src', 'src/b.txt\n')
        self.check('rg --files --hidden --glob=.hidden', '.hidden\n')
        for flag in ('-Z', '-niZ'):
            result = self.c.run('rg ' + flag + ' beta a')
            self.assertEqual(result.exit_code, 2)
            self.assertIn('-Z', result.stderr)

    def test_unsupported_flags_never_reach_native_or_host(self):
        for flag in ('--pre', '--pre-glob', '--search-zip', '--unknown', '--encoding', '-z'):
            for suffix in ('', '=sh') if flag.startswith('--') else ('',):
                with self.subTest(flag=flag, suffix=suffix):
                    with mock.patch.object(self.c, 'search_native', side_effect=AssertionError('native called')):
                        with mock.patch('computer.subprocess.run', wraps=subprocess.run) as host:
                            result = self.c.run('rg ' + flag + suffix + ' beta a')
                    self.assertEqual(result.exit_code, 2)
                    self.assertEqual(result.stdout, '')
                    self.assertIn(flag, result.stderr)
                    self.assertEqual(len(host.call_args_list), 1)
                    self.assertEqual(host.call_args.args[0], [str(self.c.parser)])
        with mock.patch('computer.subprocess.run', side_effect=AssertionError('host execution')):
            for name in ('/usr/bin/rg', 'unknown-command'):
                with self.assertRaises(Failure) as caught:
                    self.c.dispatch(name, ['beta', 'a'], '')
                self.assertEqual(caught.exception.result.exit_code, 127)

    def test_only_typed_arguments_reach_native_search(self):
        with mock.patch('computer.subprocess.run', side_effect=AssertionError('host execution')):
            with mock.patch.object(self.c, 'options', side_effect=AssertionError('untyped options')):
                with mock.patch.object(self.c, 'search', side_effect=AssertionError('grep adapter')):
                    with mock.patch.object(self.c, 'search_native', wraps=self.c.search_native) as native:
                        result = self.c.dispatch('rg', ['-nim1', 'BETA', 'a'], '')
        self.assertEqual((result.stdout, result.exit_code), ('2:beta\n', 0))
        native.assert_called_once_with('rg', SearchArguments(pattern='BETA', paths=('a',),
                                      line_number=True, ignore_case=True, max_count=1), '')
        self.assertIs(type(native.call_args.args[1].max_count), int)
        self.assertIs(type(native.call_args.args[1].line_number), bool)
        with self.assertRaises(AttributeError):
            native.call_args.args[1].max_count = 2

    def test_definition_is_closed_and_versioned(self):
        data = json.loads((Path(__file__).parent/'commands/rg.v1.json').read_text())
        for key, value in [('version', 2), ('adapter', 'host'), ('unknown_options', 'passthrough'),
                           ('duplicate_values', 'unknown')]:
            with self.subTest(key=key), self.assertRaises(ValueError):
                Definition(dict(data, **{key: value}))
        broken = copy.deepcopy(data)
        broken['options']['max_count']['type'] = 'string'
        with self.assertRaises(ValueError):
            Definition(broken)
        broken = copy.deepcopy(data)
        broken['options']['max_count']['flags'].append('-n')
        with self.assertRaises(ValueError):
            Definition(broken)
        expected = ('cat ls pwd cd head tail sed grep rg find wc sort uniq cut tr test printf echo '
                    'true false git query send transaction tee mkdir touch cp mv rm apply_patch\n')
        self.assertEqual(self.c.run('help').stdout, expected)


class NamedComputers(unittest.TestCase):
    def setUp(self):
        self.leaf = dict(version=1, files={'leaf': 'leaf text\n'})
        self.child = dict(version=1, files={'note': 'child text\n', 'private': 'CHILD_SECRET'},
                          directories=['', 'work'], objects={'counter': {'count': 2}},
                          methods={'counter': ['get', 'update']}, sealed=['note'],
                          secrets=['CHILD_SECRET'], computers={'leaf': self.leaf})
        self.world = dict(version=1, files={'parent': 'PARENT_SECRET', 'note': 'parent text\n'},
                          directories=['', 'parent-room'],
                          objects={'parent/ref': {'value': 'PARENT_SECRET'}},
                          methods={'parent/ref': ['get']}, secrets=['PARENT_SECRET'],
                          computers={'child': self.child, 'sibling': self.leaf})
        self.c = Computer(self.world, PARSER)

    def ssh(self, source, host='child'):
        import shlex
        return self.c.run('ssh ' + shlex.quote(host) + ' ' + shlex.quote(source))

    def test_only_explicit_child_grants(self):
        self.c.run('PARENT_VAR=PARENT_SECRET; cd parent-room')
        self.assertEqual(self.ssh('pwd').stdout, '/\n')
        self.assertEqual(self.ssh('cat note').json(),
                         dict(stdout='child text\n', stderr='', exit_code=0))
        self.assertEqual(self.ssh('ssh leaf "cat leaf"').stdout, 'leaf text\n')
        for source in ('cat parent', 'query parent/ref', 'send parent/ref get',
                       'ssh sibling "cat leaf"', 'ssh child "cat note"',
                       'cat /etc/passwd', 'cat ../parent'):
            with self.subTest(source=source):
                result = self.ssh(source)
                self.assertNotEqual(result.exit_code, 0)
                self.assertEqual(result.stdout, '')
                self.assertNotIn('PARENT_SECRET', result.stdout + result.stderr)
        self.assertEqual(self.ssh('echo "$PARENT_VAR:$HOME"').stdout, ':\n')
        self.assertEqual(self.ssh('ls').stdout, 'note\nprivate\nwork\n')
        self.assertEqual(self.ssh('query counter --select count').stdout, '[{"count":2}]\n')
        self.assertEqual(self.ssh('cat private').exit_code, 126)
        self.assertEqual(self.ssh('echo changed > note').exit_code, 126)
        self.assertEqual(self.c.files, self.world['files'])

    def test_bindings_are_snapshots_and_names_are_local(self):
        self.child['files']['note'] = 'caller change\n'
        self.c.world['computers']['child']['files']['note'] = 'world change\n'
        self.assertEqual(self.ssh('cat note').stdout, 'child text\n')
        self.assertEqual(self.ssh('cat leaf', 'leaf').exit_code, 255)
        for name in ('missing', 'localhost', 'user@host', '-oProxyCommand=sh'):
            with self.subTest(name=name):
                result = self.ssh('cat note', name)
                self.assertEqual(result.exit_code, 255)
                self.assertEqual(result.stdout, '')
                self.assertIn('Could not resolve hostname ' + name, result.stderr)
        other = Computer(dict(version=1, files={}, computers={'child': self.leaf}), PARSER)
        self.assertEqual(other.run('ssh child "cat leaf"').stdout, 'leaf text\n')

    def test_each_message_is_disposable(self):
        before = copy.deepcopy(self.c.world)
        result = self.ssh('echo changed > scratch; x=child; cd work; pwd; '
                          'send counter update --json \'{"count":9}\'; cat ../scratch; echo "$x"')
        self.assertEqual((result.stdout, result.stderr, result.exit_code),
                         ('/work\n{"count":9}\nchanged\nchild\n', '', 0))
        self.assertNotEqual(self.ssh('cat scratch').exit_code, 0)
        self.assertEqual(self.ssh('pwd; echo "$x"; query counter --select count').stdout,
                         '/\n\n[{"count":2}]\n')
        for count in (7, 8):
            result = self.ssh('transaction counter --if-revision 0 --json '
                              f"'[{json.dumps(dict(op='set', key='count', value=count))}]' "
                              '--request-id repeated')
            self.assertEqual((result.stderr, result.exit_code), ('', 0))
            self.assertEqual(result.stdout, '{"revision":"1","value":null}\n')
        self.assertEqual(self.ssh('query counter --select count').stdout, '[{"count":2}]\n')
        self.assertEqual(self.c.world, before)
        self.assertEqual(self.world['computers']['child'], self.child)
        # A caller's policy and control state do not become child defaults.
        self.c.policy_world.sealed.add('scratch')
        self.c.policy_world.secrets.add('child text')
        self.c.pipefail = True
        self.assertEqual(self.ssh('echo ok > scratch; cat note; false | true').exit_code, 0)
        self.assertEqual(self.ssh('cat note').stdout, 'child text\n')

    def test_rejected_manifests_fail_before_processes(self):
        cyclic = dict(version=1, files={})
        cyclic['computers'] = {'back': cyclic}
        object_cycle = {}
        object_cycle['self'] = object_cycle
        deep = dict(version=1, files={})
        for _ in range(34):
            deep = dict(version=1, files={}, computers={'next': deep})
        invalid = [None, {}, cyclic, deep, dict(version=1, files={}, objects=object_cycle)]
        for child in (None, {}, dict(version=2, files={}), dict(version=1, files={'../bad': ''}),
                      dict(version=1, files={'a': 3}), dict(version=1, files={}, directories=['/']),
                      dict(version=1, files={}, computers=[]), dict(version=1, files={}, secrets='bad'),
                      dict(version=1, files={}, objects=[]),
                      dict(version=1, files={}, methods={'ambient/ref': ['get']})):
            invalid.append(dict(version=1, files={}, computers={'unused': child}))
        invalid.append(dict(version=1, files={}, computers={'': self.child}))
        with patch('computer.subprocess.run', side_effect=AssertionError('process before validation')):
            for manifest in invalid:
                with self.subTest(manifest_type=type(manifest).__name__):
                    with self.assertRaises(ValueError):
                        Computer(manifest, PARSER)

    def test_two_argument_route_and_parse_only_processes(self):
        before = copy.deepcopy(self.c.world)
        run = subprocess.run
        def parse_only(argv, **kwargs):
            self.assertIn(argv, ([str(PARSER)], [str(PARSER), '--build']))
            self.assertFalse(kwargs.get('shell', False))
            if len(argv) == 1:
                self.assertIsInstance(json.loads(kwargs['input']), str)
                self.assertEqual(kwargs['env'], {'LANG': 'C', 'PATH': '/usr/bin:/bin'})
            return run(argv, **kwargs)
        with patch('computer.subprocess.run', side_effect=parse_only):
            self.assertEqual(self.ssh('ssh leaf "cat leaf"').stdout, 'leaf text\n')
            for source in ('python3 -c "print(1)"', 'bash -c pwd', 'cat <(echo hi)',
                           'echo changed > scratch; cat <(echo hi)'):
                self.assertNotEqual(self.ssh(source).exit_code, 0)
            for source in ('ssh', 'ssh child', 'ssh child cat note', 'ssh -p 22 child "cat note"'):
                result = self.c.run(source)
                self.assertNotEqual(result.exit_code, 0)
                self.assertIn('unsupported form: ssh arguments', result.stderr)
        self.assertEqual(self.c.world, before)
        self.assertNotEqual(self.ssh('cat scratch').exit_code, 0)

class PMObservation(unittest.TestCase):
    def setUp(self):
        from pm_observation import PublicReadComputer
        self.root = Path(__file__).resolve().parent
        self.world = json.loads((self.root/'conformance/pm_read_world.json').read_text())
        self.fixture = json.loads((self.root/'conformance/pm_read_day.json').read_text())
        self.computer = PublicReadComputer(self.world, PARSER, 'pm-public-demo')

    def test_two_calendar_days_count_each_record_and_expose_gap(self):
        from pm_observation import dry_run, render_report
        capture, report = dry_run(self.world, self.fixture, PARSER, 'pm-public-demo')
        self.assertEqual([r['id'] for r in capture['records']], ['r1','r2','r3','r4','r5','r6','r7'])
        self.assertEqual(report['total'], 7)
        self.assertEqual(report['counts'], dict(success=3, refusal=1, denial=2, error=1))
        self.assertEqual(report['by_day'], {
            '2026-11-12': dict(success=1, refusal=1, denial=1, error=0),
            '2026-11-13': dict(success=2, refusal=0, denial=1, error=1)})
        self.assertEqual(sum(sum(d.values()) for d in report['by_day'].values()), report['total'])
        self.assertEqual(report['missing_intervals'], [dict(start='2026-11-12T13:00:00Z',
                                                          end='2026-11-13T11:00:00Z')])
        self.assertEqual((report['covered_seconds'], report['window_seconds']), (7200, 86400))
        self.assertEqual(report['coverage_claim'], 'incomplete')
        self.assertIn('synthetic; no real-day claim', render_report(report))
        self.assertEqual(capture['records'][2]['stdout'], '')

    def test_public_binding_preflights_effects_and_keeps_world(self):
        before = copy.deepcopy(self.computer.world)
        for command in ['cat README.md; rm README.md', 'cat README.md > out',
                        'sed -i s/Public/Private/ README.md', 'sed -ni s/Public/Private/ README.md',
                        'git apply patch', 'send x update', 'query other', 'x=1',
                        'cat "$(cat README.md)"', 'computer other pwd', 'bash -c pwd',
                        'sort -o out README.md', 'cat /etc/passwd']:
            with self.subTest(command=command):
                result = self.computer.run(command)
                self.assertNotEqual(result.exit_code, 0)
                self.assertEqual(result.stdout, '')
                self.assertEqual(self.computer.world, before)
        self.assertFalse(any(m['operation'] == 'write' for m in self.computer.messages))
        self.assertEqual(self.computer.run('cat README.md | head -n 1').stdout,
                         'Public demonstration only.\n')
        from pm_observation import PublicReadComputer
        with self.assertRaisesRegex(ValueError, 'binding name'):
            PublicReadComputer(self.world, PARSER, 'other')

    def test_coverage_union_empty_capture_and_invalid_records(self):
        from pm_observation import daily_report, dry_run
        capture, _ = dry_run(self.world, self.fixture, PARSER, 'pm-public-demo')
        overlapping = copy.deepcopy(capture)
        overlapping['capture_intervals'].append(dict(start='2026-11-12T12:30:00Z',
                                                     end='2026-11-12T13:00:00Z'))
        self.assertEqual(daily_report(overlapping)['covered_seconds'], 7200)
        empty = dict(capture, capture_intervals=[], records=[])
        self.assertEqual(daily_report(empty)['missing_intervals'], [capture['window']])
        self.assertEqual(daily_report(empty)['total'], 0)
        full = dict(capture, capture_intervals=[capture['window']])
        self.assertEqual(daily_report(full)['covered_seconds'], 86400)
        self.assertIn('synthetic', daily_report(full)['authenticity'])
        for change, message in [({'id': 'r1'}, 'distinct'),
                                ({'timestamp': '2026-11-13T01:00:00Z'}, 'capture interval'),
                                ({'timestamp': '2026-11-13T12:00:00Z'}, 'capture interval'),
                                ({'timestamp': '2026-11-13T11:00:00'}, 'UTC offset'),
                                ({'outcome': 'unknown'}, 'unknown outcome')]:
            invalid = copy.deepcopy(capture)
            invalid['records'][-1].update(change)
            with self.subTest(change=change), self.assertRaisesRegex(ValueError, message):
                daily_report(invalid)

    def test_cli_uses_supplied_inputs_and_only_temporary_output(self):
        from pm_observation import dry_run
        # setUp prebuilds the trusted parser; the CLI must never build it itself.
        parser = self.root/'parser/parse.bin' if PARSER == self.root/'parser/parse' else PARSER
        with tempfile.TemporaryDirectory(prefix='pm-cli-', dir=os.environ.get('TMPDIR')) as directory:
            root = Path(directory)
            world, fixture = root/'caller-world.json', root/'caller-fixture.json'
            world.write_text(json.dumps(self.world))
            fixture.write_text(json.dumps(self.fixture))
            before = {p.name: p.read_bytes() for p in root.iterdir()}
            result = subprocess.run([sys.executable, '-B', str(self.root/'pm_observation.py'),
                '--dry-run', '--world', str(world), '--fixture', str(fixture),
                '--name', 'pm-public-demo', '--parser', str(parser), '--scratch', str(root)],
                text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            bundle = json.loads(result.stdout)
            expected_capture, expected_report = dry_run(self.world, self.fixture, PARSER, 'pm-public-demo')
            self.assertEqual(bundle['capture'], expected_capture)
            self.assertEqual(bundle['report'], expected_report)
            self.assertEqual({p.name: p.read_bytes() for p in root.iterdir()}, before)


class Semantics(unittest.TestCase):
    def setUp(self):
        self.world = dict(version=1,files={'a':'alpha\nbeta\nbeta\n','data.json':'{"count":2}\n'},directories=[''],
                          objects={'counter/value':{'count':2}},methods={'counter/value':['get','update']})
        self.c = Computer(self.world,PARSER)

    def check(self, command, out='', code=0):
        r = self.c.run(command)
        self.assertEqual((r.stdout,r.exit_code),(out,code),r.stderr)
        return r

    def test_text(self):
        self.check("cat a | tail -n 2 | sort | uniq -c", '      2 beta\n')
        self.check("grep -n beta a | cut -d: -f1", '2\n3\n')
        self.check("sed -n '2,3p' a", 'beta\nbeta\n')
        self.check("find . -type f -name '*.json'", './data.json\n')
        self.check("rg --files --glob '*.json'", 'data.json\n')
        self.check("false && echo skip; false || echo recovered",'recovered\n')
        self.check("x='a b'; printf '<%s>\\n' \"$x\"",'<a b>\n')
        self.check("cat <<'END'\n$literal\nEND\n",'$literal\n')
        self.check("echo alpha > out; echo beta >> out; cat < out",'alpha\nbeta\n')
        self.check("test -f a && echo yes",'yes\n')
        self.check("mkdir d; cd d; pwd; cd /",'/d\n')
        self.check("for x in alpha beta; do echo \"$x\"; done",'alpha\nbeta\n')

    def test_host_boundary(self):
        for source in ['cat /etc/passwd','cat /proc/self/environ','cat /work/secret','cat ../../etc/passwd',
                       'python3 -c "print(1)"','bash -c pwd','ssh host pwd','cat "$HOME/.ssh/id_rsa"',
                       'echo "$(cat /etc/passwd)"','echo "$(python3 -c pwd)"','/bin/cat a',
                       'git -c core.sshCommand=echo log','rg --pre=sh a','sort -o /tmp/out a',
                       'cat <(cat a)','echo hi &','eval "echo hi"']:
            with self.subTest(source=source):
                before = copy.deepcopy(self.c.files)
                r = self.c.run(source)
                self.assertNotEqual(r.exit_code,0,r)
                self.assertEqual(r.stdout,'')
                self.assertEqual(before,self.c.files)
        self.check('echo "$HOME"','\n')
        self.check('x=$(cat a); printf "%s\\n" "$x"','alpha\nbeta\nbeta\n')

    def test_long_listing(self):
        self.c.files.update({'.hidden': 'é', 'space name': 'hi'})
        self.c.dirs.add('empty')
        r = self.c.run('ls -la')
        self.assertEqual((r.stderr, r.exit_code), ('', 0))
        self.assertEqual([line.split(None, 8)[8] for line in r.stdout.splitlines()],
                         ['.', '..', '.hidden', 'a', 'data.json', 'empty', 'space name'])
        self.assertIn('-rw-r--r-- 1 world world 2 Jan  1 00:00 .hidden\n', r.stdout)
        self.check('ls -l empty', '')
        self.check('cd empty; ls -al',
                   'drwxr-xr-x 1 world world 0 Jan  1 00:00 .\n'
                   'drwxr-xr-x 1 world world 0 Jan  1 00:00 ..\n')
        self.check('cd /; ls -l "space name"',
                   '-rw-r--r-- 1 world world 2 Jan  1 00:00 space name\n')
        self.assertEqual(self.c.run('ls -l missing').exit_code, 2)
        self.assertNotEqual(self.c.run('ls --color=always').exit_code, 0)

    def test_fork_rollback_and_preflight(self):
        child = self.c.fork()
        self.assertEqual(child.run("sed -i 's/alpha/gamma/' a").exit_code,0)
        self.assertNotEqual(child.files,self.c.files)
        self.check('echo change > out | false','',1)
        self.assertNotIn('out',self.c.files)
        self.assertNotEqual(self.c.run('echo change > out; cat <(echo hi)').exit_code,0)
        self.assertNotIn('out',self.c.files)
        self.assertNotEqual(self.c.run('echo "$(echo change > out)"').exit_code,0)
        self.assertNotIn('out',self.c.files)

    def test_transaction_boundaries(self):
        self.check('echo committed > out && false', '', 1)
        self.check('cat out', 'committed\n')
        self.check('mkdir d | false', '', 1)
        self.assertNotIn('d', self.c.dirs)
        self.check("send counter/value update --json '{\"count\":9}' | false", '', 1)
        self.check('query counter/value --select count', '[{\"count\":2}]\n')
        self.assertNotEqual(self.c.run("query counter/value --where '{\"count\":2}'").exit_code, 0)

    def test_native(self):
        self.check('query counter/value --select count','[{"count":2}]\n')
        self.check("query counter/value --select missing --where '{\"count\":{\"gt\":1}}'",'[{"missing":null}]\n')
        self.check("send counter/value update --json '{\"count\":3}'",'{"count":3}\n')
        self.check('query counter/value --select count','[{"count":3}]\n')
        r = self.c.run("transaction counter/value --if-revision old --json '[]'")
        self.assertEqual(r.exit_code,75)
        self.check("transaction counter/value --if-revision 1 --json '[{\"op\":\"set\",\"key\":\"count\",\"value\":4},{\"op\":\"get\",\"key\":\"count\"}]' --request-id r",'{"revision":"2","value":4}\n')
        self.check("transaction counter/value --if-revision 1 --json '[{\"op\":\"set\",\"key\":\"count\",\"value\":4},{\"op\":\"get\",\"key\":\"count\"}]' --request-id r",'{"revision":"2","value":4}\n')
        self.assertNotEqual(self.c.run("transaction counter/value --json '[{\"op\":\"set\",\"key\":\"count\",\"value\":7},{\"op\":\"assert\",\"key\":\"count\",\"value\":8}]'").exit_code,0)
        self.check('query counter/value --select count','[{"count":4}]\n')
        self.assertNotEqual(self.c.run("query counter/value --where '{\"count\":1,\"count\":2}'").exit_code,0)

    def test_policy(self):
        self.c.policy_world.sealed.add('a')
        self.check('echo changed > a','',126)
        self.check('cat a','alpha\nbeta\nbeta\n')
        writes = [m for m in self.c.messages if m.get('operation')=='write']
        self.assertEqual(writes[0]['rule'],'sealed')

    def test_patch(self):
        self.check("apply_patch <<'PATCH'\n*** Begin Patch\n*** Update File: a\n@@\n-alpha\n+gamma\n beta\n*** End Patch\nPATCH\n")
        self.check('head -n 1 a','gamma\n')


if __name__ == '__main__':
    unittest.main()
