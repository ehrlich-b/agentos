#!/usr/bin/env python3
"""Local, standard-library sampler and evidence checks for soak.sh."""
import json
import os
import sys
import time
from collections import Counter
from datetime import datetime, timezone
from pathlib import Path


def read_json(path):
    try:
        return json.loads(path.read_text())
    except (OSError, ValueError):
        return None


def health(path):
    data = read_json(path)
    if not data:
        return 'missing', float('inf')
    try:
        stamp = datetime.fromisoformat(data['updated_at'].replace('Z', '+00:00'))
        age = (datetime.now(timezone.utc) - stamp).total_seconds()
        return data['health']['state'], age
    except (KeyError, ValueError, TypeError):
        return 'invalid', float('inf')


def proc(pid):
    try:
        # The parenthesized comm field may contain spaces.
        s = Path(f'/proc/{pid}/stat').read_text().rsplit(')', 1)[1].split()
        cpu = int(s[11]) + int(s[12])
        rss = int(s[21]) * os.sysconf('SC_PAGE_SIZE') // 1024
        status = Path(f'/proc/{pid}/status').read_text().splitlines()
        peak = next(int(line.split()[1]) for line in status if line.startswith('VmHWM:'))
        return cpu, rss, peak
    except (OSError, ValueError, IndexError, StopIteration):
        return None, None, None


def monitor(work, duration, interval):
    work = Path(work)
    start = time.monotonic()
    wall = time.time()
    pos = 0
    counters = Counter()
    old_cpu = old_pid = None
    old_t = 0
    rows = []
    samples = []
    next_row = interval
    hz = os.sysconf('SC_CLK_TCK')
    journal = work / 'run/journal.jsonl'
    while True:
        elapsed = time.monotonic() - start
        try:
            with journal.open('rb') as f:
                f.seek(pos)
                while True:
                    line = f.readline()
                    if not line or not line.endswith(b'\n'):
                        break
                    pos = f.tell()
                    event = json.loads(line)
                    kind = event.get('event')
                    if kind == 'http_attempt' and event.get('phase') == 'end':
                        counters['http_finished'] += 1
                        counters['upload'] += event.get('bytes_sent') or 0
                        outcome = event.get('outcome', '')
                        if outcome not in ('ok', 'unknown_crash'):
                            counters['error:' + outcome] += 1
                    elif kind == 'attempt_end':
                        counters['attempts'] += 1
                    elif kind in ('request', 'reviewer_request'):
                        counters['requests'] += 1
                        if kind == 'reviewer_request':
                            counters['reviewer_requests'] += 1
                        u = event.get('usage', {})
                        counters['tokens'] += u.get('prompt_tokens', 0) + u.get('completion_tokens', 0)
        except FileNotFoundError:
            pass
        try:
            pid = int((work / 'client.pid').read_text())
            cpu, rss, peak = proc(pid)
        except (OSError, ValueError):
            pid, cpu, rss, peak = None, None, None, None
        pct = None
        if pid == old_pid and cpu is not None and old_cpu is not None and elapsed > old_t:
            pct = 100 * (cpu - old_cpu) / hz / (elapsed - old_t)
        old_cpu, old_pid, old_t = cpu, pid, elapsed
        state, age = health(work / 'run/status.json')
        samples.append({'t': elapsed, 'wall': wall + elapsed, 'state': state, 'age': age, 'rss': rss, 'peak_rss': peak, 'cpu': pct, **counters})
        if elapsed >= next_row or elapsed >= duration:
            rows.append(samples[-1])
            next_row += interval
        if elapsed >= duration:
            break
        time.sleep(min(1, duration - elapsed))
    (work / 'samples.json').write_text(json.dumps({'start': wall, 'samples': samples, 'rows': rows}))


def events(path):
    result = []
    try:
        for line in path.read_text().splitlines():
            stamp, kind = line.split()
            result.append((float(stamp), kind))
    except (OSError, ValueError):
        pass
    return result


