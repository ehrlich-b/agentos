"""Complete observed calls at recorded commits, with content-free golden commitments.

Only statically read-only, clone-relative shell calls are eligible. Raw commands,
working directories and private stdout/stderr remain in memory. SHA256 compares
exact byte streams, without normalization, while respecting transcript privacy.
"""
import argparse
from collections import Counter
import hashlib
import json
from pathlib import Path
import shlex
import subprocess
import sys
import census
import replay
import transcript_reader as reader

HERE = Path(__file__).resolve().parent
LIMIT = 24
MAX_BYTES = 2_000_000


def digest(data):
    return hashlib.sha256(data).hexdigest()


def calls(payload):
    """Decode static cmd and workdir together; never silently use session cwd."""
    name = payload.get('name', '').split('.')[-1]
    if name == 'exec':
        for name, args in reader.tool_calls(payload.get('input', '')):
            if name not in ('exec_command', 'shell_command', 'shell'):
                continue
            yield args.get('cmd'), args.get('workdir', args.get('cwd')), not any(args.get(k) is None for k in ('workdir', 'cwd') if k in args)
    elif name in ('exec_command', 'shell_command', 'shell'):
        try:
            args = json.loads(payload.get('arguments', '{}'))
        except (ValueError, TypeError):
            args = {}
        if not isinstance(args, dict): args = {}
        cmd = args.get('cmd', args.get('command'))
        if isinstance(cmd, list):
            cmd = cmd[-1] if len(cmd) >= 3 and cmd[1] in ('-c', '-lc') else None
        cwd = args.get('workdir', args.get('cwd'))
        yield cmd if isinstance(cmd, str) else None, cwd, cwd is None or isinstance(cwd, str)


def frozen_sessions(workspace):
    entries = []
    for name in ('session-sample.json', 'replay-session-sample.json'):
        entries.extend(json.loads((workspace/'evidence'/name).read_text())['source']['sample_files'])
    assert len({e['file_key'] for e in entries}) == len(entries), 'duplicate frozen sessions'
    root = Path.home()/'.codex/sessions'
    paths = {digest(str(p.relative_to(root)).encode()): p for p in root.rglob('*.jsonl')}
    for entry in entries:
        path = paths[entry['file_key']]
        assert reader.prefix_hash(path, entry['bytes']) == entry['sha256'], 'frozen transcript changed'
        rows = list(reader.records(path, byte_limit=entry['bytes']))
        meta = next((r['payload'] for r in rows if r and r.get('type') == 'session_meta'), {})
        full = []
        for row in rows:
            if row and row.get('type') == 'response_item':
                payload = row.get('payload', {})
                if payload.get('type') in ('function_call', 'custom_tool_call'):
                    decoded = list(calls(payload))
                    assert [c[0] for c in decoded] == list(census.commands(reader, payload)), 'call decoder disagreement'
                    full.extend(decoded)
        yield entry, meta, full


def source_for(workspace, meta, cwd):
    commit = meta.get('git', {}).get('commit_hash')
    if not commit or not meta.get('cwd'):
        return None, 'no-recorded-commit'
    location = Path(cwd if cwd is not None else meta['cwd'])
    if not location.is_absolute(): location = Path(meta['cwd'])/location
    location = location.resolve()
    if not any(location.is_relative_to(p) for p in (workspace.parent, workspace.parent.parent/'cache')):
        return None, 'source-outside-input-roots'
    if not location.is_dir(): return None, 'source-unavailable'
    def git(*args):
        return subprocess.run(['git', '-C', str(location), *args], capture_output=True)
    if git('cat-file', '-e', commit+'^{commit}').returncode:
        return None, 'recorded-commit-unavailable'
    top = git('rev-parse', '--show-toplevel')
    if top.returncode: return None, 'source-unavailable'
    source = Path(top.stdout.decode().strip()).resolve()
    if not any(source.is_relative_to(p) for p in (workspace.parent, workspace.parent.parent/'cache')):
        return None, 'source-outside-input-roots'
    # A tool changing to another repository cannot inherit session-start Git metadata.
    session_top = subprocess.run(['git', '-C', meta['cwd'], 'rev-parse', '--show-toplevel'], capture_output=True)
    if session_top.returncode or Path(session_top.stdout.decode().strip()).resolve() != source:
        return None, 'workdir-repository-mismatch'
    return (source, commit, str(location.relative_to(source))), None


def treesize(source, commit):
    p = subprocess.run(['git', '-C', str(source), 'ls-tree', '-rz', '--long', commit], capture_output=True, check=True)
    rows = [r.split(b'\t', 1)[0].split() for r in p.stdout.split(b'\0') if r]
    # No symlink may let a read-only utility escape the reconstructed tree.
    if any(r[0] == b'120000' for r in rows): return None
    size = sum(int(r[-1]) for r in rows if r[-1].isdigit())
    return size if size <= MAX_BYTES and len(rows) <= 500 else None


