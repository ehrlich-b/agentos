#!/usr/bin/env python3
"""Scrape the local soak endpoint and reconcile the final exposition with its journal."""
import json
import math
import re
import sys
import time
from collections import defaultdict
from pathlib import Path
from urllib.error import URLError
from urllib.request import urlopen


def scrape(directory, address):
    with (directory / 'metrics-samples.jsonl').open('a') as samples:
        while True:
            try:
                with urlopen('http://' + address + '/metrics', timeout=2) as response:
                    data = response.read().decode('utf-8')
                samples.write(json.dumps({'time': time.time(), 'metrics': data}) + '\n')
                samples.flush()
            except (OSError, URLError) as exc:
                samples.write(json.dumps({'time': time.time(), 'error': str(exc)}) + '\n')
                samples.flush()
            time.sleep(5)


def verify(directory):
    path = directory / 'metrics-final.prom'
    metrics = defaultdict(float)
    pattern = re.compile(r'^(agentos_[a-z_]+)(\{[^}]*\})? ([^ ]+)$')
    for line in path.read_text().splitlines():
        match = pattern.match(line)
        if match:
            name, labels, value = match.groups()
            # Summing labeled series reconciles all status and outcome values.
            if not name.endswith(('_bucket', '_count', '_sum')):
                metrics[name] += float(value)
    journal = [json.loads(line) for line in (directory / 'journal.jsonl').read_text().splitlines()]
    requests = [e for e in journal if e.get('event') in ('request', 'reviewer_request')]
    totals = {'agentos_requests_total': len(requests),
              'agentos_http_attempts_total': sum(e.get('event') == 'http_attempt' for e in journal),
              'agentos_attempts_total': sum(e.get('event') == 'attempt_end' for e in journal),
              'agentos_tokens_total': sum(e.get('usage', {}).get('prompt_cache_hit_tokens', 0) + e.get('usage', {}).get('prompt_cache_miss_tokens', 0) + e.get('usage', {}).get('completion_tokens', 0) for e in requests)}
    # The local model journal records DeepSeek-equivalent request cost,
    # including estimated cost for a truncated stream without usage.
    cost = sum(e.get('cost', 0) for e in requests)
    totals['agentos_cost_usd_total'] = cost
    failed = False
    for name, expected in totals.items():
        actual = metrics[name]
        ok = math.isclose(actual, expected, rel_tol=1e-10, abs_tol=1e-9)
        print(f"{'PASS' if ok else 'FAIL'} metrics {name}: {actual} journal {expected}")
        failed |= not ok
    samples = directory.parent / 'metrics-samples.jsonl'
    if not samples.exists() or not any('"metrics"' in row for row in samples.read_text().splitlines()):
        print('FAIL metrics: no successful periodic scrape')
        failed = True
    return failed

if __name__ == '__main__':
    if sys.argv[1] == 'scrape':
        scrape(Path(sys.argv[2]), sys.argv[3])
    elif sys.argv[1] == 'verify':
        sys.exit(1 if verify(Path(sys.argv[2])) else 0)
