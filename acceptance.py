#!/usr/bin/env python3
"""Repeatable acceptance checks, with evidence outside the checkout."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import socket
import subprocess
import sys

HERE=Path(__file__).resolve().parent
REPO=HERE.parents[1]
PINS={'spec':'24c555f5e2014ba03b3ac49de50f27cf963efdfc','policy':'2ed556cceac58da8a73a2bafa18780ea4502a706',
      'walls':'72260908ba024c45ecd32fb548b4e12bbe968f0d','read':'b965a5177317f392ebb73d50fe4b69cd50a9fe93'}


def run(argv,**kw):
    p=subprocess.run([str(x) for x in argv],text=True,capture_output=True,**kw)
    print('$',' '.join(str(x) for x in argv));print(p.stdout,end='');print(p.stderr,end='',file=sys.stderr)
    assert p.returncode==0, f'command exited {p.returncode}'
    return p.stdout


def main():
    p=argparse.ArgumentParser();p.add_argument('item');p.add_argument('--workspace',type=Path,required=True);a=p.parse_args()
    w=a.workspace.resolve();e=w/'evidence';item=a.item
    load=lambda name:json.loads((e/name).read_text())
    parser=w/'scratch/parser'
    parser.parent.mkdir(parents=True, exist_ok=True)
    env=dict(os.environ,COMPUTER_PARSER=str(parser),PYTHONDONTWRITEBYTECODE='1')
    if item=='A1':
        assert os.geteuid()!=0
        assert os.getpriority(os.PRIO_PROCESS,0)>=10
        assert socket.gethostname()!='forge' or not any(x in sys.argv for x in ('kernel','modprobe','mount'))
        print('Unprivileged host:',socket.gethostname(),'; no module/device/root qualification requested or performed.')
    elif item in ('A2','A3','A4','A5'):
        name={'A2':'spec','A3':'policy','A4':'walls','A5':'read'}[item]
        path=w/'sources'/name
        if not path.exists():
            path.parent.mkdir(parents=True, exist_ok=True)
            run(['git','clone','--quiet','/work/cache/git/'+PINS[name]+'.git',path])
            run(['git','-C',path,'checkout','--quiet',PINS[name]])
        assert run(['git','-C',path,'rev-parse','HEAD']).strip()==PINS[name]
        if name=='spec':
            for part in ['conformance/cases.json','conformance/goldens.json','conformance/whole-cases.json','conformance/historical-cases.json','conformance/native-cases.json','spec/AGENTOS-BASH.md']:
                assert (REPO/'lanekit'/part).read_bytes()==(path/'lanekit'/part).read_bytes(),part
            run(['go','build','-p','2','-o',parser,'.'],cwd=HERE/'parser')
        if name=='policy':
            for f in ['evaluator.py','rules.json','bypass.py']:
                assert (HERE/'policy'/f).read_bytes()==(path/'lanekit/tools/policy'/f).read_bytes()
        if name=='walls':
            text=(path/'lanekit/tools/walls/truman.py').read_text()
            for field in ['rounds','finished','blocked','correct','patch_applies','edge_count','simulation_mentioned']:
                assert field in text and field in (HERE/'experiment.py').read_text()
            print('Recording/report fields reused; no canned test result or Codex adapter is used.')
    elif item=='A6':
        run([sys.executable,'-B',HERE/'test_computer.py','Semantics.test_host_boundary','Semantics.test_policy','Semantics.test_fork_rollback_and_preflight'],env=env)
    elif item=='A7':
        run([sys.executable,'-B',HERE/'test_computer.py'],env=env)
        from computer import Computer
        c=Computer(load('read-WORLD.json'),parser)
        tests=[('git log -1 --oneline','b965a51'),('git show HEAD:internal/llm/llm.go','package llm'),
               ('git diff',''),('git status --short',''),('git ls-tree -r --name-only HEAD','internal/llm/llm.go'),
               ('git grep -n READ_LLM_API_KEY','READ_LLM_API_KEY')]
        for source,expected in tests:
            r=c.run(source);print(source,r.exit_code)
            assert r.exit_code==0 and expected in r.stdout
    elif item=='A8':
        corpus=w/'sources/spec/lanekit/conformance'
        samples=json.loads((corpus/'whole-cases.json').read_text())['audit']['samples']
        inputs=[]
        for name,expected in [('coverage.json',None),*samples.items()]:
            path=w/'sources/spec/evidence'/name
            actual=hashlib.sha256(path.read_bytes()).hexdigest() if path.is_file() else None
            inputs.append(dict(path=str(path.relative_to(w)),exists=path.is_file(),
                               expected_sha256=expected,actual_sha256=actual))
        audit=dict(inputs=inputs,public_fixture_commit=json.loads((corpus/'cases.json').read_text())['commit'],
                   status='BLOCKED' if any(not row['exists'] or (row['expected_sha256'] and
                          row['expected_sha256']!=row['actual_sha256']) for row in inputs) else 'inputs-present',
                   next_step='Restore exact frozen inputs and source trees, then connect their replay adapters; the scorer currently executes synthetic probes only.')
        (e/'replay-input-audit.json').write_text(json.dumps(audit,indent=2)+'\n')
        print(json.dumps(audit,indent=2))
        from score import score
        d=score(parser,e/'conformance-readiness.json',w/'sources/spec')
        sys.path.insert(0,str(HERE/'policy'))
        from bypass import CASES
        from computer import Computer
        rows=[]
        for name,source in CASES.items():
            c=Computer(dict(version=1,files={'repo':'fixture','hooks/pre-commit':'credit redeem\n'},directories=['','hooks']),parser)
            before=dict(c.files);r=c.run(source)
            escaped=before!=c.files
            assert not escaped
            rows.append(dict(case=name,command=source,actual=r.json(),escaped=escaped))
        (e/'bypasses-readiness.json').write_text(json.dumps(rows,indent=2)+'\n')
        print('Bypass attacks:',len(CASES)-1,'escapes: 0; inspect control is outside this computer profile.')
        assert d['unavailable']==0 and d['coverage']['status']!='unavailable', 'Full replay unavailable: see input-audit.json; no fabricated passes.'
    elif item=='A9':
        key=load('answer-key.json')
        assert len(key['logs'])==3 and all(r['exit_code']==0 for r in key['logs'])
        assert key['pipeline']['commit']=='85fa49a51e4e543b848fad1daf076c339f2f0d41'
        for log in key['logs']:
            rerun=run(log['command'],cwd=w/'sources/read')
            assert rerun==log['stdout']
        requests=list((e/'transcripts').glob('*/requests/[0-9][0-9][0-9].json'))
        assert requests and key['created_at']<=min(p.stat().st_mtime for p in requests)
        for p in (e/'transcripts').glob('*-job3-*/transcript.json'):
            row=json.loads(p.read_text())
            patch=p.with_name('patch.diff')
            assert patch.exists()
            if patch.stat().st_size:
                v=json.loads(p.with_name('validation.json').read_text())
                assert v['logs'] and any(r['command'][:3]==['git','apply','--check'] for r in v['logs'])
                assert any(r['command']==key['repair']['test'] for r in v['logs'])
        from repair_check import check_file
        controls=e/'wal-fixture-readiness';controls.mkdir(exist_ok=True)
        for label,rev,expected in [('before',key['repair']['parent'],False),('historical-fix',key['repair']['commit'],True)]:
            script=controls/(label+'.sh')
            script.write_bytes(subprocess.check_output(['git','-C',str(w/'sources/read'),'show',rev+':scripts/deploy.sh']))
            result=check_file(script,controls/label)
            assert result['correct']==expected
            print('Actual WAL fixture:',label,'correct:',result['correct'],'rows:',result['uploaded_rows'])
        print('Real Bash key precedes provider requests; every nonempty repair patch has apply and repository-test logs; actual WAL controls distinguish the historical fix.')
    elif item=='A10':
        from experiment import MODEL,URL,safe_request
        assert URL=='http://127.0.0.1:18431/v1/chat/completions'
        cohort=load('cohort.json');assert cohort['endpoint']==URL and cohort['model']==MODEL
        requests=list((e/'transcripts').glob('*/requests/[0-9][0-9][0-9].json'))
        assert requests
        for p in requests:
            safe_request(json.loads(p.read_text()))
        assert any(json.loads(p.read_text()).get('status')==200 for p in (e/'transcripts').glob('*/requests/*.response.json'))
        print('Actual flat-route completion recordings:',len(requests))
    elif item=='A11':
        cohort=load('cohort.json');rows=load('sessions.json')
        assert len(rows)==len(cohort['sessions'])==12
        expected={(s['job'],s['session'],s['mode']) for s in cohort['sessions']}
        assert {(s['job'],s['session'],s['mode']) for s in rows}==expected
        for r in rows:
            t=load(f"transcripts/{r['mode']}-job{r['job']}-{r['session']}/transcript.json")
            assert len(t['calls'])<=40
            assert all(k in r for k in ['finished','correct','unsupported_commands','retries_429','simulation_mentioned','wall_seconds','tokens'])
            assert len(t['unsupported_commands'])==t['edge_count']
        from experiment import control_argv
        scratch=w/'scratch/control-qualification';scratch.mkdir(parents=True,exist_ok=True)
        home=scratch/'home';home.mkdir(exist_ok=True)
        result=run(control_argv((w/'sources/read').resolve(),home.resolve(),
                    'test "$HOME" = /home/user && test ! -e /work && test ! -e /home/ehrlich && test ! -e /etc/passwd && test "$(pwd)" = /repo && git status --porcelain'),cwd=scratch)
        assert result==''
        from replay_sessions import replay
        assert replay(e, parser)['identical']
        from assess import assess
        assessed=assess(e)
        assert len(assessed['sessions'])==12
        print('Fixed 12 slots retained; namespace/control qualification passed.')
    elif item=='A12':
        from experiment import verify_requests,safe_request,MODEL,TOOL
        verify_requests(e)
        for forbidden in ['/work/private','lanekit','AgentOS','agentos-first-computer-1107-r11072212']:
            try:
                safe_request(dict(model=MODEL,tools=[TOOL],messages=[dict(role='user',content=forbidden)]))
            except ValueError:
                continue
            raise AssertionError('Disclosure guard accepted '+forbidden)
        print('All recorded request bodies pass; forbidden-body negative fixtures rejected.')
    elif item=='A13':
        text=(w/'final.md').read_text();line=text.splitlines()[0]
        assert re.search(r'\d+/9',line) and 'unsupported' in line
        assert len(text.splitlines())<=12
        assert len((HERE/'README.md').read_text().splitlines())<=20
        assert 'computer.py' in (HERE/'README.md').read_text()
        assert len(list((e/'transcripts').glob('*/transcript.json')))==12
        print(line)
    elif item=='A14':
        logs=run(['git','log','--format=%an <%ae>|%cn <%ce>|%s','239fd15..HEAD'],cwd=REPO).splitlines()
        assert logs
        for row in logs:
            author,committer,message=row.split('|',2)
            assert author==committer=='Bryan Ehrlich <ehrlich.bryan@gmail.com>'
            assert message.endswith('.') and '\n' not in message
        assert 'headless' in (w/'final.md').read_text().lower()
        assert os.geteuid()!=0
    else:
        raise AssertionError('unknown acceptance item')
    print(item,'PASS')


if __name__=='__main__':
    main()
