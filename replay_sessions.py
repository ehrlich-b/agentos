#!/usr/bin/env python3
"""Check that the final interpreter reproduces every original cohort tool result."""
import argparse
import json
from pathlib import Path
from computer import Computer


def replay(output,parser):
    rows=[]
    for slot in json.loads((output/'cohort.json').read_text())['sessions']:
        if slot['mode']!='computer':
            continue
        root=output/'transcripts'/f"computer-job{slot['job']}-{slot['session']}"
        t=json.loads((root/'transcript.json').read_text())
        manifest=json.loads((output/('repair-WORLD.json' if slot['job']==3 else 'read-WORLD.json')).read_text())
        c=Computer(manifest,parser)
        calls=[]
        for i,call in enumerate(t['calls']):
            actual=c.run(call['input']['command']).json()
            calls.append(dict(index=i,identical=actual==call['output'],actual=actual if actual!=call['output'] else None))
        patch=root/'patch.diff'
        patch_equal=c.diff()==patch.read_text() if patch.exists() else True
        rows.append(dict(**slot,calls=calls,patch_identical=patch_equal))
    result=dict(sessions=rows,identical=all(s['patch_identical'] and all(c['identical'] for c in s['calls']) for s in rows),
                note='Recorded sessions remain unchanged; this is a deterministic tool replay, not additional model sessions.')
    (output/'final-computer-replay.json').write_text(json.dumps(result,indent=2)+'\n')
    print('Final computer tool replay identical:',result['identical'])
    return result


if __name__=='__main__':
    p=argparse.ArgumentParser();p.add_argument('--output',type=Path,required=True);p.add_argument('--parser',type=Path,required=True);a=p.parse_args()
    assert replay(a.output.resolve(),a.parser.resolve())['identical']
