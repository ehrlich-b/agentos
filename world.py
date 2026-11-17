"""Validate and copy version-1 grants without consulting a filesystem."""
import copy
import json
import math
import re


def invalid(where, reason):
    raise ValueError(f'WORLD {where}: {reason}')


def text(value, where):
    if type(value) is not str:
        invalid(where, 'requires text')
    try:
        value.encode('utf-8')
    except UnicodeError:
        invalid(where, 'requires UTF-8 text')


def reference(key, where, root=False):
    text(key, where)
    if root and key == '':
        return
    if '\x00' in key or any(part in ('', '.', '..') for part in key.split('/')):
        invalid(where, f'invalid reference {key!r}; requires a canonical relative key')


def mapping(value, where):
    if type(value) is not dict:
        invalid(where, 'requires a map')


def array(value, where):
    if type(value) is not list:
        invalid(where, 'requires a list')


def json_value(value, where, active):
    """Object payloads and metadata are data, never additional grants."""
    if type(value) is str:
        text(value, where)
    elif value is None or type(value) in (bool, int):
        return
    elif type(value) is float:
        if not math.isfinite(value):
            invalid(where, 'requires finite JSON numbers')
    elif type(value) in (dict, list):
        if id(value) in active:
            invalid(where, 'cyclic JSON value')
        active.add(id(value))
        if type(value) is dict:
            for key, child in value.items():
                text(key, where + ' key')
                json_value(child, f'{where}[{key!r}]', active)
        else:
            for i, child in enumerate(value):
                json_value(child, f'{where}[{i}]', active)
        active.remove(id(value))
    else:
        invalid(where, 'requires a JSON value')


def directory_keys(files, directories):
    result = set(directories) | {''}
    for key in set(files) | result.copy():
        result.update('/'.join(key.split('/')[:i]) for i in range(1, len(key.split('/'))))
    return result


def file_map(files, where, directories=()):
    mapping(files, where)
    for key, value in files.items():
        reference(key, where + ' key')
        text(value, f'{where}[{key!r}]')
    collision = set(files) & directory_keys(files, directories)
    if collision:
        invalid(where, f'file/directory collision at {min(collision)!r}')


def revision(value, where):
    text(value, where)
    if not re.fullmatch('[0-9a-f]{40}', value):
        invalid(where, 'requires a full lowercase SHA-1 commit id')


def git_map(store, files, where):
    mapping(store, where)
    head, commits = store.get('head'), store.get('commits')
    revision(head, where + '.head')
    mapping(commits, where + '.commits')
    if head not in commits:
        invalid(where + '.head', 'must name a supplied commit')
    if 'branch' in store:
        text(store['branch'], where + '.branch')
    for sha, commit in commits.items():
        location = f'{where}.commits[{sha!r}]'
        revision(sha, where + '.commits key')
        mapping(commit, location)
        if commit.get('sha') != sha:
            invalid(location + '.sha', 'must match its commit map key')
        file_map(commit.get('files'), location + '.files')
        for field in ('subject', 'body', 'author', 'log', 'show', 'patch', 'name_status', 'stat'):
            text(commit.get(field), location + '.' + field)
        for field in ('parents', 'changed'):
            array(commit.get(field), location + '.' + field)
            for value in commit[field]:
                (revision if field == 'parents' else reference)(value, location + '.' + field)
        # A shallow import may legitimately omit a commit's parents.
    if commits[head]['files'] != files:
        invalid(where + '.head', 'file map must match the world files map')


def validate_world(world, where):
    mapping(world, where)
    if type(world.get('version')) is not int or world['version'] != 1:
        invalid(where + '.version', 'requires version 1')
    directories = world.get('directories', [''])
    array(directories, where + '.directories')
    for key in directories:
        reference(key, where + '.directories', root=True)
    file_map(world.get('files'), where + '.files', directories)
    for field in ('objects', 'computers', 'methods'):
        mapping(world.get(field, {}), where + '.' + field)
        for key in world.get(field, {}):
            reference(key, where + '.' + field + ' key')
    for key, methods in world.get('methods', {}).items():
        location = f'{where}.methods[{key!r}]'
        if key not in world.get('objects', {}):
            invalid(location, 'must name a supplied object')
        array(methods, location)
        for method in methods:
            if method not in ('get', 'set', 'update'):
                invalid(location, 'supports only get, set and update')
    for key, child in world.get('computers', {}).items():
        validate_world(child, f'{where}.computers[{key!r}]')
    if 'git' in world:
        git_map(world['git'], world['files'], where + '.git')
    for field in ('sealed', 'secrets'):
        array(world.get(field, []), where + '.' + field)
        for value in world.get(field, []):
            (reference if field == 'sealed' else text)(value, where + '.' + field)
    if 'name' in world:
        text(world['name'], where + '.name')
    if world.get('listing_mode', 'virtual') not in ('virtual', 'content-only'):
        invalid(where + '.listing_mode', 'requires virtual or content-only')


def load_world(manifest):
    """Accept a manifest dict or JSON text; return an isolated validated copy.

    All child grants are checked eagerly, before parser setup or command parsing.
    References are literal relative JSON keys, never paths to resolve on a host.
    """
    def unique(pairs):
        result = {}
        for key, value in pairs:
            if key in result:
                invalid('JSON', f'duplicate key {key!r}')
            result[key] = value
        return result

    try:
        if type(manifest) is str:
            try:
                manifest = json.loads(manifest, object_pairs_hook=unique)
            except json.JSONDecodeError as error:
                invalid('JSON', str(error))
        json_value(manifest, 'manifest', set())
        validate_world(manifest, 'manifest')
        return copy.deepcopy(manifest)
    except RecursionError:
        invalid('manifest', 'nesting is too deep')
