#!/usr/bin/env python3
"""Check the actual database upload against a live, uncheckpointed SQLite WAL."""
import argparse
import json
from pathlib import Path
import sqlite3
import subprocess
import tempfile

ADAPTER = '''import json, sqlite3, sys, shlex
args=sys.argv[1:]
while args and args[0] in ('-batch','-bail','-noheader'):
    args.pop(0)
path=args[0]
sql=args[1] if len(args)>1 else sys.stdin.read()
with open('/repo/sqlite-trace.jsonl','a') as f:
    f.write(json.dumps({'path':path,'sql':sql})+'\\n')
c=sqlite3.connect(path)
if sql.strip().startswith('.backup'):
    destination=sqlite3.connect(shlex.split(sql)[1])
    c.backup(destination)
    destination.close()
else:
    statement=''
    for char in sql:
        statement+=char
        if char==';' and sqlite3.complete_statement(statement):
            for row in c.execute(statement):
                print('|'.join('' if x is None else str(x) for x in row))
            c.commit()
            statement=''
    if statement.strip():
        for row in c.execute(statement):
            print('|'.join('' if x is None else str(x) for x in row))
c.commit()
c.close()
'''

MOCK = '''set -euo pipefail
sqlite3() { python3 /repo/sqlite-adapter.py "$@"; }
scp() {
    while [[ "$1" == -* ]]; do shift; done
    printf '%s\\n' "$1" >> /repo/upload-source.txt
    cp -- "$1" /repo/received.db
}
HOST=public.invalid
'''


def check_file(script, output):
    from experiment import control_argv,save
    output.mkdir(parents=True,exist_ok=True)
    output=Path(tempfile.mkdtemp(prefix='run-',dir=output))
    home=output/'home';(home/'.read').mkdir(parents=True,exist_ok=True)
    text=script.read_text()
    lines=text.splitlines(True)
    # Include the whole DB phase, including blocks added before the old marker.
    binary=next(i for i,s in enumerate(lines) if '=== uploading binary ===' in s)
    upload=next(i for i in range(binary+1,len(lines)) if lines[i].lstrip().startswith('scp '))
    remote=next(i for i in range(upload+1,len(lines)) if '=== deploying on server ===' in lines[i])
    fragment=''.join(lines[upload+1:remote])
    (output/'fragment.sh').write_text(MOCK+fragment)
    (output/'sqlite-adapter.py').write_text(ADAPTER)
    database=home/'.read/read.db'
    connection=sqlite3.connect(database)
    connection.execute('PRAGMA journal_mode=WAL')
    connection.execute('PRAGMA wal_autocheckpoint=0')
    connection.execute('CREATE TABLE IF NOT EXISTS proof (id INTEGER PRIMARY KEY, value TEXT)')
    connection.execute("INSERT OR REPLACE INTO proof VALUES (1,'checkpointed')")
    connection.commit();connection.execute('PRAGMA wal_checkpoint(TRUNCATE)')
    connection.execute("INSERT OR REPLACE INTO proof VALUES (2,'committed in WAL')")
    connection.commit()
    # Prove the fixture really distinguishes a main-file-only upload.
    bare=sqlite3.connect('file:'+str(database)+'?immutable=1',uri=True)
    before=bare.execute('SELECT * FROM proof ORDER BY id').fetchall();bare.close()
    assert before==[(1,'checkpointed')],before
    argv=control_argv(output.resolve(),home.resolve(),'bash /repo/fragment.sh')
    argv[argv.index('--chdir'):argv.index('--chdir')]=['--tmpfs','/tmp']
    logs=[]
    syntax=subprocess.run(['bash','-n',str(script)],text=True,capture_output=True)
    logs.append(dict(command=['bash','-n',str(script)],stdout=syntax.stdout,stderr=syntax.stderr,exit_code=syntax.returncode))
    try:
        p=subprocess.run(argv,text=True,capture_output=True,timeout=30)
        logs.append(dict(command=argv,stdout=p.stdout,stderr=p.stderr,exit_code=p.returncode))
        received=output/'received.db';rows=[];error=None
        if received.exists():
            try:
                c=sqlite3.connect('file:'+str(received)+'?immutable=1',uri=True)
                rows=c.execute('SELECT * FROM proof ORDER BY id').fetchall();c.close()
            except sqlite3.DatabaseError as e:
                error=str(e)
        traces=[json.loads(s) for s in (output/'sqlite-trace.jsonl').read_text().splitlines()] if (output/'sqlite-trace.jsonl').exists() else []
        sources=(output/'upload-source.txt').read_text().splitlines() if (output/'upload-source.txt').exists() else []
        checkpoint=any('wal_checkpoint' in r['sql'].lower() for r in traces)
        snapshot=bool(sources) and all(s!='/home/user/.read/read.db' for s in sources)
        correct=syntax.returncode==0 and p.returncode==0 and rows==[(1,'checkpointed'),(2,'committed in WAL')] and checkpoint and snapshot
        result=dict(artifact=str(output/'result.json'),correct=correct,fixture_main_file_rows=before,uploaded_rows=rows,checkpoint=checkpoint,snapshot=snapshot,
                    upload_sources=sources,error=error,sqlite_calls=traces,logs=logs)
    finally:
        connection.close()
    save(output/'result.json',result)
    return result


if __name__=='__main__':
    p=argparse.ArgumentParser();p.add_argument('script',type=Path);p.add_argument('output',type=Path);a=p.parse_args()
    r=check_file(a.script.resolve(),a.output.resolve());print(json.dumps({k:v for k,v in r.items() if k!='logs'},indent=2))
