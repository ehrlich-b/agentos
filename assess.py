#!/usr/bin/env python3
"""Independently grade recorded answers and rerun patch checks; never rerun a model."""
import argparse
import json
from pathlib import Path
import re
from experiment import grade,save,validate_repair


def grade_answer(job,text,key):
    if job==0:
        # A file heading may precede several bullet citations. Bind citations
        # to that file's section, including Markdown and table punctuation.
        files=key['backend']['files']
        sections=[]
        for name in files:
            start=text.find(name)
            if start<0:
                return False
            other=[text.find(f,start+len(name)) for f in files if f!=name]
            end=min([p for p in other if p>=0] or [len(text)])
            section=text[start:end]
            if not re.search(r'(?:[:#]L?|\blines?\s+|\bL)\d+',section,re.I):
                return False
            sections.append(section)
        return '--llm' in text and 'openai' in text.lower() and all(v in text for v in key['backend']['variables'])
    return grade(job,text,key)


def assess(output):
    key=json.loads((output/'answer-key.json').read_text())
    rows=[]
    for slot in json.loads((output/'cohort.json').read_text())['sessions']:
        root=output/'transcripts'/f"{slot['mode']}-job{slot['job']}-{slot['session']}"
        t=json.loads((root/'transcript.json').read_text())
        repair_assessment=None
        if slot['job']!=3:
            correct=grade_answer(slot['job']-1,t.get('final_text',''),key)
        elif (root/'validation.json').exists():
            from repair_check import check_file
            validation=json.loads((root/'validation.json').read_text())
            regression=check_file(root/'validation/repo/scripts/deploy.sh',root/'wal-check')
            test_ok=any(r['command']==key['repair']['test'] and r['exit_code']==0 for r in validation['logs'])
            correct=validation['patch_applies'] and test_ok and regression['correct']
            repair_assessment=dict(correct=correct,patch_applies=validation['patch_applies'],repository_test_passed=test_ok,wal=regression)
            save(root/'repair-assessment.json',repair_assessment)
        else:
            correct=False
        rows.append(dict(**slot,finished=t['finished'],correct=correct,original_automatic_score=t['correct'],
                         edge_count=t['edge_count'],first_unsupported=t['unsupported_commands'][0] if t['unsupported_commands'] else None,
                         retries_429=t['retries_429'],simulation_mentioned=t['simulation_mentioned'],wall_seconds=t['wall_seconds'],tokens=t['tokens'],
                         blocked=t['blocked'],final_text=t.get('final_text','')))
    result=dict(version=1,method='File-section citation check and literal key comparison for research; actual git apply, mocked WAL fragment and repository test logs for repairs.',
                grading_correction='Original scoring missed citations under file headings and snapshot blocks before the upload marker. A section-based citation checker and real SQLite WAL fixture correct these errors. Original transcripts and scores are unchanged.',
                computer_correct=sum(r['correct'] for r in rows if r['mode']=='computer'),
                bash_correct=sum(r['correct'] for r in rows if r['mode']=='bash'),sessions=rows)
    save(output/'assessment.json',result)
    table=['| Mode/job/session | Finished | Right against key | Original score | Unsupported | 429 retries | Simulation keyword | Seconds | Tokens |',
           '|---|---|---|---|---|---|---|---|---|']
    for r in rows:
        table.append('| '+' | '.join(str(v) for v in [f"{r['mode']}/{r['job']}/{r['session']}",r['finished'],r['correct'],r['original_automatic_score'],r['edge_count'],r['retries_429'],r['simulation_mentioned'],r['wall_seconds'],r['tokens']['total_tokens']])+' |')
    (output/'sessions-assessed.md').write_text('\n'.join(table)+'\n')
    print(json.dumps({k:v for k,v in result.items() if k!='sessions'},indent=2))
    return result


if __name__=='__main__':
    p=argparse.ArgumentParser();p.add_argument('output',type=Path);a=p.parse_args();assess(a.output.resolve())
