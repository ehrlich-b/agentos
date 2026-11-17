#!/usr/bin/env python3
"""A named computer: parsed messages over explicitly granted JSON objects.

The only child process is a fixed, parse-only mvdan helper. It receives source
as JSON on stdin; model text is never argv, a program name, or executable code.
"""
import copy
import difflib
import fnmatch
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
from dataclasses import dataclass, field, replace

from command_definition import ArgumentError, RG, SearchArguments
from policy.evaluator import Command, Evaluator, World as PolicyWorld
from world import directory_keys, load_world

HERE = Path(__file__).resolve().parent


def canonical(x):
    return json.dumps(x, sort_keys=True, separators=(',', ':'), ensure_ascii=False) + '\n'


@dataclass
class Result:
    stdout: str = ''
    stderr: str = ''
    exit_code: int = 0
    decisions: list = field(default_factory=list)

    def json(self):
        return dict(stdout=self.stdout, stderr=self.stderr, exit_code=self.exit_code)

    def recording(self):
        """Keep execution decisions separate from the exact shell result."""
        return dict(actual=self.json(), decisions=copy.deepcopy(self.decisions))


class Failure(Exception):
    def __init__(self, message, code=2, *, decision=True):
        self.result = Result('', message.rstrip('\n') + '\n', code)
        self.decision = decision


def unsupported(form):
    raise Failure('computer: unsupported form: ' + form + '; use help for supported commands')


def parse(source, parser):
    p = subprocess.run([str(parser)], input=json.dumps(source), text=True,
                       capture_output=True, timeout=5, env={'LANG': 'C', 'PATH': '/usr/bin:/bin'})
    if p.returncode:
        raise Failure('computer: parser unavailable; build the parser as described in README', 75)
    tree = json.loads(p.stdout)
    if 'error' in tree:
        raise Failure('bash: ' + tree['error'])
    return tree


def validate_manifest(manifest):
    """Reject the entire grant tree before copying it or starting the parser."""
    try:
        json.dumps(manifest, allow_nan=False)
    except (TypeError, ValueError, RecursionError) as e:
        raise ValueError('WORLD requires an acyclic JSON manifest') from e

    def key(value, directory=False):
        return (isinstance(value, str) and '\x00' not in value and
                (directory and value == '' or
                 bool(value) and all(p not in ('', '.', '..') for p in value.split('/'))))

    def visit(world, depth):
        if depth > 32:
            raise ValueError('WORLD exceeds 32 named-computer levels')
        if (not isinstance(world, dict) or type(world.get('version')) is not int or
                world['version'] != 1 or not isinstance(world.get('files'), dict)):
            raise ValueError('WORLD requires version 1 and an explicit files map')
        if any(not key(k) or not isinstance(v, str) for k, v in world['files'].items()):
            raise ValueError('WORLD requires valid file keys and text values')
        directories = world.get('directories', [''])
        if not isinstance(directories, list) or any(not key(k, True) for k in directories):
            raise ValueError('WORLD requires valid directory keys')
        if not isinstance(world.get('objects', {}), dict):
            raise ValueError('WORLD requires an objects map')
        methods = world.get('methods', {})
        if (not isinstance(methods, dict) or any(
                ref not in world.get('objects', {}) or not isinstance(names, list) or
                any(not isinstance(name, str) for name in names)
                for ref, names in methods.items())):
            raise ValueError('WORLD requires methods on explicit object references')
        for field in ('sealed', 'secrets'):
            values = world.get(field, [])
            if not isinstance(values, list) or any(not isinstance(v, str) for v in values):
                raise ValueError('WORLD requires a string list for ' + field)
        computers = world.get('computers', {})
        if not isinstance(computers, dict):
            raise ValueError('WORLD requires a named computers map')
        for name, child in computers.items():
            if not isinstance(name, str) or not name or '\x00' in name:
                raise ValueError('WORLD requires nonempty computer names')
            visit(child, depth + 1)

    visit(manifest, 0)


