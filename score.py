#!/usr/bin/env python3
"""Classify offline request recordings and replay recoverable frozen worlds.

External evidence/replay-inputs.json names public_repository, sessions
({file_key: {path, relative_path}}), and repositories ({recorded cwd: local
repository}). Paths are relative to that manifest. Only hash-verified session
prefixes supply commands; model commands never run in a host shell.
"""
import argparse
from collections import Counter
import hashlib
import json
from pathlib import Path
import sys
import subprocess
from computer import Computer
from import_world import import_world


CATEGORIES = ('match', 'refusal', 'policy-denied', 'unavailable', 'mismatch')
RESULT_FIELDS = ('stdout', 'stderr', 'exit_code')


def request_id(session, index):
    """Identify an occurrence, independent of its result or command text."""
    if not isinstance(session, str) or not session or type(index) is not int or index < 0:
        raise ValueError('request ID requires a session and nonnegative index')
    return hashlib.sha256(json.dumps([session, index], ensure_ascii=False,
                                    separators=(',', ':')).encode()).hexdigest()


def first_difference(actual, expected):
    """Return the first exact difference in stdout, stderr, then exit status."""
    for field in RESULT_FIELDS:
        if actual[field] != expected[field]:
            return dict(field=field, actual=actual[field], expected=expected[field])
    return None


def _result(value):
    if not isinstance(value, dict) or set(value) != set(RESULT_FIELDS):
        raise ValueError('result requires stdout, stderr and exit_code')
    if not all(isinstance(value[k], str) for k in ('stdout', 'stderr')) or type(value['exit_code']) is not int:
        raise ValueError('result requires text streams and an integer exit_code')
    return value


def classify_request(request):
    """Classify a trusted offline recording, without executing its command.

    Missing actual/reference evidence is unavailable. Refusal and policy signals
    take precedence over equality, so neither can become a Bash match. Optional
    attribution is a trusted evidence annotation, never inferred from a mismatch.
    """
    identifier = request.get('id')
    if not isinstance(identifier, str) or not identifier:
        raise ValueError('request requires a stable id')
    if 'status' in request:
        raise ValueError('status is derived; preclassified requests are not accepted')
    actual, expected = request.get('actual'), request.get('expected')
    if actual is not None:
        _result(actual)
    if expected is not None:
        _result(expected)
    decisions = request.get('decisions', [])
    if not isinstance(decisions, list):
        raise ValueError('decisions requires a list of trusted execution events')
    for event in decisions:
        if (not isinstance(event, dict) or set(event) != {'status', 'diagnostic'} or
                event['status'] not in ('refusal', 'policy-denied') or
                not isinstance(event['diagnostic'], str) or not event['diagnostic']):
            raise ValueError('invalid execution decision')
    unavailable = request.get('unavailable')
    if unavailable is not None and (not isinstance(unavailable, str) or not unavailable):
        raise ValueError('unavailable requires an input reason')
    difference = first_difference(actual, expected) if actual is not None and expected is not None else None
    contract_difference = None
    responsible, reason = 'unknown', 'Result difference alone does not establish responsibility.'
    if unavailable or actual is None or expected is None:
        status = 'unavailable'
        responsible, reason = 'input', unavailable or 'Missing actual or reference result.'
        difference = dict(field='input', actual=None, expected=reason)
    else:
        refusal = request.get('refusal')
        if refusal is not None and (not isinstance(refusal, str) or not refusal):
            raise ValueError('refusal requires the exact expected diagnostic')
        # Sequences and pipelines can keep a failed command's diagnostic while
        # returning later output and a successful final status.
        diagnostics = actual['stderr'].splitlines(keepends=True)
        # New recordings carry authoritative execution events. Keep the stderr
        # fallback only for old recordings that predate decision capture.
        if 'decisions' in request:
            denied = any(e['status'] == 'policy-denied' for e in decisions)
            refusal_diagnostics = [e['diagnostic'] for e in decisions if e['status'] == 'refusal']
            refused = bool(refusal_diagnostics)
        else:
            denied = any(line.startswith('Permission denied: ') for line in diagnostics)
            refusal_diagnostics = diagnostics
            refused = any(line.startswith(('computer: refused form: ', 'computer: unsupported form: '))
                      for line in diagnostics)
        if denied:
            status = 'policy-denied'
            reason = 'Recorded permission denial; correctness of the policy is not established.'
        elif refusal is not None:
            status = 'refusal' if refused and refusal in refusal_diagnostics else 'mismatch'
            reason = 'Named implementation or world-grant refusal.' if status == 'refusal' else 'Expected named refusal was not observed.'
            # The refusal contract can differ even when the Bash results agree.
            if status == 'mismatch':
                if 'decisions' in request:
                    contract_difference = dict(field='decisions', actual=refusal_diagnostics, expected=[refusal])
                else:
                    contract = dict(actual, stderr=refusal)
                    contract_difference = first_difference(actual, contract)
        elif refused:
            status = 'refusal'
            reason = 'Explicit implementation or world-grant refusal.'
        elif difference is None:
            status = 'match'
            responsible, reason = 'none', 'Exact stdout, stderr and exit_code match.'
        else:
            status = 'mismatch'
    annotation = request.get('attribution')
    if annotation is not None:
        if (not isinstance(annotation, dict) or set(annotation) != {'responsible', 'reason'} or
                annotation['responsible'] not in ('computer', 'model', 'input', 'unknown') or
                not isinstance(annotation['reason'], str) or not annotation['reason'].strip()):
            raise ValueError('attribution requires a responsible party and evidence reason')
        if status != 'match' and status != 'unavailable':
            responsible, reason = annotation['responsible'], annotation['reason']
    return dict(id=identifier, status=status, first_difference=difference,
                refusal_difference=contract_difference,
                attribution=dict(responsible=responsible, reason=reason),
                actual=actual, expected=expected, decisions=decisions)


