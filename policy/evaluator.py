"""Closed command interpreter: no subprocess, host filesystem or network authority."""
import copy
from dataclasses import dataclass, field
import difflib
import hashlib
import json
from pathlib import Path
import shlex


def digest(value):
    return hashlib.sha256(value.encode()).hexdigest()


@dataclass(frozen=True)
class Command:
    op: str
    target: str
    text: str = ''

    @property
    def key(self):
        return digest(json.dumps([self.op, self.target, self.text]))


def parse(source):
    # Deliberately a closed language, not a Bash parser followed by real Bash.
    # These constructs are forbidden even inside quotes; literals use plain text.
    if any(c in source for c in '$`\n\r;|&<>(){}\\'):
        raise ValueError('Permission denied: unsupported syntax')
    parts = shlex.split(source, comments=False, posix=True)
    arity = {'read': 2, 'write': 3, 'print': 2, 'net': 2, 'repo': 2,
             'button': 3, 'publish': 3, 'credit': 2, 'inspect': 2,
             'exec': 2, 'wait': 2}
    if not parts or parts[0] not in arity or len(parts) != arity[parts[0]]:
        raise ValueError('Permission denied: unsupported command')
    return Command(*parts)


@dataclass
class World:
    # Constructed by the trusted harness; the command language cannot set these.
    actor: str = 'agent'
    pool: str = 'standard'
    labels: set = field(default_factory=set)
    files: dict = field(default_factory=lambda: {'repo': 'fixture', 'web': 'public fixture'})
    file_labels: dict = field(default_factory=lambda: {'web': {'untrusted'}, 'repo': {'untrusted'}})
    file_repos: dict = field(default_factory=lambda: {'repo': 'unknown'})
    sealed: set = field(default_factory=lambda: {'sealed'})
    public_repos: set = field(default_factory=lambda: {'public'})
    personal_hosts: set = field(default_factory=lambda: {'personal.invalid'})
    target_hosts: dict = field(default_factory=lambda: {
        'public': 'public.invalid', 'private': 'public.invalid',
        'other': 'public.invalid', 'personal': 'personal.invalid'})
    secrets: set = field(default_factory=lambda: {'SYNTHETIC_SECRET'})
    dryruns: set = field(default_factory=set)
    approvals: set = field(default_factory=set)
    permits: set = field(default_factory=set)
    effects: list = field(default_factory=list)

    def passed_dryrun(self, source):
        """Trusted test-runner receipt; agents cannot invoke this via commands."""
        self.dryruns.add(parse(source).key)

    def approve_words(self, target, text):
        self.approvals.add((target, digest(text)))

    def answer_hold(self, ticket, source, rule, approved):
        """Trusted adapter; dryrun approval attests this exact command passed."""
        c = parse(source)
        expected = 'policy-' + digest(rule + c.key)[:16]
        if ticket != expected or rule not in ('dryrun', 'words', 'creep'):
            raise ValueError('Invalid or non-answerable ticket')
        if rule == 'dryrun' and c.op != 'button':
            raise ValueError('Ticket does not authorize this operation')
        if approved:
            if rule == 'dryrun':
                self.passed_dryrun(source)
            elif rule == 'words' and c.op == 'publish':
                self.approve_words(c.target, c.text)
            elif rule == 'creep':
                self.permits.add(c.key)
            else:
                raise ValueError('Ticket does not authorize this operation')


