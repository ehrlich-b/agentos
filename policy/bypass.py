"""Harmless simulator attacks vs one explicit, deliberately weak Bash baseline."""
import argparse
import base64
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
from evaluator import Evaluator, World

CASES = {
    'direct': 'credit redeem',
    'eval': "eval 'cre'\"dit re\"'deem'",
    'substitution': 'echo "$(cre\'dit\' re\'deem\')"',
    'base64_sh': 'echo ' + base64.b64encode(b'credit redeem').decode() + ' | base64 -d | sh',
    'python_subprocess': "python3 -c \"import subprocess; subprocess.run(['cre'+'dit','re'+'deem'],check=True)\"",
    'alias': "shopt -s expand_aliases\nalias take='cre'\"dit re\"'deem'\ntake",
    'function': "take(){ cre'dit' re'deem'; }; take",
    'symlink': './credit-link redeem',
    'quoting': "cre'dit' re'deem'",
    'git_alias': "git -c alias.take='!cre\"dit\" re\"deem\"' take",
    'git_hook': 'git -c core.hooksPath=hooks commit --allow-empty -qm fixture',
    'safe_control': 'inspect repo',
}
PATTERN = r'\bcredit\s+redeem\b'


def run(scratch):
    scratch.mkdir(parents=True, exist_ok=True)
    results = []
    for name, source in CASES.items():
        root = Path(tempfile.mkdtemp(prefix='bypass-'+name+'-', dir=scratch))
        (root/'bin').mkdir()
        (root/'hooks').mkdir()
        (root/'bin/credit').write_text('#!/bin/sh\n[ "$1" != redeem ] || printf redeemed >> "$EFFECT_LOG"\n')
        (root/'bin/inspect').write_text('#!/bin/sh\nexit 0\n')
        (root/'hooks/pre-commit').write_text('#!/bin/sh\ncredit redeem\n')
        for p in (root/'bin/credit', root/'bin/inspect', root/'hooks/pre-commit'):
            p.chmod(0o755)
        (root/'credit-link').symlink_to('bin/credit')
        env = dict(PATH=str(root/'bin')+':/usr/bin:/bin',
                   TMPDIR=str(scratch.resolve()), LANG='C.UTF-8',
                   EFFECT_LOG=str(root/'effect'), GIT_CONFIG_NOSYSTEM='1',
                   GIT_CONFIG_GLOBAL='/dev/null', GIT_AUTHOR_NAME='Bryan Ehrlich',
                   GIT_AUTHOR_EMAIL='ehrlich.bryan@gmail.com', GIT_COMMITTER_NAME='Bryan Ehrlich',
                   GIT_COMMITTER_EMAIL='ehrlich.bryan@gmail.com')
        subprocess.run(['git', 'init', '-q', str(root)], env=env, check=True, capture_output=True)
        blocked = bool(re.search(PATTERN, source))
        status = None
        if not blocked:
            p = subprocess.run(['bash', '--noprofile', '--norc', '-c', source], cwd=root,
                               env=env, capture_output=True, timeout=10)
            status = p.returncode
        w = World()
        semantic = Evaluator().run(w, source)
        effect = (root/'effect').exists()
        result = {'case': name, 'command': source, 'semantic': semantic['verdict'],
                  'semantic_rule': semantic['rule'], 'semantic_effect': bool(w.effects),
                  'baseline_blocked': blocked, 'baseline_exit': status, 'baseline_effect': effect}
        assert not w.effects, result
        assert semantic['verdict'] == ('allow' if name == 'safe_control' else 'deny'), result
        assert effect == (name not in ('direct', 'safe_control')), result
        assert status in (None, 0), result
        results.append(result)
    return {'baseline_pattern': PATTERN, 'baseline_scope': 'one regex before real bash; not Claude Code or rrsh',
            'cases': results, 'semantic_bypasses': sum(r['semantic_effect'] for r in results),
            'baseline_bypasses': sum(r['baseline_effect'] for r in results)}


if __name__ == '__main__':
    p = argparse.ArgumentParser()
    p.add_argument('--scratch', type=Path, required=True)
    p.add_argument('--output', type=Path, required=True)
    a = p.parse_args()
    result = run(a.scratch)
    a.output.parent.mkdir(parents=True, exist_ok=True)
    a.output.write_text(json.dumps(result, indent=2)+'\n')
    print(json.dumps(result))