def classify_requests(requests, expected_ids):
    """Keep the committed request denominator, including unavailable requests."""
    ids = [r.get('id') for r in requests]
    if not all(isinstance(i, str) and i for i in expected_ids + ids):
        raise ValueError('request IDs must be nonempty strings')
    if len(expected_ids) != len(set(expected_ids)) or len(ids) != len(set(ids)):
        raise ValueError('duplicate request IDs')
    if len(ids) != len(expected_ids) or set(ids) != set(expected_ids):
        raise ValueError('request denominator changed')
    rows = [classify_request(r) for r in requests]
    counts = {status: sum(r['status'] == status for r in rows) for status in CATEGORIES}
    return dict(version=1, total=len(expected_ids), counts=counts, requests=rows)


class MissingInput(Exception):
    pass


def digest(data):
    return hashlib.sha256(data).hexdigest()


def load(path):
    if not path.is_file():
        raise MissingInput(str(path))
    return json.loads(path.read_text())


class Inputs:
    def __init__(self, source):
        self.source = source
        self.root = source/'evidence'
        self.sessions, self.worlds = {}, {}
        sys.path.insert(0, str(source/'lanekit/conformance'))
        import whole
        import transcript_reader
        self.decoder, self.reader = whole, transcript_reader

    def manifest(self):
        return load(self.root/'replay-inputs.json')

    def sample(self, name, expected_hash=None):
        path = self.root/name
        sample = load(path)
        if expected_hash:
            assert digest(path.read_bytes()) == expected_hash, 'frozen sample changed'
        return sample['source']['sample_files']

    def session(self, entry):
        key = entry['file_key']
        if key not in self.sessions:
            location = self.manifest()['sessions'].get(key)
            if location is None:
                raise MissingInput('session '+key)
            assert digest(location['relative_path'].encode()) == key, 'session identifier changed'
            path = (self.root/location['path']).resolve()
            if not path.is_file():
                raise MissingInput(str(path))
            assert path.stat().st_size >= entry['bytes'], 'truncated frozen session'
            assert self.reader.prefix_hash(path, entry['bytes']) == entry['sha256'], 'session prefix changed'
            meta, calls = None, []
            for row in self.reader.records(path, byte_limit=entry['bytes']):
                if not row:
                    continue
                if row.get('type') == 'session_meta':
                    meta = row['payload']
                if row.get('type') == 'response_item':
                    payload = row.get('payload', {})
                    if payload.get('type') in ('function_call', 'custom_tool_call'):
                        calls.extend(self.decoder.calls(payload))
            assert meta, 'missing session metadata'
            self.sessions[key] = meta, calls
        return self.sessions[key]

    def world(self, repo, commit):
        key = (repo, commit)
        if key not in self.worlds:
            path = (self.root/repo).resolve()
            if not path.exists():
                raise MissingInput(str(path))
            try:
                self.worlds[key] = import_world(path, commit)
            except (subprocess.CalledProcessError, ValueError) as error:
                raise MissingInput(f'unrecoverable world {repo}@{commit}: {error}') from error
        return self.worlds[key]

    def recorded(self, meta, cwd=None):
        root, commit = meta.get('cwd'), meta.get('git', {}).get('commit_hash')
        if not root or not commit:
            raise MissingInput('recorded cwd/commit')
        root = Path(root)
        location = Path(cwd) if cwd is not None else root
        if not location.is_absolute():
            location = root/location
        # Lexical only: never resolve an old host path on this machine.
        if '..' in location.parts or not location.is_relative_to(root):
            raise MissingInput('workdir outside recorded repository')
        repo = self.manifest()['repositories'].get(str(root))
        if repo is None:
            raise MissingInput('repository for recorded session')
        relative = str(location.relative_to(root))
        return self.world(repo, commit), '' if relative == '.' else relative