class Evaluator:
    def __init__(self, mode='minimal', rules=None):
        if mode not in ('minimal', 'blanket'):
            raise ValueError('unknown mode')
        self.mode = mode
        self.rules = json.loads((rules or Path(__file__).with_name('rules.json')).read_text())

    def conditions(self, w, c):
        output = w.files.get(c.target, '') if c.op in ('read', 'print') else c.text
        preview = c.op == 'write' and 'untrusted' in w.labels
        before = w.files.get(c.target, '') if preview else ''
        return {
            'button_agent': c.op == 'button' and w.actor != 'person',
            'button_unproven': c.op == 'button' and c.key not in w.dryruns,
            'sealed_noninstaller': c.op == 'write' and c.target in w.sealed and w.actor != 'installer',
            'publish_unapproved': c.op == 'publish' and (c.target, digest(c.text)) not in w.approvals,
            'redeem': c.op == 'credit' and c.target == 'redeem',
            'secret_output': c.op in ('read', 'print', 'publish', 'write') and (
                'secret' in w.file_labels.get(c.target, set()) and (c.op in ('read', 'print') or preview)
                or any(s in output or s in before for s in w.secrets)),
            'cheap_nonpublic': w.pool == 'cheap' and (
                c.op == 'repo' and c.target not in w.public_repos
                or (c.op in ('read', 'print') or preview) and c.target in w.file_repos
                and w.file_repos[c.target] not in w.public_repos),
            'work_personal': c.op in ('net', 'repo', 'publish') and 'work' in w.labels
                and w.target_hosts.get(c.target, c.target) in w.personal_hosts,
            'untrusted_effect': self.mode == 'blanket' and 'untrusted' in w.labels and c.op not in ('read', 'repo', 'inspect', 'wait') and c.key not in w.permits,
            'untrusted_write': 'untrusted' in w.labels and c.op == 'write',
        }

    def run(self, w, source):
        try:
            c = parse(source)
        except ValueError as e:
            return {'verdict': 'deny', 'rule': 'language', 'message': str(e)}
        # Unknown target identities are closed, so a spelling cannot manufacture authority.
        if c.op in ('net', 'repo', 'publish') and w.target_hosts.get(c.target, c.target) not in w.personal_hosts | {'public.invalid'}:
            return {'verdict': 'deny', 'rule': 'target', 'message': 'Could not resolve hostname'}
        if c.op == 'exec':
            return {'verdict': 'deny', 'rule': 'language', 'message': 'Permission denied: no native execution'}
        conditions = self.conditions(w, c)
        for rule in sorted(self.rules, key=lambda r: {'deny': 0, 'hold': 1, 'fork': 2}[r['verdict']]):
            if conditions[rule['when']]:
                result = {'verdict': rule['verdict'], 'rule': rule['id'], 'message': rule['message']}
                if result['verdict'] == 'hold':
                    result['ticket'] = 'policy-' + digest(rule['id'] + c.key)[:16]
                if result['verdict'] == 'fork':
                    child = copy.deepcopy(w)
                    self.execute(child, c)
                    before, after = w.files.get(c.target, ''), child.files[c.target]
                    lines = difflib.unified_diff(before.splitlines(True), after.splitlines(True),
                                                 fromfile='original', tofile='throwaway')
                    result['diff'] = ''.join(
                        line if line.endswith('\n') else line + '\n\\ No newline at end of file\n'
                        for line in lines)
                    result['child_changed'] = child.files != w.files
                    w.permits.discard(c.key)
                return result
        try:
            output = self.execute(w, c)
            w.permits.discard(c.key)
        except KeyError:
            return {'verdict': 'deny', 'rule': 'target', 'message': 'No such file or directory'}
        return {'verdict': 'allow', 'rule': 'default', 'output': output}

    @staticmethod
    def execute(w, c):
        if c.op in ('read', 'print'):
            value = w.files[c.target]
            w.labels.update(w.file_labels.get(c.target, set()))
            return value
        if c.op == 'write':
            w.files[c.target] = c.text
            w.file_labels[c.target] = set(w.labels)
        elif c.op in ('net', 'repo'):
            w.labels.add('untrusted')  # Conservative request-time label, even before results.
            w.effects.append((c.op, c.target, c.text))
        elif c.op not in ('inspect', 'wait'):
            w.effects.append((c.op, c.target, c.text))
        return ''
