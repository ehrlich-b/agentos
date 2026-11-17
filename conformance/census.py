#!/usr/bin/env python3
"""Reparse a frozen census sample. Raw transcript text never leaves memory.

Uses the companion census's read-only record decoder and card classifications;
its conservative shlex classification is replaced by mvdan's Bash syntax AST.
"""
import argparse
from collections import Counter, defaultdict
import hashlib
import importlib.util
import json
import math
import os
from pathlib import Path
import re
import subprocess

PCTS = (50, 80, 90, 95, 99)


def digest(data):
    return hashlib.sha256(data).hexdigest()


def curves(counts):
    n = sum(counts.values())
    if not n:
        return {str(p): None for p in PCTS}
    values = sorted(counts.values(), reverse=True)
    out = {}
    for p in PCTS:
        acc = 0
        for i, v in enumerate(values, 1):
            acc += v
            if acc >= math.ceil(n * p / 100):
                out[str(p)] = {'shapes': i, 'calls': acc, 'share': acc / n}
                break
    return out


def commands(tool, payload):
    name = payload.get('name', '').split('.')[-1]
    if name == 'exec':
        for n, cmd in tool.inner_calls(payload.get('input', '')):
            if n in ('exec_command', 'shell_command', 'shell'):
                yield cmd
    elif name in ('exec_command', 'shell_command', 'shell'):
        try:
            a = json.loads(payload.get('arguments', '{}'))
        except (ValueError, TypeError):
            a = {}
        cmd = a.get('cmd', a.get('command')) if isinstance(a, dict) else None
        if isinstance(cmd, list):
            cmd = cmd[-1] if len(cmd) >= 3 and cmd[1] in ('-c', '-lc') else None
        yield cmd if isinstance(cmd, str) else None