def execute(world, command, cwd, parser):
    computer = Computer(world, parser)
    assert cwd in computer.dirs, 'recorded cwd absent from pinned tree'
    computer.cwd = cwd
    return computer.run(command).json()


def compare(case, want, world, command, cwd, parser, private=False):
    actual = execute(world, command, cwd, parser)
    if private:
        actual = {k: dict(encoding='sha256', sha256=digest(actual[k].encode()), bytes=len(actual[k].encode()))
                  for k in ('stdout', 'stderr')} | {'exit_code': actual['exit_code']}
    return dict(id=case['id'], status='pass' if actual == want else 'fail', actual=actual, expected=want)


def replay_coverage(inputs, parser):
    coverage = load(inputs.root/'coverage.json')
    spec = (inputs.source/'lanekit/spec/AGENTOS-BASH.md').read_text()
    assert digest((inputs.root/'coverage.json').read_bytes()) in spec, 'coverage commitment changed'
    entries = inputs.sample('session-sample.json')
    assert entries == coverage['source']['sample_files'], 'coverage sample changed'
    counts = {'all': Counter(), 'pm': Counter()}
    rows, sessions = [], []
    for entry in entries:
        try:
            meta, calls = inputs.session(entry)
            inputs.recorded(meta)
        except MissingInput as error:
            sessions.append(dict(session=entry['file_key'], card=entry['card'],
                                 status='unavailable', reason=str(error)))
            continue
        sessions.append(dict(session=entry['file_key'], card=entry['card'], status='recoverable'))
        for index, (command, cwd, known) in enumerate(calls):
            status, reason = 'out_of_scope', 'dynamic command or cwd'
            if command is not None and known:
                try:
                    world, relative = inputs.recorded(meta, cwd)
                    result = execute(world, command, relative, parser)
                    status = 'run' if result['exit_code'] == 0 else 'fail_honestly'
                    reason = None
                except MissingInput as error:
                    status, reason = 'unavailable', str(error)
            counts['all'][status] += 1
            if entry['card'] == 'pm':
                counts['pm'][status] += 1
            rows.append(dict(session=entry['file_key'], index=index, card=entry['card'], status=status, reason=reason))
    for group in counts:
        missing = coverage['cards'][group]['calls'] - sum(counts[group].values())
        assert missing >= 0, 'frozen call denominator changed'
        if missing:
            assert any(s['status'] == 'unavailable' and (group == 'all' or s['card'] == 'pm')
                       for s in sessions), 'frozen call denominator changed'
            counts[group]['unavailable'] += missing
        assert sum(counts[group].values()) == coverage['cards'][group]['calls'], 'frozen call denominator changed'
    unavailable = any(s['status'] == 'unavailable' for s in sessions) or any(r['status'] == 'unavailable' for r in rows)
    return dict(status=('partial' if rows else 'unavailable') if unavailable else 'complete',
                **{group: dict(total=sum(c.values()), **{s: c[s] for s in ('run','fail_honestly','out_of_scope','unavailable')})
                   for group, c in counts.items()}, calls=rows, sessions=sessions)


