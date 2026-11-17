"""Closed, versioned argument validation for native search commands."""
from dataclasses import dataclass, fields
import json
from pathlib import Path
import re


class ArgumentError(ValueError):
    pass


@dataclass(frozen=True)
class SearchArguments:
    pattern: str | None = None
    paths: tuple[str, ...] = ()
    line_number: bool = False
    ignore_case: bool = False
    fixed_strings: bool = False
    quiet: bool = False
    files_with_matches: bool = False
    count: bool = False
    recursive: bool = False
    with_filename: bool = False
    no_filename: bool = False
    no_heading: bool = False
    files: bool = False
    hidden: bool = False
    extended_regexp: bool = False
    glob: str | None = None
    include: str | None = None
    max_count: int = 1000000000


class Definition:
    """Trusted definitions can select only this adapter and these argument types."""
    def __init__(self, data):
        expected = {'version', 'command', 'adapter', 'unknown_options',
                    'duplicate_values', 'positionals', 'options'}
        if (set(data) != expected or type(data['version']) is not int or data['version'] != 1
                or data['command'] != 'rg' or data['adapter'] != 'native_search'
                or data['unknown_options'] != 'reject' or data['duplicate_values'] != 'last-wins'
                or data['positionals'] != {'pattern': 'required-unless-files-or-explicit', 'paths': 'path-list'}):
            raise ValueError('invalid native rg definition')
        defaults = SearchArguments()
        destinations = {f.name for f in fields(defaults)} - {'paths'}
        if not isinstance(data['options'], dict) or set(data['options']) != destinations:
            raise ValueError('invalid rg option destinations')
        self.aliases = {}
        for dest, option in data['options'].items():
            value = getattr(defaults, dest)
            kind = ('boolean' if type(value) is bool else 'nonnegative-integer' if type(value) is int
                    else 'pattern' if dest == 'pattern' else 'glob')
            if (set(option) != {'flags', 'type'} or option['type'] != kind
                    or not isinstance(option['flags'], list) or not option['flags']):
                raise ValueError('invalid rg option type: ' + dest)
            for flag in option['flags']:
                if (not isinstance(flag, str) or not re.fullmatch(r'-[A-Za-z]|--[a-z][a-z-]*', flag)
                        or flag in self.aliases):
                    raise ValueError('invalid or duplicate rg flag')
                self.aliases[flag] = (dest, kind)

    def parse(self, args):
        values, operands = {}, []
        i = 0

        def assign(flag, value=None):
            dest, kind = self.aliases.get(flag, (None, None))
            if dest is None:
                raise ArgumentError('rg: unsupported flag ' + flag)
            if kind == 'boolean':
                if value is not None:
                    raise ArgumentError('rg: flag does not take a value: ' + flag)
                values[dest] = True
            else:
                if value is None:
                    raise ArgumentError('rg: missing value for ' + flag)
                if kind == 'nonnegative-integer':
                    if not re.fullmatch(r'[0-9]+', value):
                        raise ArgumentError('rg: expected nonnegative integer for ' + flag)
                    try:
                        value = int(value)
                    except ValueError:
                        raise ArgumentError('rg: integer too large for ' + flag) from None
                values[dest] = value

        while i < len(args):
            arg = args[i]
            if arg == '--':
                operands.extend(args[i + 1:])
                break
            if arg.startswith('--'):
                flag, equals, value = arg.partition('=')
                if flag not in self.aliases:
                    raise ArgumentError('rg: unsupported flag ' + flag)
                if self.aliases[flag][1] != 'boolean' and not equals:
                    i += 1
                    value = args[i] if i < len(args) else None
                assign(flag, value if equals or self.aliases[flag][1] != 'boolean' else None)
            elif arg.startswith('-') and arg != '-':
                # A valued short option consumes the rest of its bundle or the next word.
                offset = 1
                while offset < len(arg):
                    flag = '-' + arg[offset]
                    if flag not in self.aliases:
                        raise ArgumentError('rg: unsupported flag ' + flag)
                    if self.aliases[flag][1] == 'boolean':
                        assign(flag)
                        offset += 1
                    else:
                        value = arg[offset + 1:]
                        if not value:
                            i += 1
                            value = args[i] if i < len(args) else None
                        assign(flag, value)
                        break
            else:
                operands.append(arg)
            i += 1
        if 'pattern' not in values and not values.get('files'):
            if not operands:
                raise ArgumentError('rg: missing pattern')
            values['pattern'] = operands.pop(0)
        return SearchArguments(paths=tuple(operands), **values)


RG = Definition(json.loads((Path(__file__).parent / 'commands/rg.v1.json').read_text()))