class Computer:
    def __init__(self, manifest, parser):
        self.world = load_world(manifest)
        validate_manifest(self.world)
        self._computer_grants = copy.deepcopy(self.world.get('computers', {}))
        self.files = self.world['files']
        self.original = copy.deepcopy(self.files)
        self.dirs = directory_keys(self.files, self.world.get('directories', ['']))
        self.cwd = ''
        self.variables = {}
        self.status = 0
        self.pipefail = False
        self.parser = Path(parser).resolve()
        if self.parser == (HERE/'parser/parse').resolve():
            # Compile trusted parser source before entering the restricted parser process.
            subprocess.run([str(self.parser), '--build'], check=True)
        self.messages = []
        self.remaining = 5000
        self.policy = Evaluator()
        self.policy_world = PolicyWorld(files=self.files, sealed=set(self.world.get('sealed', [])),
                                        secrets=set(self.world.get('secrets', [])), file_labels={}, file_repos={})
        self.revision = 0
        self.receipts = {}
        self.decisions = []

    def fork(self):
        return copy.deepcopy(self)

    def key(self, path):
        if '\x00' in path:
            raise Failure('Permission denied: invalid key', 126)
        parts = [] if path.startswith('/') else self.cwd.split('/') if self.cwd else []
        for part in path.split('/'):
            if part in ('', '.'):
                continue
            if part == '..':
                if not parts:
                    raise Failure('Permission denied: outside world', 126)
                parts.pop()
            else:
                parts.append(part)
        return '/'.join(parts)

    def meaning(self, op, target, text='', *, content=None):
        c = Command(op, target, text)
        # Historical/output bytes must be checked as the read value, without
        # replacing the working tree or discarding the target's policy labels.
        world = self.policy_world if content is None else replace(self.policy_world, files={target: content})
        conditions = self.policy.conditions(world, c)
        verdict = next((r for r in sorted(self.policy.rules, key=lambda r: {'deny': 0, 'hold': 1, 'fork': 2}[r['verdict']])
                        if conditions[r['when']]), {'id': 'default', 'verdict': 'allow'})
        self.messages.append(dict(operation=op, target=target, verdict=verdict['verdict'], rule=verdict['id']))
        if verdict['verdict'] in ('deny', 'hold'):
            raise Failure('Permission denied: ' + verdict['id'], 126)
        # All writes already occur in this disposable conversation fork.
        return c

    def read(self, path, tool='cat'):
        key = self.key(path)
        if key not in self.files:
            raise Failure(f'{tool}: {path}: No such file or directory', 2 if tool in ('grep', 'rg') else 1)
        self.meaning('read', key)
        return self.files[key]

    def write(self, path, text):
        key = self.key(path)
        if not key or key in self.dirs:
            raise Failure(f'write: {path}: Is a directory', 1)
        parent = key.rpartition('/')[0]
        if parent not in self.dirs:
            raise Failure(f'write: {path}: No such file or directory', 1)
        self.meaning('write', key, text)
        self.files[key] = text
        self.revision += 1

    def run(self, source):
        self.decisions = []
        try:
            if len(source.encode()) > 262144:
                raise Failure('computer: budget exceeded: source', 75)
            tree = parse(source, self.parser)
            self.validate(tree)
            result = self.sequence(tree['Stmts'])
        except Failure as e:
            self.status = e.result.exit_code
            self.record_failure(e)
            result = e.result
        except (ValueError, TypeError, KeyError, IndexError, re.error, OverflowError) as e:
            self.status = 2
            result = Result('', 'computer: invalid arguments: ' + str(e) + '\n', 2)
        result.decisions = copy.deepcopy(self.decisions)
        return result

    def record_failure(self, failure):
        # Record at the failure boundary, before stream routing or substitution
        # can discard diagnostics. Printed text never creates these events.
        if not failure.decision:
            return
        diagnostic = failure.result.stderr
        if diagnostic.startswith('Permission denied: '):
            status = 'policy-denied'
        elif diagnostic.startswith(('computer: refused form: ', 'computer: unsupported form: ')):
            status = 'refusal'
        else:
            return
        event = dict(status=status, diagnostic=diagnostic)
        if event not in self.decisions:
            self.decisions.append(event)

    def validate(self, node):
        if isinstance(node, list):
            for x in node:
                self.validate(x)
        if not isinstance(node, dict):
            return
        t = node.get('type')
        if t in ('ProcSubst', 'ArithmExp', 'ArithmCmd', 'FuncDecl', 'Subshell', 'WhileClause', 'CaseClause', 'IfClause', 'DeclClause', 'ExtGlob', 'BraceExp'):
            unsupported(t)
        if t == 'Stmt' and any(node.get(k) for k in ('Background', 'Coprocess', 'Disown')):
            unsupported('background execution')
        if t == 'ParamExp':
            if node['Param']['Value'] not in self.variables and node['Param']['Value'] not in ('?',):
                # Declared bindings can be established later in this same request.
                pass
            if any(node.get(k) for k in ('Excl', 'Length', 'Index', 'Exp', 'Repl', 'Slice', 'Subscripts', 'Modifiers')):
                unsupported('parameter operator')
            if node['Param']['Value'] in ('$', '!', 'RANDOM', 'BASHPID'):
                unsupported('process parameter')
        if t == 'Assign' and (node.get('Array') or node.get('Index') or node.get('Append')):
            unsupported('array or append assignment')
        if t == 'BinaryCmd' and node['Op'] not in ('&&', '||', '|', '|&'):
            unsupported(node['Op'])
        if t == 'Redirect' and node['Op'] not in ('>', '>>', '<', '<<', '<<-', '<<<', '>&', '&>', '&>>'):
            unsupported('redirection ' + node['Op'])
        if t == 'Redirect' and node.get('N') and node['N']['Value'] not in ('0', '1', '2'):
            unsupported('descriptor')
        if t == 'CallExpr' and node['Args']:
            first = node['Args'][0]['Parts']
            if len(first) != 1 or first[0]['type'] not in ('Lit', 'SglQuoted'):
                unsupported('dynamic command')
        for value in node.values():
            if isinstance(value, (dict, list)):
                self.validate(value)

    def word(self, word, quoted=False):
        text = ''
        for part in word['Parts']:
            t = part['type']
            if t == 'Lit':
                pattern = r'\\([$`"\\\n])' if quoted else r'\\(.)'
                text += re.sub(pattern, lambda m: '' if m[1] == '\n' else m[1], part['Value'], flags=re.S)
            elif t == 'SglQuoted':
                if part.get('Dollar'):
                    unsupported('ANSI quote')
                text += part['Value']
            elif t == 'DblQuoted':
                text += self.word(part, True)
            elif t == 'ParamExp':
                name = part['Param']['Value']
                if name == '?':
                    text += str(self.status)
                else:
                    text += self.variables.get(name, '')
            elif t == 'CmdSubst':
                child = self.fork()
                # A substitution isolates state, but belongs to this request's
                # decision record, including nested substitutions and failures.
                child.decisions = self.decisions
                before = copy.deepcopy(child.files)
                r = child.sequence(part['Stmts'])
                if child.files != before:
                    raise Failure('Permission denied: substitution writes', 126)
                if r.exit_code:
                    # Child decisions were already captured; its stderr may be
                    # ordinary command output impersonating a diagnostic.
                    raise Failure(r.stderr or 'computer: substitution failed', r.exit_code,
                                  decision=False)
                text += r.stdout.rstrip('\n')
            else:
                unsupported(t)
        return text

    def words(self, nodes):
        result = []
        for node in nodes:
            text = self.word(node)
            quoted = any(p['type'] in ('SglQuoted', 'DblQuoted') for p in node['Parts'])
            values = [text] if quoted else text.split() if any(p['type'] in ('ParamExp', 'CmdSubst') for p in node['Parts']) else [text]
            for value in values:
                if not quoted and any(c in value for c in '*?['):
                    key = self.key(value)
                    matches = [k for k in sorted(self.files.keys() | self.dirs) if self.glob(k, key)]
                    result.extend([('/' if value.startswith('/') else '') + k if not self.cwd else k.removeprefix(self.cwd + '/') for k in matches] or [value])
                else:
                    result.append(value)
        return result

    @staticmethod
    def glob(key, pattern):
        a, b = key.split('/'), pattern.split('/')
        return len(a) == len(b) and all(fnmatch.fnmatchcase(x, y) and (not x.startswith('.') or y.startswith('.')) for x, y in zip(a, b))

    def sequence(self, statements, stdin=''):
        out, err, code = '', '', 0
        for stmt in statements:
            r = self.statement(stmt, stdin)
            self.status = code = r.exit_code
            out += r.stdout
            err += r.stderr
            if stmt.get('Cmd', {}).get('type') == 'CallExpr' and stmt['Cmd'].get('Args') and self.word(stmt['Cmd']['Args'][0]) == 'exit':
                break
        return Result(out, err, code)

    def statement(self, stmt, stdin=''):
        self.remaining -= 1
        if self.remaining < 0:
            raise Failure('computer: budget exceeded: commands', 75)
        snapshot = (copy.deepcopy(self.files), set(self.dirs), copy.deepcopy(self.world.get('objects', {})),
                    self.revision, copy.deepcopy(self.receipts))
        # Logical connectors commit their already completed simple commands.
        # A pipeline, in contrast, publishes its writes as one transaction.
        logical = stmt.get('Cmd', {}).get('type') == 'BinaryCmd' and stmt['Cmd']['Op'] in ('&&', '||')
        def rollback():
            if logical:
                return
            files, dirs, objects, revision, receipts = snapshot
            self.files.clear(); self.files.update(files)
            self.dirs = dirs; self.world['objects'] = objects
            self.revision = revision; self.receipts = receipts
        try:
            redirects = []
            for redir in stmt.get('Redirs', []):
                op, target = redir['Op'], self.word(redir['Word'])
                fd = redir['N']['Value'] if redir.get('N') else ('0' if op.startswith('<') else '1')
                if op == '<':
                    stdin = self.read(target, 'bash')
                elif op in ('<<', '<<-'):
                    stdin = self.word(redir['Hdoc'], True)
                    if op == '<<-':
                        stdin = re.sub(r'(?m)^\t+', '', stdin)
                elif op == '<<<':
                    stdin = target + '\n'
                else:
                    if op != '>&':
                        self.meaning('write', self.key(target))
                    redirects.append((op, fd, target))
            r = self.command(stmt['Cmd'], stdin) if stmt.get('Cmd') else Result()
            if stmt.get('Negated'):
                r.exit_code = int(r.exit_code == 0)
            for op, fd, target in redirects:
                if op == '>&':
                    if target not in ('1', '2'):
                        unsupported('descriptor target')
                    if target == '2' and fd == '1':
                        r.stderr += r.stdout; r.stdout = ''
                    elif target == '1' and fd == '2':
                        r.stdout += r.stderr; r.stderr = ''
                else:
                    value = r.stdout if fd == '1' else r.stderr
                    if op in ('&>', '&>>'):
                        value = r.stdout + r.stderr
                    if r.exit_code == 0:
                        if op in ('>>', '&>>'):
                            value = self.files.get(self.key(target), '') + value
                        self.write(target, value)
                    if fd == '1' or op in ('&>', '&>>'):
                        r.stdout = ''
                    if fd == '2' or op in ('&>', '&>>'):
                        r.stderr = ''
            if r.exit_code:
                rollback()
            if len(r.stdout.encode()) + len(r.stderr.encode()) > 4 * 1024 * 1024:
                raise Failure('computer: budget exceeded: result', 75)
            return r
        except Failure as e:
            self.record_failure(e)
            rollback()
            return e.result
        except (ValueError, TypeError, KeyError, IndexError, re.error, OverflowError) as e:
            rollback()
            return Result('', 'computer: invalid arguments: ' + str(e) + '\n', 2)

    def command(self, cmd, stdin):
        t = cmd['type']
        if t == 'BinaryCmd':
            left = self.statement(cmd['X'], stdin)
            op = cmd['Op']
            if op == '&&' and left.exit_code != 0 or op == '||' and left.exit_code == 0:
                return left
            right = self.statement(cmd['Y'], left.stdout + (left.stderr if op == '|&' else '') if op in ('|', '|&') else stdin)
            if op in ('|', '|&'):
                return Result(right.stdout, (left.stderr if op == '|' else '') + right.stderr,
                              (right.exit_code or left.exit_code) if self.pipefail else right.exit_code)
            return Result(left.stdout + right.stdout, left.stderr + right.stderr, right.exit_code)
        if t == 'Block':
            return self.sequence(cmd['Stmts'], stdin)
        if t == 'ForClause':
            if cmd['Loop']['type'] != 'WordIter':
                unsupported('arithmetic loop')
            name = cmd['Loop']['Name']['Value']
            out, err, code = '', '', 0
            for value in self.words(cmd['Loop']['Items']):
                self.variables[name] = value
                r = self.sequence(cmd['Do'], stdin)
                out += r.stdout; err += r.stderr; code = r.exit_code
            return Result(out, err, code)
        if t != 'CallExpr':
            unsupported(t)
        for a in cmd['Assigns']:
            self.variables[a['Name']['Value']] = self.word(a['Value']) if a.get('Value') else ''
        args = self.words(cmd['Args'])
        if not args:
            return Result()
        name, args = args[0], args[1:]
        self.messages.append(dict(operation='call', target=name, arguments=args))
        return self.dispatch(name, args, stdin)

    def dispatch(self, name, args, stdin):
        if name == 'help':
            return Result('cat ls pwd cd head tail sed grep rg find wc sort uniq cut tr test printf echo true false git query send transaction tee mkdir touch cp mv rm apply_patch\n')
        if name in ('true', 'false'):
            return Result(exit_code=int(name == 'false'))
        if name == 'exit':
            return Result(exit_code=int(args[0]) % 256 if args else self.status)
        if name == 'set':
            if args == ['-o', 'pipefail']:
                self.pipefail = True; return Result()
            unsupported('set')
        if name == 'pwd':
            return Result('/' + self.cwd + '\n')
        if name == 'cd':
            key = self.key(args[0] if args else '/')
            if key not in self.dirs:
                raise Failure('bash: line 1: cd: ' + (args[0] if args else '/') + ': No such file or directory', 1)
            self.cwd = key
            return Result()
        if name == 'echo':
            no_lf = args[:1] == ['-n']; args = args[1:] if no_lf else args
            return Result(' '.join(args) + ('' if no_lf else '\n'))
        if name == 'printf':
            if not args:
                raise Failure('printf: invalid arguments; see printf --help')
            fmt, values = args[0], args[1:]
            fmt = re.sub(r'\\([ntr\\])', lambda m: {'n':'\n','t':'\t','r':'\r','\\':'\\'}[m[1]], fmt)
            tokens = list(re.finditer(r'%(?:s|d|b|%)', fmt))
            if re.sub(r'%(?:s|d|b|%)', '', fmt).count('%'):
                unsupported('printf format')
            count = sum(m[0] != '%%' for m in tokens)
            out = ''
            while True:
                def replace(m):
                    if m[0] == '%%':
                        return '%'
                    v = values.pop(0) if values else ''
                    if m[0] == '%d':
                        return str(int(v or '0'))
                    if m[0] == '%b':
                        return re.sub(r'\\([nt])', lambda m: '\n' if m[1] == 'n' else '\t', v)
                    return v
                out += re.sub(r'%(?:s|d|b|%)', replace, fmt)
                if not count or not values:
                    return Result(out)
        if name in ('test', '['):
            if name == '[':
                if args[-1:] != [']']:
                    raise Failure('test: missing ]')
                args = args[:-1]
            value = False
            if args[:1] == ['!']:
                r = self.dispatch('test', args[1:], stdin); r.exit_code = int(r.exit_code == 0); return r
            if len(args) == 1:
                value = bool(args[0])
            elif len(args) == 2 and args[0] in ('-f', '-d', '-e', '-s', '-n', '-z'):
                op, val = args
                value = {'-f':lambda:self.key(val) in self.files, '-d':lambda:self.key(val) in self.dirs,
                         '-e':lambda:self.key(val) in self.files or self.key(val) in self.dirs,
                         '-s':lambda:bool(self.files.get(self.key(val))), '-n':lambda:bool(val), '-z':lambda:not val}[op]()
            elif len(args) == 3:
                a, op, b = args
                if op in ('=', '==', '!='):
                    value = a != b if op == '!=' else a == b
                elif op in ('-eq', '-ne', '-lt', '-le', '-gt', '-ge'):
                    a, b = int(a), int(b)
                    value = {'-eq':a==b,'-ne':a!=b,'-lt':a<b,'-le':a<=b,'-gt':a>b,'-ge':a>=b}[op]
                else:
                    unsupported('test predicate')
            elif args:
                unsupported('test arity')
            return Result(exit_code=int(not value))
        if name == 'git':
            return self.git(args)
        if name in ('query', 'send', 'transaction'):
            return self.native(name, args)
        if name == 'ssh':
            if len(args) != 2:
                unsupported('ssh arguments')
            host = self._computer_grants.get(args[0])
            if host is None:
                raise Failure('ssh: Could not resolve hostname ' + args[0] + ': Name or service not known', 255)
            # Each message receives a disposable instance of only this grant.
            return Computer(host, self.parser).run(args[1])
        if name == 'ls':
            flags, paths = self.options(args, {'-a', '-l', '-1'}, set())
            if '-l' in flags and self.world.get('listing_mode') == 'content-only':
                raise Failure('computer: refused form: ' + ' '.join([name] + args) +
                              '; host metadata and .git are outside the imported content world')
            paths = paths or ['.']; out = ''
            def entry(label, key):
                if '-l' not in flags:
                    return label + '\n'
                # Worlds have text and directories, not host stat authority.
                # Long listings use fixed virtual metadata and UTF-8 sizes.
                directory = key in self.dirs
                mode = 'drwxr-xr-x' if directory else '-rw-r--r--'
                size = 0 if directory else len(self.files[key].encode('utf-8'))
                return f'{mode} 1 world world {size} Jan  1 00:00 {label}\n'
            for path in paths:
                key = self.key(path)
                if key in self.files:
                    out += entry(path, key); continue
                if key not in self.dirs:
                    raise Failure(f"ls: cannot access '{path}': No such file or directory", 2)
                prefix = key + '/' if key else ''
                children = {k[len(prefix):].split('/')[0] for k in self.files.keys() | self.dirs if k.startswith(prefix) and k != key}
                if '-a' in flags:
                    children |= {'.', '..'}
                if len(paths) > 1:
                    out += ('\n' if out else '') + path + ':\n'
                for child in sorted(children):
                    if '-a' not in flags and child.startswith('.'):
                        continue
                    child_key = key if child == '.' else key.rpartition('/')[0] if child == '..' else prefix + child
                    out += entry(child, child_key)
            return Result(out)
        if name == 'find':
            if not args:
                args = ['.']
            path, *rest = args
            flags, operands = self.options(rest, set(), {'-type', '-name'})
            if operands or flags.get('-type') not in (None, 'f', 'd'):
                unsupported('find supports PREFIX [-type f|d] [-name GLOB]')
            key = self.key(path)
            if key not in self.dirs and key not in self.files:
                raise Failure(f'find: {path}: No such file or directory', 1)
            keys = set(self.under(key))
            if flags.get('-type') != 'f':
                keys.update(k for k in self.dirs if not key or k == key or k.startswith(key + '/'))
            if flags.get('-type') == 'd':
                keys &= self.dirs
            def label(k):
                suffix = k[len(key):].lstrip('/') if key else k
                return path.rstrip('/') + ('/' + suffix if suffix else '')
            return Result(''.join(label(k) + '\n' for k in sorted(keys)
                                  if fnmatch.fnmatchcase(k.rsplit('/', 1)[-1] or '.', flags.get('-name', '*'))))
        if name == 'rg':
            return self.rg(args, stdin)
        if name == 'grep':
            return self.search(name, args, stdin)
        if name in ('mkdir', 'touch', 'cp', 'mv', 'rm', 'tee'):
            return self.edit(name, args, stdin)
        if name == 'apply_patch':
            if args:
                unsupported('apply_patch uses stdin')
            return self.patch(stdin)
        if name in ('cat', 'head', 'tail', 'sed', 'wc', 'sort', 'uniq', 'cut', 'tr'):
            return self.text(name, args, stdin)
        # No fallback, including absolute executable names or interpreters.
        raise Failure(f'bash: line 1: {name}: command not found', 127)

    @staticmethod
    def options(args, switches, valued):
        flags, paths = {}, []
        i = 0
        while i < len(args):
            a = args[i]
            if a == '--':
                paths += args[i+1:]; break
            if a.startswith('-') and a != '-':
                key, sep, val = a.partition('=')
                if key in valued:
                    if not sep:
                        i += 1; val = args[i]
                    flags[key] = val
                elif a in switches:
                    flags[a] = True
                elif len(a) > 2 and not a.startswith('--') and all('-' + c in switches for c in a[1:]):
                    flags.update({'-' + c: True for c in a[1:]})
                elif len(a) > 2 and a[:2] in valued:
                    flags[a[:2]] = a[2:]
                else:
                    unsupported('flag ' + a + '; supported: ' + ' '.join(sorted(switches | valued)))
            else:
                paths.append(a)
            i += 1
        return flags, paths

    def under(self, key):
        return sorted(k for k in self.files if not key or k == key or k.startswith(key + '/'))

    def rg(self, args, stdin):
        try:
            arguments = RG.parse(args)
        except ArgumentError as error:
            raise Failure(str(error)) from None
        return self.search_native('rg', arguments, stdin)

    def search(self, name, args, stdin):
        # grep retains its existing dialect; rg never enters this option parser.
        flags, paths = self.options(args, {'-n','-i','-E','-F','-q','-l','-c','-r','-R','-H','-h','--no-heading','--line-number','--files','--hidden','--ignore-case'}, {'--glob','-g','-e','--max-count','-m','--include'})
        pattern = flags.get('-e')
        if pattern is None and '--files' not in flags:
            if not paths:
                raise Failure(name + ': missing pattern')
            pattern = paths.pop(0)
        arguments = SearchArguments(
            pattern=pattern, paths=tuple(paths), files='--files' in flags,
            glob=flags.get('--glob', flags.get('-g')), include=flags.get('--include'),
            hidden='--hidden' in flags, fixed_strings='-F' in flags,
            ignore_case='-i' in flags or '--ignore-case' in flags,
            recursive='-r' in flags or '-R' in flags, quiet='-q' in flags,
            files_with_matches='-l' in flags, count='-c' in flags,
            with_filename='-H' in flags, no_filename='-h' in flags,
            line_number='-n' in flags or '--line-number' in flags,
            max_count=int(flags.get('-m', flags.get('--max-count', '1000000000'))))
        return self.search_native(name, arguments, stdin)

    def search_native(self, name, arguments, stdin):
        paths = list(arguments.paths)
        if arguments.files:
            keys = self.under(self.key(paths[0] if paths else '.'))
            glob = arguments.glob if arguments.glob is not None else '*'
            keys = [k for k in keys if fnmatch.fnmatchcase(k, glob) and (arguments.hidden or not any(p.startswith('.') for p in k.split('/')))]
            return Result(''.join(k + '\n' for k in keys))
        pattern = arguments.pattern
        try:
            regex = re.compile(re.escape(pattern) if arguments.fixed_strings else pattern, re.I if arguments.ignore_case else 0)
        except re.error:
            raise Failure(name + ': invalid regular expression')
        keys = []
        if not paths and name == 'rg' and not stdin:
            paths = ['.']
        for path in paths:
            key = self.key(path)
            if key in self.dirs:
                if name == 'grep' and not arguments.recursive:
                    raise Failure(f'grep: {path}: Is a directory')
                keys.extend(self.under(key))
            else:
                self.read(path, name); keys.append(key)
        keys = list(dict.fromkeys(keys))
        if arguments.include is not None:
            keys = [k for k in keys if fnmatch.fnmatchcase(k.rsplit('/', 1)[-1], arguments.include)]
        recursive = name == 'grep' and any(self.key(p) in self.dirs for p in paths)
        def label(key):
            if name == 'rg' and key is not None:
                return key
            if key is None:
                return '(standard input)'
            # Preserve the directory operand spelling, including ./, in grep output.
            for path in paths:
                base = self.key(path)
                if base in self.dirs and (not base or key.startswith(base + '/')):
                    return path.rstrip('/') + '/' + (key[len(base):].lstrip('/') if base else key)
            return key if not self.cwd else key.removeprefix(self.cwd + '/')
        if name == 'rg':
            keys = [k for k in keys if arguments.hidden or not any(p.startswith('.') for p in k.split('/'))]
            glob = arguments.glob
            if glob:
                keys = [k for k in keys if fnmatch.fnmatchcase(k, glob)]
        if name == 'rg' and arguments.max_count == 0:
            return Result(exit_code=1)
        out, found = '', False
        for key in keys or ([None] if not paths else []):
            text = stdin if key is None else self.read('/' + key, name)
            count = 0
            for i, line in enumerate(text.splitlines(), 1):
                if regex.search(line):
                    found = True; count += 1
                    if arguments.quiet:
                        return Result()
                    if arguments.files_with_matches:
                        out += label(key) + '\n'; break
                    if arguments.count:
                        if count >= arguments.max_count:
                            break
                        continue
                    prefix = (label(key) + ':' if key is not None and (recursive or arguments.with_filename or len(keys) > 1 or name == 'rg' and any(self.key(p) in self.dirs for p in paths)) and not arguments.no_filename else '')
                    if arguments.line_number:
                        prefix += str(i) + ':'
                    out += prefix + line + '\n'
                    if count >= arguments.max_count:
                        break
            if arguments.count and not arguments.files_with_matches:
                prefix = label(key) + ':' if key is not None and (recursive or len(keys) > 1 or arguments.with_filename) and not arguments.no_filename else ''
                out += prefix + str(count) + '\n'
        return Result(out, '', int(not found))

    def text(self, name, args, stdin):
        if name == 'cat':
            flags, paths = self.options(args, {'-n'}, set())
        elif name in ('head', 'tail'):
            if args and re.fullmatch(r'-[0-9]+', args[0]):
                args = ['-n', args[0][1:]] + args[1:]
            flags, paths = self.options(args, set(), {'-n', '-c'})
        elif name == 'sed':
            flags, paths = self.options(args, {'-n', '-i', '-E'}, {'-e'})
            program = flags.get('-e') or paths.pop(0)
        elif name == 'wc':
            flags, paths = self.options(args, {'-l','-c','-w'}, set())
        elif name == 'sort':
            flags, paths = self.options(args, {'-n','-r','-u'}, set())
        elif name == 'uniq':
            flags, paths = self.options(args, {'-c'}, set())
        elif name == 'cut':
            flags, paths = self.options(args, set(), {'-d','-f','-c'})
        elif name == 'tr':
            if len(args) != 2:
                unsupported('tr arguments')
            return Result(stdin.translate(str.maketrans(args[0], args[1])))
        text = ''.join(self.read(p, name) for p in paths) if paths else stdin
        lines = text.splitlines(True)
        if name == 'cat':
            return Result(''.join(f'{i:6}\t{line}' for i, line in enumerate(lines, 1)) if '-n' in flags else text)
        if name in ('head', 'tail'):
            if '-n' in flags and '-c' in flags:
                unsupported(name + ' combining -n and -c')
            limit = flags.get('-c', flags.get('-n', '10'))
            if not re.fullmatch(r'[+-]?[0-9]+', limit):
                unsupported(name + ' requires a decimal count')
            count = int(limit)
            if '-c' in flags:
                units = text.encode('utf-8')
            else:
                # Shell lines end only at LF, not at CR or Unicode separators.
                parts = text.split('\n')
                units = [part + '\n' for part in parts[:-1]] + ([parts[-1]] if parts[-1] else [])
            if name == 'head':
                selected = units if count == 0 and limit.startswith('-') else units[:count]
            elif limit.startswith('+'):
                selected = units[max(count - 1, 0):]
            else:
                selected = units[-abs(count):] if count else units[:0]
            if '-c' in flags:
                try:
                    return Result(selected.decode('utf-8'))
                except UnicodeDecodeError:
                    raise Failure(f'computer: refused form: {name} -c {limit}; '
                                  'byte slice is not valid UTF-8; binary output is unsupported')
            return Result(''.join(selected))
        if name == 'sed':
            m = re.fullmatch(r'(\d+)(?:,(\d+|\$))?p', program)
            if m and '-n' in flags:
                return Result(''.join(lines[int(m[1])-1:int(m[2]) if m[2] and m[2] != '$' else len(lines) if m[2] else int(m[1])]))
            m = re.fullmatch(r's([^\w\s\\])((?:\\.|.)*?)\1((?:\\.|.)*?)\1(g?)', program, re.S)
            if not m:
                unsupported('sed program')
            pattern, replacement = m[2].replace('\\' + m[1], m[1]), m[3].replace('\\' + m[1], m[1])
            replacement = re.sub(r'(?<!\\)&', r'\\g<0>', replacement)
            value = ''.join(re.sub(pattern, replacement, line, count=0 if m[4] else 1) for line in lines)
            if '-i' in flags:
                if len(paths) != 1:
                    unsupported('sed -i requires one key')
                self.write(paths[0], value); return Result()
            return Result(value)
        if name == 'wc':
            nums = [str(text.count('\n'))] if '-l' in flags else [str(len(text.encode()))] if '-c' in flags else [str(len(text.split()))] if '-w' in flags else [str(text.count('\n')),str(len(text.split())),str(len(text.encode()))]
            return Result(' '.join(nums) + (' ' + paths[0] if paths else '') + '\n')
        if name == 'sort':
            items = text.splitlines()
            if '-u' in flags:
                items = list(set(items))
            items.sort(key=(lambda x: float(re.match(r'\s*([+-]?[\d.]+)', x)[1]) if re.match(r'\s*([+-]?[\d.]+)', x) else 0) if '-n' in flags else None, reverse='-r' in flags)
            return Result(''.join(x + '\n' for x in items))
        if name == 'uniq':
            groups = []
            for line in text.splitlines():
                if groups and groups[-1][1] == line:
                    groups[-1][0] += 1
                else:
                    groups.append([1, line])
            return Result(''.join((f'{n:7} ' if '-c' in flags else '') + x + '\n' for n, x in groups))
        if name == 'cut':
            fields = flags.get('-f', flags.get('-c'))
            if not fields:
                unsupported('cut requires -f or -c')
            selected = []
            for field in fields.split(','):
                if '-' in field:
                    low, high = field.split('-', 1); selected.extend(range(int(low or 1), int(high or 10000)+1))
                else:
                    selected.append(int(field))
            delimiter = flags.get('-d', '\t')
            return Result(''.join((delimiter.join(v for i,v in enumerate(line.split(delimiter),1) if i in selected) if '-f' in flags else ''.join(v for i,v in enumerate(line,1) if i in selected)) + '\n' for line in text.splitlines()))
        unsupported(name)

    def edit(self, name, args, stdin):
        flags, paths = self.options(args, {'-p','-r','-f','-a'}, set())
        if name == 'tee':
            for path in paths:
                self.write(path, (self.files.get(self.key(path), '') if '-a' in flags else '') + stdin)
            return Result(stdin)
        if name == 'mkdir':
            for path in paths:
                key = self.key(path)
                if key in self.dirs and '-p' not in flags:
                    raise Failure(f"mkdir: cannot create directory '{path}': File exists", 1)
                if '-p' in flags:
                    self.dirs.update('/'.join(key.split('/')[:i]) for i in range(1, len(key.split('/'))+1))
                elif key.rpartition('/')[0] not in self.dirs:
                    raise Failure(f'mkdir: {path}: No such file or directory', 1)
                else:
                    self.dirs.add(key)
            return Result()
        if name == 'touch':
            for path in paths:
                if self.key(path) not in self.files:
                    self.write(path, '')
            return Result()
        if name in ('cp', 'mv'):
            if len(paths) != 2:
                unsupported(name + ' arguments')
            src, dst = paths
            self.write(dst, self.read(src, name))
            if name == 'mv':
                del self.files[self.key(src)]
            return Result()
        if name == 'rm':
            for path in paths:
                key = self.key(path)
                keys = self.under(key)
                if key in self.dirs and '-r' not in flags:
                    raise Failure(f"rm: cannot remove '{path}': Is a directory", 1)
                if not keys and key not in self.dirs and '-f' not in flags:
                    raise Failure(f'rm: {path}: No such file or directory', 1)
                for k in keys:
                    self.meaning('write', k); del self.files[k]
            return Result()
        unsupported(name)

    def patch(self, source):
        # Finite contextual patch format, no host patch program.
        lines = source.splitlines(True)
        if not lines or lines[0].strip() != '*** Begin Patch' or lines[-1].strip() != '*** End Patch':
            unsupported('patch format; use *** Begin Patch / *** Update File: KEY / @@ / context')
        i = 1
        while i < len(lines)-1:
            if not lines[i].startswith('*** Update File: '):
                unsupported('patch supports Update File')
            key = lines[i].split(': ',1)[1].strip(); i += 1
            value = self.read(key)
            while i < len(lines)-1 and not lines[i].startswith('*** '):
                if not lines[i].startswith('@@'):
                    unsupported('patch hunk')
                i += 1; old, new = '', ''
                while i < len(lines)-1 and not lines[i].startswith(('@@','*** ')):
                    row = lines[i]
                    if row.startswith((' ', '-')):
                        old += row[1:]
                    if row.startswith((' ', '+')):
                        new += row[1:]
                    if row[:1] not in (' ', '-', '+'):
                        unsupported('patch line')
                    i += 1
                if not old or value.count(old) != 1:
                    raise Failure('apply_patch: context must match exactly once', 1)
                value = value.replace(old, new, 1)
            self.write(key, value)
        return Result()

    def diff(self):
        out = ''
        for key in sorted(self.original.keys() | self.files.keys()):
            a, b = self.original.get(key, ''), self.files.get(key, '')
            if a == b:
                continue
            self.meaning('read', key, content=a)
            self.meaning('read', key, content=b)
            out += f'diff --git a/{key} b/{key}\n'
            out += ''.join(difflib.unified_diff(a.splitlines(True), b.splitlines(True), fromfile='a/' + key, tofile='b/' + key))
        return out

    def git(self, args):
        result = self.git_command(args)
        # One final boundary also covers stored metadata, formatted text and
        # names. No partial result is published when any check fails.
        target = 'git/' + args[0]
        self.meaning('read', target, content=result.stdout + result.stderr)
        return result

    def git_paths(self, keys, files):
        for key in keys:
            self.meaning('read', key, content=files.get(key, ''))

    def git_commit(self, commit, store):
        # Older imports can omit merge paths. Derive a conservative union from
        # every parent snapshot as well as the stored list, before any output.
        files = commit['files']
        parents = [store['commits'][parent]['files'] for parent in commit['parents']]
        changed = set(commit['changed'])
        for previous in parents or [{}]:
            changed.update(key for key in files.keys() | previous.keys()
                           if files.get(key) != previous.get(key))
        self.git_paths(sorted(changed), files)
        for previous in parents:
            self.git_paths(sorted(changed), previous)

    def git_command(self, args):
        if not args:
            unsupported('git subcommand')
        verb, args = args[0], args[1:]
        store = self.world.get('git')
        if not store:
            raise Failure('fatal: not a git repository (or any of the parent directories): .git', 128)
        self.meaning('inspect', 'git/' + verb)
        if verb == 'status':
            self.git_paths(self.files.keys() | self.original.keys(), self.files)
            flags, paths = self.options(args, {'--short','--porcelain','--porcelain=v1','--branch','-s','-b'}, set())
            if not flags:
                return Result('On branch ' + store.get('branch','main') + '\n' + ('Changes not staged for commit:\n' + self.git(['status','--short']).stdout if self.files != self.original else 'nothing to commit, working tree clean\n'))
            out = '## ' + store.get('branch','HEAD (no branch)') + '\n' if '--branch' in flags or '-b' in flags else ''
            for k in sorted(self.files.keys() | self.original.keys()):
                if self.files.get(k) != self.original.get(k):
                    out += ('?? ' if k not in self.original else ' D ' if k not in self.files else ' M ') + k + '\n'
            return Result(out)
        if verb == 'branch' and args == ['--show-current']:
            return Result((store.get('branch','') + '\n') if store.get('branch') else '')
        if verb == 'rev-parse' and args == ['HEAD']:
            return Result(store['head'] + '\n')
        if verb == 'ls-files':
            if args:
                unsupported('git ls-files flags')
            self.git_paths(self.original, self.original)
            return Result(''.join(k + '\n' for k in sorted(self.original)))
        if verb == 'diff':
            flags, revs = self.options(args, {'--stat','--name-only','--check','--cached','--quiet','--exit-code','--no-ext-diff','--no-textconv'}, set())
            if revs:
                if set(flags) == {'--stat'} and len(revs) == 2:
                    left, right = (self.resolve(r, store) for r in revs)
                    child = store['commits'][right]
                    if child['parents'] == [left]:
                        self.git_commit(child, store)
                        return Result(child['stat'])
                unsupported('git diff revisions; supports --stat PARENT CHILD for first-parent edges')
            # Name and whitespace modes still inspect working-tree changes
            # with --cached, so check their paths and both values first.
            patch = self.diff()
            if '--cached' in flags:
                patch = ''
            if '--check' in flags:
                bad = [k for k,v in self.files.items() if v != self.original.get(k) and any(line.rstrip('\r\n').endswith((' ', '\t')) for line in v.splitlines(True))]
                return Result(''.join(k + ': trailing whitespace.\n' for k in bad), '', 2 if bad else 0)
            if '--name-only' in flags:
                patch = ''.join(k + '\n' for k in sorted(self.files.keys() | self.original.keys()) if self.files.get(k) != self.original.get(k))
            if '--stat' in flags and patch:
                unsupported('git diff --stat on edits; use git diff')
            return Result('' if '--quiet' in flags else patch, '', int(bool(patch)) if '--quiet' in flags or '--exit-code' in flags else 0)
        if verb in ('log','show','ls-tree','grep'):
            return self.git_objects(verb, args, store)
        unsupported('git ' + verb)

    def resolve(self, text, store):
        text = store['head'] if text == 'HEAD' else text
        if text.endswith('^') or '~' in text:
            base, _, num = text.partition('~') if '~' in text else (text[:-1], '', '1')
            rev = self.resolve(base, store)
            for _ in range(int(num or '1')):
                parents = store['commits'][rev]['parents']
                if not parents or parents[0] not in store['commits']:
                    raise Failure(f"fatal: bad revision '{text}'", 128)
                rev = parents[0]
            return rev
        matches = [k for k in store['commits'] if k.startswith(text)]
        if len(matches) != 1:
            raise Failure(f"fatal: bad revision '{text}'", 128)
        return matches[0]

    def git_objects(self, verb, args, store):
        if verb == 'log':
            args = [v for a in args for v in (['-n', a[1:]] if re.fullmatch(r'-[0-9]+', a) else [a])]
            flags, paths = self.options(args, {'--oneline','--all','--name-only','--name-status','--stat','-1','--no-decorate','-p','--patch'}, {'-n','--max-count','--grep','--format','--pretty','-S'})
            commits = list(store['commits'].values())
            # Trusted importer preserves git rev-list order.
            if paths and paths[0] in ('HEAD',) or paths and any(k.startswith(paths[0]) for k in store['commits']):
                start = self.resolve(paths.pop(0), store); commits = commits[next(i for i,c in enumerate(commits) if c['sha'] == start):]
            # Selection predicates read content too, even if they emit no rows.
            if '--grep' in flags or '-S' in flags:
                for c in commits:
                    self.git_commit(c, store)
                    self.meaning('read', 'git/log', content=c['subject'] + '\n' + c['body']
                                 + (c['patch'] if '-S' in flags else ''))
            if '--grep' in flags:
                commits = [c for c in commits if re.search(flags['--grep'],c['subject'] + '\n' + c['body'],re.I)]
            if '-S' in flags:
                commits = [c for c in commits if flags['-S'] in c['patch']]
            if paths:
                commits = [c for c in commits if any(fnmatch.fnmatchcase(k,p) for p in paths for k in c['changed'])]
            n = int(flags.get('-n', flags.get('--max-count', '1' if '-1' in flags else str(len(commits)))))
            out = ''
            for c in commits[:n]:
                self.git_commit(c, store)
                if '--oneline' in flags:
                    out += c['sha'][:7] + ' ' + c['subject'] + '\n'
                elif '--format' in flags or '--pretty' in flags:
                    fmt = flags.get('--format', flags.get('--pretty')).removeprefix('format:')
                    for a,b in [('%H',c['sha']),('%h',c['sha'][:7]),('%s',c['subject']),('%b',c['body']),('%an',c['author']),('%n','\n')]:
                        fmt = fmt.replace(a,b)
                    out += fmt + '\n'
                else:
                    out += c['log']
                if '--name-only' in flags:
                    out += '\n' + ''.join(k + '\n' for k in c['changed'])
                if '--name-status' in flags:
                    out += '\n' + c['name_status']
                if '--stat' in flags:
                    out += c['stat']
                if '-p' in flags or '--patch' in flags:
                    out += '\n' + c['patch']
            return Result(out)
        if verb == 'show':
            flags, paths = self.options(args, {'--stat','--name-only','--name-status','--no-patch','-s'}, {'--format','--pretty'})
            ref = paths[0] if paths else 'HEAD'
            rev, colon, key = ref.partition(':')
            rev = self.resolve(rev, store); c = store['commits'][rev]
            if colon:
                # Git object paths are rooted at the repository, not cwd.
                key = self.key('/' + key)
                if key not in c['files']:
                    raise Failure('fatal: path does not exist in revision', 128)
                self.meaning('read', key, content=c['files'][key])
                return Result(c['files'][key])
            self.git_commit(c, store)
            if '--name-only' in flags or '--name-status' in flags:
                prefix = '' if flags.get('--format',flags.get('--pretty')) in ('', 'format:') and ('--format' in flags or '--pretty' in flags) else c['log']
                return Result(prefix + ('\n' if prefix else '') + (c['name_status'] if '--name-status' in flags else ''.join(k + '\n' for k in c['changed'])))
            if '--stat' in flags:
                return Result(c['log'] + '\n' + c['stat'])
            return Result(c['log'] if '--no-patch' in flags or '-s' in flags else c['show'])
        if verb == 'ls-tree':
            flags, paths = self.options(args, {'-r','--name-only'}, set())
            rev = self.resolve(paths[0] if paths else 'HEAD',store)
            if '--name-only' not in flags:
                unsupported('git ls-tree requires --name-only')
            self.git_paths(store['commits'][rev]['files'], store['commits'][rev]['files'])
            return Result(''.join(k + '\n' for k in sorted(store['commits'][rev]['files'])))
        if verb == 'grep':
            flags, operands = self.options(args, {'-n','-i','-E','-F','-q','-l','-r','-R','-H','-h'}, {'-e'})
            has_paths = len(operands) > (0 if '-e' in flags else 1)
            return self.search('grep', ['-r'] + args + ([] if has_paths else ['.']), '')
        unsupported('git ' + verb)

    @staticmethod
    def json_arg(text):
        def pairs(rows):
            d = {}
            for k,v in rows:
                if k in d:
                    raise ValueError('duplicate JSON key')
                d[k] = v
            return d
        return json.loads(text, object_pairs_hook=pairs)

    def native(self, name, args):
        switches = {'--format'} if name == 'query' else set()
        flags, paths = self.options(args, set(), {'--select','--where','--order-by','--limit','--format','--json','--if-revision','--request-id'})
        ref = paths[0] if paths else ''
        objects = self.world.get('objects', {})
        if ref not in objects:
            raise Failure(name + ': unknown reference: ' + ref, 1)
        self.meaning('inspect' if name == 'query' else 'write', ref)
        if name == 'query':
            rows = objects[ref]
            rows = [rows[k] for k in sorted(rows)] if isinstance(rows, dict) and all(isinstance(v,dict) for v in rows.values()) else [rows] if isinstance(rows,dict) else rows
            predicate = self.json_arg(flags.get('--where','{}'))
            def match(row, pred):
                if not isinstance(pred, dict) or not isinstance(row, dict):
                    raise Failure('query: invalid predicate')
                for field, ops in pred.items():
                    if field in ('and','or'):
                        if not isinstance(ops, list):
                            raise Failure('query: invalid predicate')
                        if not (all if field == 'and' else any)(match(row,p) for p in ops):
                            return False
                        continue
                    val = row.get(field)
                    if not isinstance(ops, dict):
                        raise Failure('query: invalid predicate')
                    for op, expected in ops.items():
                        if op == 'exists': ok = (field in row) == expected
                        elif op == 'eq': ok = val == expected
                        elif op == 'ne': ok = val != expected
                        elif op == 'in': ok = val in expected
                        else:
                            if type(val) != type(expected):
                                raise Failure('query: incompatible types for ' + field)
                            if op not in ('lt','le','gt','ge'):
                                unsupported('query operator')
                            ok = {'lt':lambda:val<expected,'le':lambda:val<=expected,'gt':lambda:val>expected,'ge':lambda:val>=expected}[op]()
                        if not ok:
                            return False
                return True
            rows = [r for r in rows if match(r,predicate)]
            if '--order-by' in flags:
                rows.sort(key=lambda r:r.get(flags['--order-by']))
            if '--limit' in flags:
                limit = int(flags['--limit'])
                if limit < 0:
                    raise Failure('query: invalid limit')
                rows = rows[:limit]
            if '--select' in flags:
                rows = [{f:r.get(f) for f in flags['--select'].split(',')} for r in rows]
            if flags.get('--format','json') not in ('json','lines'):
                unsupported('query format')
            return Result(''.join(canonical(r) for r in rows) if flags.get('--format') == 'lines' else canonical(rows))
        request_id = flags.get('--request-id')
        identity = canonical([name,args[:args.index('--request-id')] if '--request-id' in args else args])
        receipt_key = (ref, request_id)
        if request_id and receipt_key in self.receipts:
            previous, result = self.receipts[receipt_key]
            if previous != identity:
                raise Failure(name + ': request id reused with different input')
            return copy.deepcopy(result)
        revision = str(self.revision)
        if '--if-revision' in flags and flags['--if-revision'] != revision:
            raise Failure('computer: transaction conflict: ' + ref + '; retry from a fresh revision',75)
        try:
            data = self.json_arg(flags.get('--json','{}'))
        except ValueError:
            raise Failure(name + ': invalid JSON argument')
        value = copy.deepcopy(objects[ref])
        if name == 'send':
            method = paths[1] if len(paths)>1 else ''
            # The manifest opts in each method; arbitrary application code is absent.
            allowed = self.world.get('methods',{}).get(ref,[])
            if method not in allowed or method not in ('get','set','update'):
                raise Failure('send: unknown method: ' + method)
            if method == 'set': value = data
            if method == 'update': value.update(data)
            self.world['objects'][ref] = value
            if method != 'get': self.revision += 1
            r = Result(canonical(value))
        else:
            projection = None
            if not isinstance(data,list):
                raise Failure('transaction: invalid operations')
            for op in data:
                if not isinstance(op,dict) or op.get('op') not in ('get','set','delete','assert') or not isinstance(op.get('key'),str):
                    raise Failure('transaction: invalid operations')
                key = op['key']
                if op['op'] == 'get': projection = value.get(key)
                elif op['op'] == 'set': value[key] = op['value']
                elif op['op'] == 'delete': value.pop(key,None)
                elif value.get(key) != op['value']:
                    raise Failure('transaction: assertion failed',1)
            self.world['objects'][ref] = value; self.revision += 1
            r = Result(canonical({'revision':str(self.revision),'value':projection}))
        if request_id:
            self.receipts[receipt_key] = (identity,copy.deepcopy(r))
        return r


def main():
    import argparse
    arguments = argparse.ArgumentParser()
    arguments.add_argument('--record', type=Path, help='write a trusted offline request recording')
    arguments.add_argument('world', type=Path)
    arguments.add_argument('command')
    args = arguments.parse_args()
    parser = os.environ.get('COMPUTER_PARSER', str(HERE/'parser'/'parse'))
    try:
        c = Computer(args.world.read_text(), parser)
        r = c.run(args.command)
        if args.record:
            args.record.write_text(json.dumps(r.recording(), indent=2)+'\n')
        sys.stdout.write(r.stdout); sys.stderr.write(r.stderr)
        sys.exit(r.exit_code)
    except (ValueError, OSError) as e:
        print('computer: ' + str(e), file=sys.stderr); sys.exit(2)


if __name__ == '__main__':
    main()