def parsed(parser, commands):
    p = subprocess.run([str(parser)], input=''.join(json.dumps(c or '')+'\n' for c in commands),
                       capture_output=True, text=True, check=True)
    return [json.loads(line) for line in p.stdout.splitlines()]


def discover(workspace):
    counts, rejected, candidates, sizes = Counter(), Counter(), [], {}
    for entry, meta, full in frozen_sessions(workspace):
        counts['sessions'] += 1
        trees = parsed(workspace/'scratch/mvdan', [c[0] for c in full])
        for index, ((command, cwd, cwd_known), tree) in enumerate(zip(full, trees)):
            counts['calls'] += 1
            if not command:
                rejected['dynamic-command'] += 1; continue
            if not cwd_known:
                rejected['dynamic-workdir'] += 1; continue
            resolved, reason = source_for(workspace, meta, cwd)
            if reason:
                rejected[reason] += 1; continue
            if not tree.get('readonly_whole'):
                rejected['opaque-code-or-unsafe-form'] += 1; continue
            source, commit, relative = resolved
            key = (source, commit)
            if key not in sizes: sizes[key] = treesize(*key)
            if sizes[key] is None:
                rejected['tree-too-large-or-symlinked'] += 1; continue
            candidates.append(({'source_session': entry['file_key'], 'command_index': index,
                'command_sha256': digest(command.encode()), 'commit': commit,
                'cwd_sha256': digest(relative.encode()), 'form': tree['form'],
                'binaries': tree['binaries'], 'pipeline': tree['pipeline'],
                'tree_bytes': sizes[key]}, source, command, relative))
    counts['eligible_whole_calls'] = len(candidates)
    # Sample distinct complete AST forms, prioritizing real pipelines and multiple
    # commands; tie-break only by stable provenance, never by output or engine score.
    candidates.sort(key=lambda c: (not bool(c[0]['pipeline']), -len(c[0]['binaries']),
                                  c[0]['tree_bytes'], c[0]['source_session'], c[0]['command_index']))
    chosen, forms = [], set()
    for candidate in candidates:
        form = candidate[0]['form']
        if form in forms: continue
        forms.add(form); chosen.append(candidate)
        if len(chosen) == LIMIT: break
    counts['sampled_whole_calls'] = len(chosen)
    assert counts['calls'] == sum(rejected.values()) + counts['eligible_whole_calls']
    return chosen, {'counts': dict(counts), 'exclusions': dict(rejected),
        'samples': {name: digest((workspace/'evidence'/name).read_bytes())
                    for name in ('session-sample.json', 'replay-session-sample.json')},
        'policy': 'At most 24 distinct full AST forms, pipelines first; read-only, clone-relative, <=2 MB/500 keys, no symlinks. No CallExpr extraction or command rewriting.'}


def commitment(result):
    # These digests commit to the entire byte streams, not stripped/trimmed text.
    assert 'infrastructure_error' not in result, 'replay infrastructure failed'
    return {k: {'encoding': 'sha256', 'sha256': digest(result[k]), 'bytes': len(result[k])}
            for k in ('stdout', 'stderr')} | {'exit_code': result['exit_code']}


def execute(workspace, source, commit, command, cwd, implementation):
    return commitment(replay.execute(source, commit, {'command': command, 'cwd': cwd, 'raw_output': True}, implementation, workspace/'scratch'))


def order_dependency(command, source, commit, cwd):
    """Two adjacent runs can accidentally agree on unsorted traversal order."""
    lexer = shlex.shlex(command, posix=True, punctuation_chars=';&|\n')
    lexer.whitespace_split = True
    lexer.whitespace = ' \t\r'
    segments, segment = [], []
    for token in lexer:
        if token and all(c in ';&|\n' for c in token):
            segments.append(segment); segment = []
        else: segment.append(token)
    segments.append(segment)
    for args in segments:
        if args[:3] == ['nice', '-n', '10']: args = args[3:]
        if args and args[0] == 'ls' and any(a.startswith('-') and any(c in a for c in ('l','t','u','c')) for a in args[1:]):
            return 'clone checkout timestamps are environment-dependent'
        if not args or args[0] != 'rg': continue
        if '--sort=path' in args or '--sortr=path' in args: continue
        rest = args[1:]
        while rest and rest[0] in ('-n', '-i', '-F', '-l', '-q', '--line-number'):
            rest = rest[1:]
        # One explicit committed regular file has a stable line order. An
        # implicit directory, multi-file search or unknown option is excluded.
        if len(rest) != 2 or rest[0].startswith('-'):
            return 'unsorted recursive/multi-file search can reorder output'
        key = str(Path(cwd)/rest[1])
        kind = subprocess.run(['git', '-C', str(source), 'cat-file', '-t', commit+':'+key], capture_output=True)
        if kind.returncode or kind.stdout.strip() != b'blob':
            return 'unsorted recursive/multi-file search can reorder output'
    return None


