#!/usr/bin/env python3
"""A small real-Git/frozen-transcript regression for all scorer partitions."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from computer import Computer
from score import (digest, score, Inputs, replay_coverage, request_id,
                   classify_request, classify_requests, CATEGORIES)


PARSER = Path(os.environ.get('COMPUTER_PARSER', str(Path(__file__).parent/'parser/parse'))).resolve()
TEST_TMP = Path(os.environ.get('TMPDIR', str(Path(__file__).parent/'.test-tmp')))
TEST_TMP.mkdir(parents=True, exist_ok=True)


class RequestClassification(unittest.TestCase):
    def setUp(self):
        self.good = dict(stdout='alpha\n', stderr='', exit_code=0)
        self.refused = dict(stdout='', stderr='computer: refused form: ls -la; no metadata\n', exit_code=2)
        self.denied = dict(stdout='', stderr='Permission denied: sealed-write\n', exit_code=126)

    def request(self, index=0, **fields):
        return dict(id=request_id('fixture/session', index), actual=self.good,
                    expected=self.good) | fields

    def test_stable_occurrence_ids(self):
        self.assertEqual(request_id('fixture/session', 0), request_id('fixture/session', 0))
        self.assertNotEqual(request_id('fixture/session', 0), request_id('fixture/session', 1))
        self.assertNotEqual(request_id('fixture/session', 0), request_id('other/session', 0))
        for session, index in [('', 0), ('s', -1), ('s', True)]:
            with self.assertRaises(ValueError):
                request_id(session, index)

    def test_categories_and_mixed_totals(self):
        requests = [self.request(0), self.request(1, actual=self.refused, refusal=self.refused['stderr']),
                    self.request(2, actual=self.denied),
                    self.request(3, actual=None, unavailable='pinned world absent'),
                    self.request(4, actual=dict(self.good, stdout='beta\n'))]
        report = classify_requests(requests, [r['id'] for r in requests])
        self.assertEqual([r['status'] for r in report['requests']], list(CATEGORIES))
        self.assertEqual(report['counts'], dict.fromkeys(CATEGORIES, 1))
        self.assertEqual(report['total'], 5)
        self.assertEqual(sum(report['counts'].values()), 5)
        # The original input records are retained; no unavailable success is invented.
        self.assertIsNone(report['requests'][3]['actual'])
        self.assertEqual([r['id'] for r in report['requests']], [r['id'] for r in requests])
        nonzero = dict(stdout='', stderr='missing file\n', exit_code=1)
        self.assertEqual(classify_request(self.request(actual=nonzero, expected=nonzero))['status'], 'match')
        self.assertEqual(report['requests'][0]['first_difference'], None)
        self.assertEqual(report['requests'][3]['attribution']['responsible'], 'input')
        self.assertEqual(report['requests'][4]['attribution']['responsible'], 'unknown')
        # Both omitted results and explicit unavailable references retain their row.
        for fields in [dict(actual=None), dict(expected=None), dict(unavailable='world absent')]:
            self.assertEqual(classify_request(self.request(**fields))['status'], 'unavailable')

    def test_denominator_and_duplicate_ids_are_rejected(self):
        a, b = self.request(0), self.request(1)
        for requests, ids, reason in [([a], [a['id'], b['id']], 'denominator'),
                                     ([a, b], [a['id']], 'denominator'),
                                     ([a], [b['id']], 'denominator'),
                                     ([a, a], [a['id'], b['id']], 'duplicate'),
                                     ([a, b], [a['id'], a['id']], 'duplicate')]:
            with self.subTest(reason=reason), self.assertRaisesRegex(ValueError, reason):
                classify_requests(requests, ids)

    def test_refusal_and_denial_never_count_as_matches(self):
        for result, status in [(self.refused, 'refusal'), (self.denied, 'policy-denied')]:
            r = self.request(actual=result, expected=result)
            report = classify_requests([r], [r['id']])
            self.assertEqual(report['counts']['match'], 0)
            self.assertEqual(report['counts'][status], 1)
            with self.assertRaisesRegex(ValueError, 'status is derived'):
                classify_request(dict(r, status='match'))
        # A named refusal is a contract, not an exemption for any nonzero error.
        for result in [self.good, dict(self.refused, stderr='other\n')]:
            self.assertEqual(classify_request(self.request(actual=result,
                             refusal=self.refused['stderr']))['status'], 'mismatch')
        for result in [dict(self.refused, stdout='before\n'), dict(self.refused, exit_code=0)]:
            self.assertEqual(classify_request(self.request(actual=result,
                             refusal=self.refused['stderr']))['status'], 'refusal')
        broken = classify_request(self.request(refusal=self.refused['stderr']))
        self.assertIsNone(broken['first_difference'])  # actual equals Bash, but violates the refusal contract
        self.assertEqual(broken['refusal_difference']['field'], 'stderr')
        unsupported = dict(self.refused, stderr='computer: unsupported form: x; use help\n')
        self.assertEqual(classify_request(self.request(actual=unsupported))['status'], 'refusal')
        # A plain shell error/status does not establish a policy denial.
        self.assertEqual(classify_request(self.request(actual=dict(self.denied, stderr='error\n')))['status'], 'mismatch')
        parser_error = dict(stdout='', stderr='computer: parser unavailable; build the parser as described in README\n', exit_code=75)
        self.assertEqual(classify_request(self.request(actual=parser_error))['status'], 'mismatch')

    def test_offline_report_cli(self):
        with tempfile.TemporaryDirectory(prefix='request-report-', dir=TEST_TMP) as directory:
            root = Path(directory)
            request = self.request(actual=dict(self.good, stdout='alpha\r\n'))
            source, output = root/'requests.json', root/'report.json'
            source.write_text(json.dumps(dict(request_ids=[request['id']], requests=[request])))
            completed = subprocess.run([os.sys.executable, '-B', str(Path(__file__).with_name('score.py')),
                                        '--requests', str(source), '--output', str(output)],
                                       capture_output=True, text=True)
            self.assertEqual(completed.returncode, 0, completed.stderr)
            report = json.loads(output.read_text())
            self.assertEqual(report['counts']['mismatch'], 1)
            self.assertEqual(report['requests'][0]['actual']['stdout'], 'alpha\r\n')

    def test_refusal_survives_compound_request_results(self):
        world = dict(version=1, files={'note': 'alpha\n'},
                     listing_mode='content-only')
        diagnostic = ('computer: refused form: ls -la; host metadata and .git '
                      'are outside the imported content world\n')
        for command in ['ls -la; echo done', 'echo before; ls -la',
                        'cat missing; ls -la; echo done',
                        'ls -la || echo done', 'ls -la | cat']:
            actual = Computer(world, PARSER).run(command).json()
            self.assertIn(diagnostic, actual['stderr'])
            for expected in [self.good, actual]:
                for named in [{}, {'refusal': diagnostic}]:
                    with self.subTest(command=command, expected=expected, named=named):
                        request = self.request(actual=actual, expected=expected, **named)
                        report = classify_requests([request], [request['id']])
                        self.assertEqual(report['counts'], dict.fromkeys(CATEGORIES, 0) | {'refusal': 1})
                        row = report['requests'][0]
                        self.assertEqual(row['actual'], actual)
                        self.assertIsNone(row['refusal_difference'])
                        if expected is actual:
                            self.assertIsNone(row['first_difference'])
                        else:
                            self.assertIsNotNone(row['first_difference'])

    def test_policy_denial_survives_compound_request_results(self):
        world = dict(version=1, files={'note': 'alpha\n'}, sealed=['note'],
                     listing_mode='content-only')
        for command in ['echo changed > note; echo done',
                        'echo before; echo changed > note',
                        'cat missing; echo changed > note; echo done',
                        'echo changed > note || echo done',
                        'echo changed > note | cat',
                        'ls -la; echo changed > note; echo done',
                        'echo changed > note; ls -la; echo done']:
            actual = Computer(world, PARSER).run(command).json()
            self.assertIn('Permission denied: sealed\n', actual['stderr'])
            for expected in [self.good, actual]:
                with self.subTest(command=command, expected=expected):
                    request = self.request(actual=actual, expected=expected)
                    report = classify_requests([request], [request['id']])
                    self.assertEqual(report['counts'], dict.fromkeys(CATEGORIES, 0) | {'policy-denied': 1})
                    self.assertEqual(report['requests'][0]['actual'], actual)

    def test_diagnostic_requires_a_line_prefix_in_stderr(self):
        for diagnostic, status in [(self.refused['stderr'], 'refusal'),
                                   (self.denied['stderr'], 'policy-denied'),
                                   ('computer: unsupported form: x; use help\n', 'refusal')]:
            with self.subTest(diagnostic=diagnostic):
                mixed = dict(stdout='done\n', stderr='ordinary error\n' + diagnostic, exit_code=0)
                self.assertEqual(classify_request(self.request(actual=mixed, expected=mixed))['status'], status)
                for result in [dict(mixed, stderr='quoted: ' + diagnostic),
                               dict(mixed, stdout=diagnostic, stderr='')]:
                    self.assertEqual(classify_request(self.request(actual=result, expected=result))['status'], 'match')
                wrong_name = dict(mixed, stderr=diagnostic.rstrip('\n') + ' extra\n')
                if status == 'refusal':
                    row = classify_request(self.request(actual=wrong_name, refusal=diagnostic))
                    self.assertEqual(row['status'], 'mismatch')
                    self.assertEqual(row['refusal_difference']['field'], 'stderr')

    def test_exact_first_difference_and_evidence_attribution(self):
        for changes, field in [(dict(stdout='alpha'), 'stdout'), (dict(stdout='alpha\r\n'), 'stdout'),
                               (dict(stderr='error\n', exit_code=1), 'stderr'), (dict(exit_code=1), 'exit_code')]:
            actual = dict(self.good, **changes)
            row = classify_request(self.request(actual=actual))
            self.assertEqual(row['status'], 'mismatch')
            self.assertEqual(row['first_difference'], dict(field=field, actual=actual[field], expected=self.good[field]))
            self.assertEqual(row['attribution']['responsible'], 'unknown')
        for responsible, reason in [('computer', 'Pinned Bash reference on the same world differs.'),
                                    ('model', 'Recorded command omitted the required wal_checkpoint.'),
                                    ('input', 'Recorded grant differs from the reference grant.')]:
            annotation = dict(responsible=responsible, reason=reason)
            row = classify_request(self.request(actual=dict(self.good, exit_code=1), attribution=annotation))
            self.assertEqual(row['attribution'], annotation)
        for changes in [dict(actual=dict(self.good, exit_code=True)), dict(actual={'stdout': ''}),
                        dict(attribution=dict(responsible='guess', reason='unproven'))]:
            with self.assertRaises(ValueError):
                classify_request(self.request(**changes))

    def test_hidden_substitution_decisions_survive_exact_bash_matches(self):
        world = dict(version=1, files={'note': 'alpha\n'}, sealed=['note'],
                     listing_mode='content-only')
        cases = [
            ('echo "$(ls -la >/dev/null 2>&1; echo done)"', 'refusal'),
            ('echo "$(ls -la | cat >/dev/null; echo done)"', 'refusal'),
            ('echo "$(echo "$(ls -la >/dev/null 2>&1; echo inner)"; echo done)"', 'refusal'),
            ('echo "$(echo changed > note; echo done)"', 'policy-denied'),
            ('echo "$(ls -la >/dev/null 2>&1; echo changed > note; echo done)"', 'policy-denied'),
            ('echo "$(sed -x note >/dev/null 2>&1; echo done)"', 'refusal'),
        ]
        with tempfile.TemporaryDirectory(prefix='hidden-decisions-', dir=TEST_TMP) as directory:
            root = Path(directory)
            (root/'note').write_text(world['files']['note'])
            computer = Computer(world, PARSER)
            for index, (command, status) in enumerate(cases):
                with self.subTest(command=command):
                    result = computer.run(command)
                    bash = subprocess.run(['bash', '--noprofile', '--norc', '-c', command],
                                          cwd=root, capture_output=True, text=True)
                    expected = dict(stdout=bash.stdout, stderr=bash.stderr, exit_code=bash.returncode)
                    self.assertEqual(result.json(), expected)
                    recording = result.recording()
                    # Exercise JSON transport, as used by offline reports.
                    recording = json.loads(json.dumps(recording))
                    request = self.request(index, **recording, expected=expected)
                    report = classify_requests([request], [request['id']])
                    self.assertEqual(report['counts']['match'], 0)
                    self.assertEqual(report['counts'][status], 1)
                    row = report['requests'][0]
                    self.assertIsNone(row['first_difference'])
                    self.assertEqual(row['actual'], expected)
                    self.assertEqual(row['decisions'], recording['decisions'])
                    refusal = next((e['diagnostic'] for e in recording['decisions']
                                    if e['status'] == 'refusal'), None)
                    if status == 'refusal':
                        self.assertEqual(classify_request(dict(request, refusal=refusal))['status'], status)
                        self.assertEqual(classify_request(dict(request, refusal='wrong\n'))['status'], 'mismatch')
            self.assertEqual(computer.run('echo clean').decisions, [])
            # Previous results are immutable snapshots of their own request.
            self.assertTrue(result.decisions)
            self.assertEqual(computer.files, world['files'])

    def test_recording_cli_retains_hidden_refusal(self):
        with tempfile.TemporaryDirectory(prefix='recording-', dir=TEST_TMP) as directory:
            root = Path(directory)
            world, recording, output = root/'world.json', root/'recording.json', root/'report.json'
            world.write_text(json.dumps(dict(version=1, files={}, listing_mode='content-only')))
            result = subprocess.run([os.sys.executable, str(Path(__file__).with_name('computer.py')),
                                     '--record', str(recording), str(world),
                                     'echo "$(ls -la >/dev/null 2>&1; echo done)"'],
                                    capture_output=True, text=True)
            self.assertEqual((result.stdout, result.stderr, result.returncode), ('done\n', '', 0))
            request = self.request(**json.loads(recording.read_text()),
                                   expected=dict(stdout='done\n', stderr='', exit_code=0))
            manifest = root/'requests.json'
            manifest.write_text(json.dumps(dict(request_ids=[request['id']], requests=[request])))
            subprocess.run([os.sys.executable, str(Path(__file__).with_name('score.py')),
                            '--requests', str(manifest), '--output', str(output)], check=True,
                           capture_output=True, text=True)
            self.assertEqual(json.loads(output.read_text())['counts']['refusal'], 1)

    def test_decisions_are_authoritative_and_validated(self):
        # A command printing a diagnostic is not an interpreter decision.
        world = dict(version=1, files={})
        for command in ["echo 'Permission denied: quoted' >&2",
                        "echo 'computer: refused form: quoted' >&2",
                        "echo \"$(echo 'Permission denied: quoted' >&2; false)\"",
                        "echo \"$(echo 'computer: refused form: quoted' >&2; false)\""]:
            with self.subTest(command=command):
                result = Computer(world, PARSER).run(command)
                self.assertEqual(result.decisions, [])
                row = classify_request(self.request(**result.recording(), expected=result.json()))
                self.assertEqual(row['status'], 'match')
        for decisions in [None, {}, ['refusal'], [dict(status='match', diagnostic='x')],
                          [dict(status='refusal', diagnostic='')]]:
            with self.subTest(decisions=decisions), self.assertRaises(ValueError):
                classify_request(self.request(decisions=decisions))

class ReplayRegression(unittest.TestCase):
    def test_missing_whole_transcript_is_reported_separately(self):
        parser = PARSER
        with tempfile.TemporaryDirectory(prefix='missing-transcript-', dir=TEST_TMP) as directory:
            root = Path(directory)
            corpus = root/'lanekit/conformance'
            corpus.mkdir(parents=True)
            for name in ('whole.py', 'replay.py', 'census.py', 'transcript_reader.py'):
                (corpus/name).write_bytes((Path(__file__).parent/'conformance'/name).read_bytes())
            evidence = root/'evidence'
            evidence.mkdir()
            def write(path, value):
                path.write_text(json.dumps(value)+'\n')
                return digest(path.read_bytes())
            key = digest(b'fixture/missing.jsonl')
            entry = dict(file_key=key, bytes=100, sha256=digest(b'original'), card='pm')
            sample_hash = write(evidence/'session-sample.json', dict(source=dict(sample_files=[entry])))
            write(evidence/'replay-inputs.json', dict(public_repository='absent', sessions={}, repositories={}))
            coverage_hash = write(evidence/'coverage.json', dict(source=dict(sample_files=[entry]),
                                  cards=dict(all=dict(calls=1), pm=dict(calls=1))))
            (root/'lanekit/spec').mkdir()
            (root/'lanekit/spec/AGENTOS-BASH.md').write_text(coverage_hash)
            expected = dict(stdout='alpha\n', stderr='', exit_code=0)
            for prefix, count in (('', 62), ('historical-', 0), ('whole-', 1)):
                cases = [dict(id=str(i), kind='probe', command='cat note', files={'note': 'alpha\n'})
                         for i in range(count)]
                if prefix == 'whole-':
                    cases = [dict(id='original-whole', source_session=key, command_index=0)]
                case_hash = write(corpus/(prefix+'cases.json'), dict(cases=cases,
                                  audit=dict(samples={'session-sample.json': sample_hash})))
                write(corpus/(prefix+'goldens.json'), dict(cases_sha256=case_hash,
                      goldens=[dict(id=c['id'], **expected) for c in cases]))
            output = root/'result.json'
            result = subprocess.run([os.sys.executable, '-B', str(Path(__file__).with_name('score.py')),
                                     '--source', str(root), '--parser', str(parser), '--output', str(output)],
                                    capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('Unavailable frozen worlds are reported separately', result.stdout)
            recorded = json.loads(output.read_text())
            self.assertEqual((recorded['passed'], recorded['failed'], recorded['unavailable']), (62, 0, 1))
            self.assertEqual(recorded['cases'][-1], dict(id='original-whole', status='unavailable',
                                                       reason='session '+key))
            self.assertEqual(recorded['coverage']['status'], 'unavailable')
            self.assertEqual(recorded['coverage']['sessions'], [dict(session=key, card='pm',
                status='unavailable', reason='session '+key)])
            for group in ('all', 'pm'):
                self.assertEqual(recorded['coverage'][group], dict(total=1, run=0, fail_honestly=0,
                    out_of_scope=0, unavailable=1))

    def test_missing_case_is_reported_when_coverage_is_complete(self):
        parser = PARSER
        with tempfile.TemporaryDirectory(prefix='missing-case-', dir=TEST_TMP) as directory:
            root = Path(directory)
            corpus = root/'lanekit/conformance'
            corpus.mkdir(parents=True)
            for name in ('whole.py', 'replay.py', 'census.py', 'transcript_reader.py'):
                (corpus/name).write_bytes((Path(__file__).parent/'conformance'/name).read_bytes())
            evidence = root/'evidence'
            evidence.mkdir()
            (evidence/'replay-inputs.json').write_text(json.dumps(dict(
                public_repository='missing-repository', sessions={}, repositories={})))
            (evidence/'session-sample.json').write_text(json.dumps(dict(source=dict(sample_files=[]))))
            coverage = evidence/'coverage.json'
            coverage.write_text(json.dumps(dict(source=dict(sample_files=[]),
                cards=dict(all=dict(calls=0), pm=dict(calls=0)))))
            (root/'lanekit/spec').mkdir()
            (root/'lanekit/spec/AGENTOS-BASH.md').write_text(digest(coverage.read_bytes()))
            for prefix, count in (('', 63), ('historical-', 0), ('whole-', 0)):
                cases = [dict(id=str(i), kind='probe', command='cat note', files={'note': 'alpha\n'})
                         for i in range(count)]
                if cases:
                    cases[-1] = dict(id='missing-world', kind='observed', command='cat note')
                case_path = corpus/(prefix+'cases.json')
                case_path.write_text(json.dumps(dict(cases=cases, commit='0123456')))
                (corpus/(prefix+'goldens.json')).write_text(json.dumps(dict(
                    cases_sha256=digest(case_path.read_bytes()),
                    goldens=[dict(id=c['id'], stdout='alpha\n', stderr='', exit_code=0) for c in cases])))
            output = root/'result.json'
            result = subprocess.run([os.sys.executable, '-B', str(Path(__file__).with_name('score.py')),
                                     '--source', str(root), '--parser', str(parser), '--output', str(output)],
                                    capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('Unavailable frozen worlds are reported separately', result.stdout)
            recorded = json.loads(output.read_text())
            self.assertEqual((recorded['passed'], recorded['failed'], recorded['unavailable']), (62, 0, 1))
            self.assertEqual(recorded['coverage']['status'], 'complete')
            self.assertEqual(recorded['cases'][-1], dict(id='missing-world', status='unavailable',
                reason=str(evidence/'missing-repository')))

    def test_missing_coverage_is_reported_when_all_cases_pass(self):
        parser = PARSER
        with tempfile.TemporaryDirectory(prefix='missing-coverage-', dir=TEST_TMP) as directory:
            root = Path(directory)
            corpus = root/'lanekit/conformance'
            corpus.mkdir(parents=True)
            for name in ('whole.py', 'replay.py', 'census.py', 'transcript_reader.py'):
                (corpus/name).write_bytes((Path(__file__).parent/'conformance'/name).read_bytes())
            # A fully available small corpus isolates the missing coverage input.
            for prefix, count in (('', 63), ('historical-', 0), ('whole-', 0)):
                cases = [dict(id=str(i), kind='probe', command='cat note', files={'note': 'alpha\n'})
                         for i in range(count)]
                case_path = corpus/(prefix+'cases.json')
                case_path.write_text(json.dumps(dict(cases=cases)))
                (corpus/(prefix+'goldens.json')).write_text(json.dumps(dict(
                    cases_sha256=digest(case_path.read_bytes()),
                    goldens=[dict(id=c['id'], stdout='alpha\n', stderr='', exit_code=0) for c in cases])))
            output = root/'result.json'
            result = subprocess.run([os.sys.executable, '-B', str(Path(__file__).with_name('score.py')),
                                     '--source', str(root), '--parser', str(parser), '--output', str(output)],
                                    capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('Unavailable frozen worlds are reported separately', result.stdout)
            recorded = json.loads(output.read_text())
            self.assertEqual((recorded['passed'], recorded['failed'], recorded['unavailable']), (63, 0, 0))
            self.assertEqual(recorded['coverage'], dict(status='unavailable', all=None, pm=None,
                                                      reason=str(root/'evidence/coverage.json')))

    def test_unavailable_sessions_do_not_hide_recoverable_calls(self):
        parser = PARSER
        with tempfile.TemporaryDirectory(prefix='partial-replay-', dir=TEST_TMP) as directory:
            root = Path(directory)
            corpus = root/'lanekit/conformance'
            corpus.mkdir(parents=True)
            for name in ('whole.py', 'replay.py', 'census.py', 'transcript_reader.py'):
                (corpus/name).write_bytes((Path(__file__).parent/'conformance'/name).read_bytes())
            evidence = root/'evidence'
            evidence.mkdir()
            repo = root/'repository'
            repo.mkdir()
            env = dict(os.environ, GIT_AUTHOR_NAME='Bryan Ehrlich', GIT_AUTHOR_EMAIL='ehrlich.bryan@gmail.com',
                       GIT_COMMITTER_NAME='Bryan Ehrlich', GIT_COMMITTER_EMAIL='ehrlich.bryan@gmail.com',
                       GIT_CONFIG_GLOBAL='/dev/null', GIT_CONFIG_NOSYSTEM='1')
            def git(*args):
                return subprocess.check_output(['git', '-C', str(repo), *args], env=env,
                                               stderr=subprocess.DEVNULL).decode().strip()
            git('init', '-q')
            (repo/'note').write_text('alpha\n')
            git('add', 'note')
            git('-c', 'core.hooksPath=/dev/null', 'commit', '-qm', 'Create a partial replay fixture.')
            revision = git('rev-parse', 'HEAD')
            def write(path, value):
                path.write_text(json.dumps(value)+'\n')
                return digest(path.read_bytes())
            entries, sessions = [], {}
            for name, card, commit, commands in [
                ('no-commit', 'pm', None, ['cat note']),
                ('unresolved', 'pm', '0'*40, ['cat note']),
                ('missing-transcript', 'pm', revision, ['cat note']),
                ('recoverable', 'pm', revision, ['cat note', 'python3 -c pass', None]),
                ('other', 'other', revision, ['cat note'])]:
                relative = 'fixture/'+name+'.jsonl'
                key = digest(relative.encode())
                records = [dict(type='session_meta', payload=dict(cwd='/recorded',
                           git=dict(commit_hash=commit) if commit else {}))]
                records.extend(dict(type='response_item', payload=dict(type='function_call', name='exec_command',
                    arguments=json.dumps(dict(cmd=command)))) for command in commands)
                data = ''.join(json.dumps(r)+'\n' for r in records).encode()
                entries.append(dict(file_key=key, bytes=len(data), sha256=digest(data), card=card))
                sessions[key] = dict(path=name+'.jsonl', relative_path=relative)
                if name != 'missing-transcript':
                    (evidence/(name+'.jsonl')).write_bytes(data)
            write(evidence/'session-sample.json', dict(source=dict(sample_files=entries)))
            write(evidence/'replay-inputs.json', dict(public_repository='../repository', sessions=sessions,
                                                   repositories={'/recorded': '../repository'}))
            coverage_hash = write(evidence/'coverage.json', dict(source=dict(sample_files=entries),
                                  cards=dict(all=dict(calls=7), pm=dict(calls=6))))
            (root/'lanekit/spec').mkdir()
            (root/'lanekit/spec/AGENTOS-BASH.md').write_text(coverage_hash)
            result = replay_coverage(Inputs(root), parser)
            self.assertEqual(result['status'], 'partial')
            self.assertEqual(result['all'], dict(total=7, run=2, fail_honestly=1, out_of_scope=1, unavailable=3))
            self.assertEqual(result['pm'], dict(total=6, run=1, fail_honestly=1, out_of_scope=1, unavailable=3))
            self.assertEqual([s['status'] for s in result['sessions']],
                             ['unavailable']*3+['recoverable']*2)
            reasons = [s.get('reason', '') for s in result['sessions']]
            self.assertIn('recorded cwd/commit', reasons[0])
            self.assertIn('unrecoverable world', reasons[1])
            self.assertIn('missing-transcript.jsonl', reasons[2])
            self.assertEqual(len(result['calls']), 4)
            # The frozen conformance partitions apply the same availability rule.
            expected = dict(stdout='alpha\n', stderr='', exit_code=0)
            for prefix, cases, metadata in [
                ('', [dict(id=str(i), kind='probe', command='cat note', files={'note': 'alpha\n'})
                      for i in range(61)], {}),
                ('historical-', [dict(id='no-commit-case', command='cat note')],
                 dict(source_session=entries[0]['file_key'], commit=revision)),
                ('whole-', [dict(id='unresolved-case', source_session=entries[1]['file_key'],
                    command_index=0, commit='0'*40, command_sha256=digest(b'cat note'), cwd_sha256=digest(b''))],
                 dict(audit=dict(samples={'session-sample.json': digest((evidence/'session-sample.json').read_bytes())})))]:
                case_hash = write(corpus/(prefix+'cases.json'), dict(cases=cases, **metadata))
                write(corpus/(prefix+'goldens.json'), dict(cases_sha256=case_hash,
                      goldens=[dict(id=c['id'], **expected) for c in cases]))
            scored = score(parser, root/'result.json', root)
            self.assertEqual((scored['passed'], scored['failed'], scored['unavailable']), (61, 0, 2))
            self.assertEqual(scored['coverage'], result)
            # Missing worlds never bypass the original transcript commitments.
            transcript = evidence/'recoverable.jsonl'
            transcript.write_text(transcript.read_text().replace('cat note', 'cat nope'))
            with self.assertRaisesRegex(AssertionError, 'session prefix changed'):
                replay_coverage(Inputs(root), parser)

    def test_all_partitions_and_both_coverage_counts(self):
        parser = PARSER
        with tempfile.TemporaryDirectory(prefix='score-', dir=TEST_TMP) as directory:
            root = Path(directory)
            corpus = root/'lanekit/conformance'
            corpus.mkdir(parents=True)
            evidence = root/'evidence'
            evidence.mkdir()
            (root/'lanekit/spec').mkdir()
            # The static decoder comes from the unmodified pinned corpus.
            for name in ('whole.py', 'replay.py', 'census.py', 'transcript_reader.py'):
                (corpus/name).write_bytes((Path(__file__).parent/'conformance'/name).read_bytes())
            repo = root/'repository'
            repo.mkdir()
            env = dict(os.environ, GIT_AUTHOR_NAME='Bryan Ehrlich', GIT_AUTHOR_EMAIL='ehrlich.bryan@gmail.com',
                       GIT_COMMITTER_NAME='Bryan Ehrlich', GIT_COMMITTER_EMAIL='ehrlich.bryan@gmail.com',
                       GIT_CONFIG_GLOBAL='/dev/null', GIT_CONFIG_NOSYSTEM='1')
            def git(*args):
                return subprocess.check_output(['git', '-C', str(repo), *args], env=env, stderr=subprocess.DEVNULL).decode().strip()
            git('init', '-q')
            (repo/'note').write_text('alpha\n')
            git('add', 'note')
            git('-c', 'core.hooksPath=/dev/null', 'commit', '-qm', 'Create a replay fixture.')
            revision = git('rev-parse', 'HEAD')
            def write(path, value):
                path.write_text(json.dumps(value)+'\n')
                return digest(path.read_bytes())
            relative_path = 'fixture/session.jsonl'
            session_key = digest(relative_path.encode())
            records = [dict(type='session_meta', payload=dict(cwd='/recorded', git=dict(commit_hash=revision)))]
            for command in ('cat note', 'python3 -c pass', None):
                records.append(dict(type='response_item', payload=dict(type='function_call', name='exec_command',
                               arguments=json.dumps(dict(cmd=command)))))
            transcript = evidence/'session.jsonl'
            transcript.write_text(''.join(json.dumps(r)+'\n' for r in records))
            entry = dict(file_key=session_key, bytes=transcript.stat().st_size,
                         sha256=digest(transcript.read_bytes()), card='pm')
            sample_hash = write(evidence/'session-sample.json', dict(source=dict(sample_files=[entry])))
            extra_hash = write(evidence/'replay-session-sample.json', dict(source=dict(sample_files=[])))
            write(evidence/'replay-inputs.json', dict(public_repository='../repository',
                  repositories={'/recorded': '../repository'},
                  sessions={session_key: dict(path='session.jsonl', relative_path=relative_path)}))
            coverage_hash = write(evidence/'coverage.json', dict(source=dict(sample_files=[entry]),
                                  cards=dict(all=dict(calls=3), pm=dict(calls=3))))
            (root/'lanekit/spec/AGENTOS-BASH.md').write_text(coverage_hash)
            expected = dict(stdout='alpha\n', stderr='', exit_code=0)
            def partition(prefix, cases, goldens, **metadata):
                case_hash = write(corpus/(prefix+'cases.json'), dict(cases=cases, commit=revision, **metadata))
                write(corpus/(prefix+'goldens.json'), dict(cases_sha256=case_hash, goldens=goldens))
            public = [dict(id='public-'+str(i), kind='observed', command='cat note') for i in range(60)]
            public.append(dict(id='probe', kind='probe', command='cat note', files={'note': 'alpha\n'}))
            partition('', public, [dict(id=c['id'], **expected) for c in public])
            partition('historical-', [dict(id='historical', command='cat note')],
                      [dict(id='historical', **expected)], source_session=session_key)
            private = {k: dict(encoding='sha256', sha256=digest(expected[k].encode()), bytes=len(expected[k].encode()))
                       for k in ('stdout', 'stderr')} | dict(exit_code=0)
            partition('whole-', [dict(id='whole', source_session=session_key, command_index=0, commit=revision,
                      command_sha256=digest(b'cat note'), cwd_sha256=digest(b''))],
                      [dict(id='whole', **private)], audit=dict(samples={'session-sample.json':sample_hash,
                      'replay-session-sample.json':extra_hash}))
            result = score(parser, root/'result.json', root)
            self.assertEqual((result['passed'], result['failed'], result['unavailable']), (63, 0, 0))
            self.assertEqual(result['coverage']['status'], 'complete')
            for group in ('all', 'pm'):
                self.assertEqual(result['coverage'][group], dict(total=3, run=1, fail_honestly=1, out_of_scope=1, unavailable=0))
            # Commitments must not let stale original commands count as a pass.
            changed = json.loads((corpus/'whole-cases.json').read_text())
            changed['cases'][0]['command_sha256'] = digest(b'cat other')
            case_hash = write(corpus/'whole-cases.json', changed)
            golden = json.loads((corpus/'whole-goldens.json').read_text())
            golden['cases_sha256'] = case_hash
            write(corpus/'whole-goldens.json', golden)
            with self.assertRaisesRegex(AssertionError, 'whole command changed'):
                score(parser, root/'tampered.json', root)
            changed['cases'][0]['command_sha256'] = digest(b'cat note')
            golden['cases_sha256'] = write(corpus/'whole-cases.json', changed)
            write(corpus/'whole-goldens.json', golden)
            transcript.write_text(transcript.read_text().replace('cat note', 'cat nope'))
            with self.assertRaisesRegex(AssertionError, 'session prefix changed'):
                score(parser, root/'tampered-session.json', root)


if __name__ == '__main__':
    unittest.main()