def check(work, duration, window, bound):
    work = Path(work)
    data = read_json(work / 'samples.json') or {}
    report = read_json(work / 'report.json') or {}
    samples, rows = data.get('samples', []), data.get('rows', [])
    ev = events(work / 'events')
    outages, begin = [], None
    for stamp, kind in ev:
        if kind == 'outage_start':
            begin = stamp
        elif kind == 'outage_end' and begin is not None:
            outages.append((begin, stamp)); begin = None
    expected = 1 if duration == 180 else 3
    kills = sum(kind == 'kill' for _, kind in ev)
    print('minute  CPU%  RSS_KiB  req/s  upload_B/s  attempts  tokens  error_classes  health  age_s')
    prev = {'t': 0, 'requests': 0, 'upload': 0}
    for row in rows:
        dt = max(1, row['t'] - prev['t'])
        errors = {k[6:]: v for k, v in row.items() if k.startswith('error:')}
        print(f"{row['t']/60:6.1f}  {row.get('cpu') if row.get('cpu') is not None else 0:5.1f}  {row.get('rss') or 0:7d}  {(row.get('requests', 0)-prev.get('requests', 0))/dt:5.2f}  {(row.get('upload', 0)-prev.get('upload', 0))/dt:10.1f}  {row.get('attempts', 0):8d}  {row.get('tokens', 0):6d}  {errors!s:20}  {row['state']:8}  {row['age']:.1f}")
        prev = row
    criteria = {}
    criteria['controller completed scheduled outages and kill'] = len(outages) == expected and kills == 1
    criteria['status fresh throughout'] = bool(samples) and all(s['age'] < 45 and s['state'] in ('healthy', 'degraded', 'down') for s in samples[5:])
    criteria['outages reported down or degraded'] = len(outages) == expected and all(any(a <= s['wall'] <= b and s['state'] in ('down', 'degraded') and s['age'] < 45 for s in samples) for a, b in outages)
    criteria['healthy after every outage'] = len(outages) == expected and all(any(b < s['wall'] <= min(b + 90, data['start'] + duration) and s['state'] == 'healthy' and s['age'] < 45 for s in samples) for _, b in outages)
    rss = [s['peak_rss'] for s in samples if s.get('peak_rss') is not None]
    criteria[f'max RSS below {bound} KiB (observed {max(rss) if rss else "unavailable"})'] = bool(rss) and max(rss) < bound
    # Check every sampled two-minute interval that is entirely outside an outage.
    progress = []
    left = 0
    for right in range(len(samples)):
        while left + 1 < right and samples[left + 1]['wall'] <= samples[right]['wall'] - window:
            left += 1
        before, after = samples[left], samples[right]
        if after['wall'] - before['wall'] < window:
            continue
        a, b = before['wall'], after['wall']
        if any(x < b and y > a for x, y in outages):
            continue
        progress.append(after.get('attempts', 0) > before.get('attempts', 0) or after.get('tokens', 0) > before.get('tokens', 0))
    criteria['progress in each eligible window'] = bool(progress) and all(progress)
    kill_times = [stamp for stamp, kind in ev if kind == 'kill']
    criteria['client present except during resume'] = bool(samples) and all(s.get('rss') is not None or any(abs(s['wall'] - k) < 10 for k in kill_times) for s in samples[5:])
    criteria['reviewer requests exercised'] = bool(samples) and samples[-1].get('reviewer_requests', 0) > 0
    c = report.get('reconciliation', {})
    errs = sum(c.get('http_error_classes', {}).values())
    criteria['exact reconciliation and no lost or double-counted attempts'] = bool(c) and c.get('http_started') == c.get('http_ok', 0) + errs + c.get('http_unknown_crash', 0) and c.get('http_pending') == 0 and c.get('requests') == c.get('requests_ok', 0) + c.get('requests_failed', 0) and c.get('attempts_started') == c.get('attempts_finished', 0) + c.get('attempts_interrupted', 0) and c.get('attempts_pending') == 0 and c.get('http_unknown_crash', 0) > 0 and c.get('attempts_interrupted', 0) > 0
    for name, ok in criteria.items():
        print(('PASS' if ok else 'FAIL') + ' ' + name)
    print('Artifacts:', work)
    return all(criteria.values())


def selftest():
    # Exercise /proc parser failure and verifier rejection of missing evidence.
    assert proc(-1) == (None, None, None)
    assert health(Path('/nonexistent/agentos-status'))[0] == 'missing'
    import contextlib
    import io
    import tempfile
    print('PASS sampler handles unavailable process and status evidence')
    with tempfile.TemporaryDirectory() as name:
        work = Path(name)
        start = time.time()
        samples = []
        for t in range(181):
            samples.append({'t': t, 'wall': start+t, 'state': 'down' if 20 <= t <= 40 else 'healthy', 'age': 2, 'rss': 100, 'peak_rss': 100, 'cpu': 2, 'requests': t, 'upload': t*20, 'tokens': t*5, 'attempts': t//10, 'reviewer_requests': t//5})
        (work/'samples.json').write_text(json.dumps({'start': start, 'samples': samples, 'rows': [samples[60], samples[120], samples[180]]}))
        (work/'events').write_text(f'{start+20} outage_start\n{start+40} outage_end\n{start+105} kill\n')
        c = {'http_started': 3, 'http_ok': 1, 'http_error_classes': {'network': 1}, 'http_unknown_crash': 1, 'http_pending': 0, 'requests': 1, 'requests_ok': 1, 'requests_failed': 0, 'attempts_started': 2, 'attempts_finished': 1, 'attempts_interrupted': 1, 'attempts_pending': 0}
        (work/'report.json').write_text(json.dumps({'reconciliation': c}))
        with contextlib.redirect_stdout(io.StringIO()):
            assert check(work, 180, 120, 1024)
            c['http_started'] += 1
            (work/'report.json').write_text(json.dumps({'reconciliation': c}))
            assert not check(work, 180, 120, 1024)
        print('PASS verifier accepts complete evidence and rejects mismatched accounting')


if __name__ == '__main__':
    if sys.argv[1:] == ['--selftest']:
        selftest()
    elif len(sys.argv) == 7 and sys.argv[1] == 'monitor':
        monitor(sys.argv[2], int(sys.argv[3]), int(sys.argv[4]))
    elif len(sys.argv) == 6 and sys.argv[1] == 'verify':
        sys.exit(0 if check(sys.argv[2], int(sys.argv[3]), int(sys.argv[4]), int(sys.argv[5])) else 1)
    else:
        sys.exit('invalid soak_monitor arguments')