def measure(args):
    spec = importlib.util.spec_from_file_location('companion_census', args.census_tool)
    tool = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(tool)
    manifest = json.loads(args.sample.read_text())
    entries = manifest['source']['sample_files']
    assert len(entries) >= 300
    paths = {digest(str(p.relative_to(args.sessions)).encode()): p
             for p in args.sessions.rglob('*.jsonl')}
    all_commands, cards, session_counts, provenance = [], [], Counter(), []
    origins = []
    samples = Counter()
    source_indices = defaultdict(set)
    heredocs = Counter()
    for entry in entries:
        path = paths[entry['file_key']]
        assert tool.prefix_hash(path, entry['bytes']) == entry['sha256'], 'frozen source changed'
        session_counts[entry['card']] += 1
        for row in tool.records(path, byte_limit=entry['bytes']):
            if not row or row.get('type') != 'response_item':
                continue
            p = row.get('payload', {})
            if p.get('type') not in ('function_call', 'custom_tool_call'):
                continue
            for command in commands(tool, p):
                all_commands.append(command)
                cards.append(entry['card'])
                origins.append(entry['file_key'])
        provenance.append(entry)
    # Communicate command strings over pipes only; do not persist parser input.
    proc = subprocess.run([str(args.parser)], input=''.join(json.dumps(c or '')+'\n' for c in all_commands),
                          text=True, capture_output=True, check=True)
    parsed = [json.loads(line) for line in proc.stdout.splitlines()]
    assert len(parsed) == len(all_commands)
    for card_index, tree in enumerate(parsed):
        for safe in tree.get('safe_replay', []):
            samples[safe] += 1
            source_indices[safe].add(origins[card_index])
    counts = defaultdict(lambda: {k: Counter() for k in ('forms', 'flags', 'pipelines', 'binaries', 'features', 'status')})
    examples = {}
    for command, card, tree in zip(all_commands, cards, parsed):
        if command is None:
            tree = {'parsed': False, 'form': '<dynamic-command>', 'flags': [], 'pipeline': [], 'binaries': [], 'features': []}
        form = tree['form']
        key = digest(form.encode())
        if len(form) < 1500:
            examples[key] = form
        # Pipeline shape retains ordered executable labels and pipe operators;
        # no-pipe calls form one bucket, never pretend their bin list is a pipe.
        pipeline = json.dumps([tree['pipeline'], tree['binaries']]) if tree['pipeline'] else '<no-pipeline>'
        flagset = ' '.join(tree['flags']) or '<no-flags>'
        for group in (card, 'all'):
            c = counts[group]
            c['forms'][key] += 1
            c['flags'][flagset] += 1
            c['pipelines'][pipeline] += 1
            c['binaries'].update(tree['binaries'])
            c['features'].update(set(tree['features']))
            c['status']['parsed' if tree['parsed'] else 'dynamic' if command is None else 'parse-error'] += 1
    heredocs = {k: counts['all']['features'].get(v, 0) for k, v in [('python_heredoc_calls','python-heredoc'), ('json_mentions','python-json'), ('atomicity_mentions','python-atomicity'), ('numeric_library_mentions','python-numeric-library')]}
    result = {'version': 1, 'source': {'sessions': len(entries), 'sessions_by_card': dict(session_counts),
              'companion_tool_sha256': digest(args.census_tool.read_bytes()),
              'sample_sha256': digest(json.dumps(provenance, sort_keys=True).encode()),
              'read_only': True, 'nice': os.getpriority(os.PRIO_PROCESS, 0),
              'selection': manifest['source']['selection'], 'sample_files': provenance},
              'definitions': {'forms': 'SHA256 of redacted full Bash syntax tree; executable allowlist, literal values omitted',
                  'flags': 'one sorted flag multiset per shell call; fixed allowlist, all other flags collapse',
                  'pipelines': 'one ordered executable/pipe shape per shell call; no-pipeline is one bucket',
                  'denominator': 'decoded shell calls, including dynamic and parse-error buckets',
                  'cards': 'companion role/directory heuristics; balanced sample, not population weights'},
              'cards': {}, 'python_heredocs': dict(heredocs),
              'replay_candidates': [{'command': cmd, 'occurrences': n, 'source_sessions': sorted(source_indices[cmd])}
                                    for cmd, n in sorted(samples.items())]}
    for card, c in sorted(counts.items()):
        flagsets = [(set(shape.split()) if shape != '<no-flags>' else set(), n) for shape, n in c['flags'].items()]
        vocabulary = Counter()
        for fs, n in flagsets:
            for flag in fs: vocabulary[flag] += n
        ordered = [flag for flag, _ in sorted(vocabulary.items(), key=lambda x: (-x[1], x[0]))]
        covered, flagcurve = set(), {}
        total = sum(c['forms'].values())
        for i in range(len(ordered)+1):
            calls = sum(n for fs, n in flagsets if fs <= covered)
            for p in PCTS:
                if str(p) not in flagcurve and calls >= math.ceil(total*p/100):
                    flagcurve[str(p)] = {'shapes': i, 'calls': calls, 'share': calls/total}
            if i < len(ordered): covered.add(ordered[i])
        result['cards'][card] = {'calls': sum(c['forms'].values()), 'parse_status': dict(c['status']),
            'curves': {**{k: curves(c[k]) for k in ('forms', 'flags', 'pipelines')},
                       'flag_vocabulary': flagcurve,
                       'pipeline_only': curves(Counter({s:n for s,n in c['pipelines'].items() if s != '<no-pipeline>'}))},
            'flag_vocabulary_order': ordered,
            'rankings': {k: dict(c[k].most_common())
                         for k in ('forms', 'flags', 'pipelines')},
            'binaries': dict(c['binaries'].most_common()), 'features': dict(c['features'])}
    result['top_ast_examples'] = {k: examples[k] for k, _ in counts['all']['forms'].most_common(40) if k in examples}
    result['limitations'] = [
        'A shell call can contain many simple commands; rankings count whole calls, not processes.',
        'Nested ssh/bash literal payloads and interpreter bodies are data in the outer AST, not recursively parsed.',
        'Literal arguments and flags outside a fixed allowlist collapse; these curves measure shapes, not semantic compatibility.',
        'Python heredoc calls are identified from CallExpr and Redirect AST nodes; body categories are lexical mentions, overlap, and do not prove library intent or numeric absence.',
        'Historical dirty trees/toolchains are not in the transcripts; replay transplants safe observed commands to a pinned public commit.',
        'Replay candidate selection is deliberately narrow and does not establish fleet-wide implementation coverage.']
    return result


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--sessions', type=Path, default=Path.home()/'.codex/sessions')
    p.add_argument('--sample', type=Path, required=True)
    p.add_argument('--census-tool', type=Path, required=True)
    p.add_argument('--parser', type=Path, required=True)
    p.add_argument('--output', type=Path)
    p.add_argument('--verify', type=Path)
    a = p.parse_args()
    data = measure(a)
    if a.verify:
        previous = json.loads(a.verify.read_text())
        assert data['source']['nice'] >= 10 and previous['source']['nice'] >= 10
        data['source']['nice'] = previous['source']['nice']
        assert data == previous, 'census replay changed'
    else:
        assert a.output
        a.output.write_text(json.dumps(data, separators=(',', ':'))+'\n')
    print(json.dumps({'sessions': data['source']['sessions'], 'calls': data['cards']['all']['calls'],
                      'parse_status': data['cards']['all']['parse_status'],
                      'replay_candidates': len(data['replay_candidates'])}))

if __name__ == '__main__':
    main()
