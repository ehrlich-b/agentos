#!/usr/bin/env python3
"""Offline public-read binding and honest observation reports for a trusted caller."""
import sys
sys.dont_write_bytecode = True

import argparse
from collections import Counter
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import tempfile

from computer import Computer, Failure

HERE = Path(__file__).resolve().parent
READS = {'ls', 'pwd', 'cd', 'cat', 'head', 'tail', 'sed', 'grep', 'rg', 'find',
         'wc', 'sort', 'uniq', 'cut', 'tr', 'git'}
GIT_READS = {'status', 'diff', 'log', 'show', 'ls-files', 'rev-parse'}
OUTCOMES = ('success', 'refusal', 'denial', 'error')


class PublicReadComputer(Computer):
    """Only the trusted caller grants the public JSON world, never the command."""

    def __init__(self, manifest, parser, name):
        if not name or manifest.get('name') != name:
            raise ValueError('binding name must equal the granted world name')
        super().__init__(manifest, parser)

    def validate(self, node):
        super().validate(node)
        if isinstance(node, dict):
            if node.get('type') in ('Redirect', 'Assign', 'CmdSubst', 'ForClause'):
                raise Failure('Permission denied: public-read binding excludes ' + node['type'], 126)
            if node.get('type') == 'CallExpr' and node.get('Args'):
                args = [self.word(word) for word in node['Args']]
                self.authorize(args[0], args[1:])

    @staticmethod
    def authorize(name, args):
        if (name not in READS or name == 'git' and (not args or args[0] not in GIT_READS)
                or name == 'sed' and any(a.startswith('-') and 'i' in a for a in args)):
            raise Failure('Permission denied: public-read binding: ' + name, 126)

    def dispatch(self, name, args, stdin):
        self.authorize(name, args)
        return super().dispatch(name, args, stdin)


def instant(value):
    timestamp = datetime.fromisoformat(value.replace('Z', '+00:00'))
    if timestamp.tzinfo is None:
        raise ValueError('timestamps require an explicit UTC offset')
    return timestamp.astimezone(timezone.utc)


def stamp(value):
    return value.isoformat().replace('+00:00', 'Z')


def coverage(window, intervals):
    start, end = (instant(window[k]) for k in ('start', 'end'))
    if start >= end:
        raise ValueError('window must have positive duration')
    merged = []
    for a, b in sorted((instant(i['start']), instant(i['end'])) for i in intervals):
        if not start <= a < b <= end:
            raise ValueError('capture interval must be inside the window')
        if merged and a <= merged[-1][1]:
            merged[-1][1] = max(merged[-1][1], b)
        else:
            merged.append([a, b])
    gaps, cursor = [], start
    for a, b in merged:
        if cursor < a:
            gaps.append(dict(start=stamp(cursor), end=stamp(a)))
        cursor = b
    if cursor < end:
        gaps.append(dict(start=stamp(cursor), end=stamp(end)))
    return start, end, merged, gaps


def daily_report(capture):
    """Count record identities once; supplied capture intervals establish coverage."""
    if capture.get('version') != 1 or capture.get('kind') not in ('synthetic-dry-run', 'observation'):
        raise ValueError('unknown capture format')
    start, end, merged, gaps = coverage(capture['window'], capture['capture_intervals'])
    counts = Counter({key: 0 for key in OUTCOMES})
    days, identities = {}, set()
    for record in capture['records']:
        identity = record['id']
        if not isinstance(identity, str) or not identity or identity in identities:
            raise ValueError('record IDs must be distinct nonempty strings')
        identities.add(identity)
        timestamp = instant(record['timestamp'])
        if not start <= timestamp < end or not any(a <= timestamp < b for a, b in merged):
            raise ValueError('record timestamp must be in a supplied capture interval')
        outcome = record['outcome']
        if outcome not in OUTCOMES:
            raise ValueError('unknown outcome')
        counts[outcome] += 1
        day = timestamp.date().isoformat()
        days.setdefault(day, Counter({key: 0 for key in OUTCOMES}))[outcome] += 1
    return dict(version=1, kind=capture['kind'], computer=capture['computer'], timezone='UTC',
                public_references=capture['public_references'], window=capture['window'],
                total=len(identities), counts=dict(counts), by_day={k: dict(v) for k, v in sorted(days.items())},
                covered_seconds=sum((b-a).total_seconds() for a, b in merged),
                window_seconds=(end-start).total_seconds(), missing_intervals=gaps,
                coverage_claim='incomplete' if gaps else 'supplied intervals cover window',
                authenticity='synthetic; no real-day claim' if capture['kind'] == 'synthetic-dry-run'
                             else 'caller-supplied capture; authenticity not independently verified')