def record(workspace, output):
    selected, audit = discover(workspace)
    cases, goldens, exclusions = [], [], []
    bash = ['bash', '--noprofile', '--norc', '-c', '{command}']
    for i, (case, source, command, cwd) in enumerate(selected, 1):
        case = {'id': 'whole-'+str(i), 'kind': 'observed-whole', **case}
        cases.append(case)
        dependency = order_dependency(command, source, case['commit'], cwd)
        if dependency:
            exclusions.append({'id': case['id'], 'reason': dependency})
            continue
        a = execute(workspace, source, case['commit'], command, cwd, bash)
        b = execute(workspace, source, case['commit'], command, cwd, bash)
        if a != b:
            exclusions.append({'id': case['id'], 'reason': 'two fresh clones disagree (environment/path/clock dependency)'})
        else:
            goldens.append({'id': case['id'], **a})
    assert goldens
    corpus = {'version': 1, 'golden_encoding': 'Exact output bytes committed by SHA256; no private output retained.',
              'audit': audit, 'cases': cases}
    output.mkdir(exist_ok=True)
    data = (json.dumps(corpus, indent=2)+'\n').encode()
    (output/'whole-cases.json').write_bytes(data)
    (output/'whole-goldens.json').write_text(json.dumps({'version': 1, 'cases_sha256': digest(data),
        'goldens': goldens, 'exclusions': exclusions}, indent=2)+'\n')
    print(json.dumps({'audit': audit, 'recorded': len(goldens), 'nondeterministic': exclusions}))


def score(workspace, output, implementation, label, require_perfect):
    corpus = json.loads((HERE/'whole-cases.json').read_text())
    golden = json.loads((HERE/'whole-goldens.json').read_text())
    assert golden['cases_sha256'] == digest((HERE/'whole-cases.json').read_bytes())
    for name, sha in corpus['audit']['samples'].items():
        assert name in ('session-sample.json', 'replay-session-sample.json')
        assert digest((workspace/'evidence'/name).read_bytes()) == sha
    sessions = {e['file_key']: (m, calls_) for e, m, calls_ in frozen_sessions(workspace)}
    expected = {g['id']: {k:g[k] for k in ('stdout', 'stderr', 'exit_code')} for g in golden['goldens']}
    assert len(expected) == len(golden['goldens'])
    assert len({c['id'] for c in corpus['cases']}) == len(corpus['cases'])
    assert not set(expected) & {e['id'] for e in golden['exclusions']}
    assert set(expected) | {e['id'] for e in golden['exclusions']} == {c['id'] for c in corpus['cases']}
    rows = []
    for case in corpus['cases']:
        meta, full = sessions[case['source_session']]
        command, cwd, known = full[case['command_index']]
        assert known and digest(command.encode()) == case['command_sha256']
        resolved, reason = source_for(workspace, meta, cwd)
        assert not reason, 'recorded input unavailable: '+str(reason)
        source, commit, relative = resolved
        assert commit == case['commit'] and digest(relative.encode()) == case['cwd_sha256']
        tree = parsed(workspace/'scratch/mvdan', [command])[0]
        assert tree.get('readonly_whole') and tree['form'] == case['form']
        assert treesize(source, commit) == case['tree_bytes']
        if case['id'] not in expected: continue
        actual = execute(workspace, source, commit, command, relative, implementation)
        want = expected[case['id']]
        rows.append({'id': case['id'], 'pass': actual == want,
                     'fields': {k:actual[k] == want[k] for k in want}})
    passed = sum(r['pass'] for r in rows)
    result = {'version': 1, 'label': label, 'cases_sha256': golden['cases_sha256'],
        'goldens_sha256': digest((HERE/'whole-goldens.json').read_bytes()),
        'passed': passed, 'total': len(rows), 'cases': rows, 'exclusions': golden['exclusions'],
        'limitations': ['Recorded committed trees only; uncommitted state is unavailable.',
            'SSH/live application calls and opaque Python/JS/compilers are excluded, not credited as supported.',
            'Output commitments compare complete streams; no private stdout/stderr is retained.']}
    output.write_text(json.dumps(result, indent=2)+'\n')
    print(json.dumps({k:result[k] for k in ('label', 'passed', 'total', 'exclusions')}))
    if require_perfect and passed != len(rows): raise SystemExit(1)


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('mode', choices=['whole-record', 'whole-score'])
    p.add_argument('--workspace', type=Path, required=True)
    p.add_argument('--output', type=Path, required=True)
    p.add_argument('--implementation', type=json.loads, default=['bash', '--noprofile', '--norc', '-c', '{command}'])
    p.add_argument('--label', default='real-bash-whole')
    p.add_argument('--require-perfect', action='store_true')
    a = p.parse_args(argv)
    if a.mode == 'whole-record': record(a.workspace.resolve(), a.output)
    else: score(a.workspace.resolve(), a.output, a.implementation, a.label, a.require_perfect)

if __name__ == '__main__': main()