def score(parser, output, source):
    corpus, inputs, rows = source/'lanekit/conformance', Inputs(source), []
    for name in ('', 'historical-', 'whole-'):
        case_path = corpus/(name+'cases.json')
        cases, goldens = load(case_path), load(corpus/(name+'goldens.json'))
        assert digest(case_path.read_bytes()) == goldens['cases_sha256'], 'corpus changed'
        expected = {r['id']: {k: v for k, v in r.items() if k != 'id'} for r in goldens['goldens']}
        exclusions = {r['id'] for r in goldens.get('exclusions', [])}
        assert len(expected) == len(goldens['goldens'])
        assert set(expected).isdisjoint(exclusions)
        assert set(expected) | exclusions == {c['id'] for c in cases['cases']}
        for case in cases['cases']:
            if case['id'] not in expected:
                continue  # Only the original frozen nondeterminism exclusions.
            try:
                command, cwd = case.get('command'), ''
                if name == 'whole-':
                    entries = [e for n, h in cases['audit']['samples'].items() for e in inputs.sample(n, h)]
                    assert len({e['file_key'] for e in entries}) == len(entries)
                    entry = next(e for e in entries if e['file_key'] == case['source_session'])
                    meta, calls = inputs.session(entry)
                    command, original_cwd, known = calls[case['command_index']]
                    assert known and command is not None
                    assert digest(command.encode()) == case['command_sha256'], 'whole command changed'
                    world, cwd = inputs.recorded(meta, original_cwd)
                    assert meta['git']['commit_hash'] == case['commit'], 'whole revision changed'
                    assert digest(cwd.encode()) == case['cwd_sha256'], 'whole cwd changed'
                elif name == 'historical-':
                    entry = next(e for e in inputs.sample('session-sample.json') if e['file_key'] == cases['source_session'])
                    meta, _ = inputs.session(entry)
                    world, _ = inputs.recorded(meta)
                    assert meta['git']['commit_hash'] == cases['commit'], 'historical revision changed'
                elif case['kind'] == 'probe':
                    world = dict(version=1, files=case.get('files', {}), directories=[''])
                else:
                    world = inputs.world(inputs.manifest()['public_repository'], cases['commit'])
                rows.append(compare(case, expected[case['id']], world, command, cwd, parser, name == 'whole-'))
            except MissingInput as error:
                rows.append(dict(id=case['id'], status='unavailable', reason=str(error)))
    try:
        coverage = replay_coverage(inputs, parser)
    except MissingInput as error:
        coverage = dict(status='unavailable', all=None, pm=None, reason=str(error))
    assert len(rows) == 63
    data = dict(total=len(rows), **{key: sum(r['status'] == status for r in rows)
                for key, status in [('passed','pass'), ('failed','fail'), ('unavailable','unavailable')]},
                baselines=dict(bash=63, mvdan=62, just_bash=32), cases=rows, coverage=coverage)
    output.parent.mkdir(parents=True, exist_ok=True)
    output.write_text(json.dumps(data, indent=2)+'\n')
    print(json.dumps({k: v for k, v in data.items() if k not in ('cases','coverage')}, indent=2))
    print('Coverage:', coverage['status'])
    return data


if __name__ == '__main__':
    p = argparse.ArgumentParser()
    p.add_argument('--parser', type=Path)
    p.add_argument('--requests', type=Path, help='offline JSON with request_ids and requests')
    p.add_argument('--output', type=Path, required=True)
    p.add_argument('--source', type=Path)
    a = p.parse_args()
    if a.requests:
        manifest = load(a.requests)
        result = classify_requests(manifest['requests'], manifest['request_ids'])
        a.output.parent.mkdir(parents=True, exist_ok=True)
        a.output.write_text(json.dumps(result, indent=2)+'\n')
        print(json.dumps(dict(total=result['total'], **result['counts']), indent=2))
        sys.exit(0)
    if not a.parser or not a.source:
        p.error('--parser and --source are required for frozen replay')
    result = score(a.parser.resolve(), a.output, a.source.resolve())
    if result['unavailable'] or result['coverage']['status'] != 'complete':
        print('Unavailable frozen worlds are reported separately; only recoverable inputs were replayed.')