def dry_run(world, fixture, parser, name):
    if fixture.get('version') != 1 or not fixture.get('public_references'):
        raise ValueError('fixture requires version 1 and caller-asserted public references')
    computer = PublicReadComputer(world, parser, name)
    capture = dict(version=1, kind='synthetic-dry-run', computer=name,
                   public_references=fixture['public_references'], window=fixture['window'],
                   capture_intervals=fixture['capture_intervals'], records=[])
    for request in fixture['requests']:
        result = computer.run(request['command'])
        outcome = ('success' if result.exit_code == 0 else 'denial' if result.exit_code == 126
                   else 'refusal' if result.stderr.startswith(('computer: refused form:',
                                                              'computer: unsupported form:')) else 'error')
        capture['records'].append(dict(id=request['id'], timestamp=request['timestamp'],
                                       command=request['command'], outcome=outcome, **result.json()))
    return capture, daily_report(capture)


def render_report(report):
    counts = report['counts']
    gaps = '\n'.join('- ' + gap['start'] + ' to ' + gap['end'] for gap in report['missing_intervals']) or '- None supplied'
    return (f"# PM daily read report\n\nComputer: {report['computer']}\n"
            f"Window (UTC): {report['window']['start']} to {report['window']['end']}\n"
            f"Evidence: {report['authenticity']}\n"
            f"Records: {report['total']}; success {counts['success']}, refusal {counts['refusal']}, "
            f"denial {counts['denial']}, error {counts['error']}\n"
            f"Coverage: {report['covered_seconds']:g}/{report['window_seconds']:g} seconds; {report['coverage_claim']}\n\n"
            f"Missing intervals:\n{gaps}\n\n"
            "Breakages and record IDs: [Bryan fills in]\n"
            "Public references: " + ', '.join(report['public_references']) + '\n'
            "Decision and next authorized scope: [Bryan fills in]\n")


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument('--dry-run', action='store_true', required=True)
    cli.add_argument('--world', type=Path, required=True)
    cli.add_argument('--fixture', type=Path, required=True)
    cli.add_argument('--name', required=True)
    cli.add_argument('--scratch', type=Path, required=True, help='existing local temporary-output parent')
    cli.add_argument('--parser', type=Path, default=HERE/'parser/parse.bin', help='trusted prebuilt parse-only binary')
    args = cli.parse_args()
    parser = args.parser.resolve(strict=True)
    if parser == (HERE/'parser/parse').resolve() or not os.access(parser, os.X_OK):
        cli.error('prebuild the parse-only binary before the dry run')
    world, fixture = json.loads(args.world.read_text()), json.loads(args.fixture.read_text())
    with tempfile.TemporaryDirectory(prefix='pm-read-', dir=args.scratch.resolve(strict=True)) as temporary:
        root = Path(temporary)
        capture, report = dry_run(world, fixture, parser, args.name)
        for filename, value in (('capture.json', capture), ('report.json', report)):
            (root/filename).write_text(json.dumps(value, indent=2) + '\n')
        markdown = render_report(report)
        (root/'report.md').write_text(markdown)
        # The caller may retain stdout locally. Temporary files are gone on return.
        print(json.dumps(dict(capture=capture, report=report, daily_report=markdown), indent=2))
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
