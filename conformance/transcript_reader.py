"""Read-only decoders reused from the companion Codex tool census.

Upstream source SHA256: 487f5186112e5c64ff95ff74343404d995cb1599c79b0c1cb1ec451853238acc
Only static JS string literals are decoded; dynamic expressions stay unknown.
"""
import hashlib
import json
import re

def records(path, limit=None, byte_limit=None):
    with path.open('rb') as stream:
        i, remaining = 0, byte_limit
        while limit is None or i < limit:
            if remaining is not None and remaining <= 0: break
            line = stream.readline(-1 if remaining is None else remaining)
            if not line: break
            if remaining is not None: remaining -= len(line)
            i += 1
            if not line.endswith(b'\n'): break  # Freeze only complete records.
            try:
                row = json.loads(line)
            except ValueError:
                yield None
                continue
            yield row if isinstance(row, dict) else None


def cooked(body, quote):
    """Cook a static ECMAScript literal without evaluating JavaScript.

    Legacy octal escapes are rejected (strict code/untagged templates). Invalid
    escapes and interpolation remain unknown, never partially decoded commands.
    """
    chars, i = [], 0
    escapes = {'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r',
               't': '\t', 'v': '\v'}
    while i < len(body):
        c = body[i]
        i += 1
        if c != '\\':
            if quote == '`' and c == '$' and body[i:i+1] == '{':
                return None
            if c in '\r\n':
                if quote != '`': return None
                if c == '\r' and body[i:i+1] == '\n': i += 1
                c = '\n'  # Template line terminators normalize CR and CRLF.
            chars.append(c)
            continue
        if i == len(body): return None
        c = body[i]
        i += 1
        if c in '\n\r\u2028\u2029':
            if c == '\r' and body[i:i+1] == '\n': i += 1
            continue  # Escaped line terminator contributes no cooked bytes.
        if c in escapes:
            chars.append(escapes[c])
        elif c == '0' and (i == len(body) or body[i] not in '0123456789'):
            chars.append('\0')
        elif c in '0123456789':
            return None
        elif c in 'xu':
            if c == 'u' and body[i:i+1] == '{':
                end = body.find('}', i+1)
                if end < 0: return None
                digits = body[i+1:end]
                i = end + 1
            else:
                size = 2 if c == 'x' else 4
                digits = body[i:i+size]
                if len(digits) != size: return None
                i += size
            if not digits or re.fullmatch('[0-9a-fA-F]+', digits) is None:
                return None
            value = int(digits, 16)
            if value > 0x10ffff: return None
            chars.append(chr(value))
        else:
            # NonEscapeCharacter includes escaped quotes, backtick, $, and \\.
            chars.append(c)
    # JavaScript uses UTF-16 code units; combine paired Unicode escapes so the
    # Python command has the same UTF-8 encoding as the JS tool argument.
    return ''.join(chars).encode('utf-16-le', 'surrogatepass').decode('utf-16-le', 'surrogatepass')


def literal(source, start):
    """Decode a static JS string only; interpolation and expressions stay unknown."""
    if start >= len(source) or source[start] not in "\"'`":
        return None, start
    quote, i = source[start], start + 1
    while i < len(source):
        if source[i] == '\\':
            i += 2
            continue
        if source[i] == quote:
            raw = source[start:i + 1]
            return cooked(raw[1:-1], quote), i + 1
        i += 1
    return None, i


def regexp_end(source, start):
    """Consume a RegExp literal without exposing its pattern as JavaScript.

    Escaped slashes and slashes in character classes are pattern data. An
    incomplete literal invalidates this static decode, rather than exposing a
    partially scanned pattern to the caller matcher. This is lexical scanning,
    not regular-expression evaluation or validation.
    """
    i, in_class = start + 1, False
    while i < len(source):
        char = source[i]
        if char in '\r\n\u2028\u2029':
            return None
        if char == '\\':
            if i + 1 == len(source) or source[i + 1] in '\r\n\u2028\u2029':
                return None
            i += 2
            continue
        if char == '[':
            in_class = True
        elif char == ']':
            in_class = False
        elif char == '/' and not in_class:
            i += 1
            while i < len(source) and (source[i].isalnum() or source[i] in '_$'):
                i += 1  # Flags belong to the same opaque token.
            return i
        i += 1
    return None


def js_tokens(source):
    """Tokenize calls, keeping strings/comments/regex and template text opaque.

    Template interpolations are executable expressions, including nested
    templates; their surrounding dynamic string value remains unknown.

    Slash uses an expression lexical goal: after a value it is division, at
    an expression start it is a RegExp. Control-statement parentheses restore
    the expression goal, unlike call/group parentheses. A closing brace can
    end an object, function expression or statement block; resolving that needs
    a full JS parser. If slash follows that ambiguous context, reject the whole
    decode. Losing a static observation is safer than inventing a shell call.
    """
    tokens, i, expression = [], 0, True
    parens, templates = [], []
    prefix_words = {'return', 'throw', 'case', 'delete', 'void', 'typeof',
                    'new', 'in', 'instanceof', 'yield', 'await', 'else', 'do',
                    'break', 'continue', 'debugger', 'extends', 'default'}
    controls = {'if', 'while', 'for', 'with', 'switch', 'catch'}
    while i < len(source):
        if templates and templates[-1]['braces'] is None:
            template = templates[-1]
            if source[i] == '\\':
                i += 2
                continue
            if source.startswith('${', i):
                if not template['dynamic']:
                    # An interpolated value stays unknown, but its expressions
                    # are executable JS. Group them so their commas/braces
                    # cannot become properties of an enclosing tool argument.
                    tokens[template['token']] = ('punct', '(')
                    tokens.append(('string', None))
                    template['dynamic'] = True
                tokens.extend([('punct', ','), ('punct', '(')])
                template['braces'] = 0
                i, expression = i + 2, True
                continue
            if source[i] == '`':
                if template['dynamic']:
                    tokens.append(('punct', ')'))
                else:
                    tokens[template['token']] = (
                        'string', cooked(source[template['start'] + 1:i], '`'))
                templates.pop()
                expression = False
            i += 1
        elif source[i] == '`':
            templates.append({'start': i, 'token': len(tokens),
                              'braces': None, 'dynamic': False})
            tokens.append(('string', None))
            i += 1
        elif templates and source[i] == '}' and templates[-1]['braces'] == 0:
            tokens.append(('punct', ')'))
            templates[-1]['braces'] = None
            i += 1
        elif source[i].isspace():
            i += 1
        elif source.startswith('//', i):
            end = source.find('\n', i)
            i = len(source) if end < 0 else end + 1
        elif source.startswith('/*', i):
            end = source.find('*/', i + 2)
            i = len(source) if end < 0 else end + 2
        elif source[i] in "\"'":
            value, end = literal(source, i)
            tokens.append(('string', value))
            i, expression = end, False
        elif source[i] == '/':
            if expression is None:
                return []  # Ambiguous JS grammar, never inspect a possible pattern.
            if expression:
                end = regexp_end(source, i)
                if end is None:
                    return []
                tokens.append(('regexp', None))
                i, expression = end, False
            else:
                op = '/=' if source.startswith('/=', i) else '/'
                tokens.append(('punct', op))
                i, expression = i + len(op), True
        else:
            m = re.match(r'[\w$]+', source[i:])
            if m:
                property_name = bool(tokens and tokens[-1] in
                                     (('punct', '.'), ('punct', '?.')))
                possible_label = bool(tokens and tokens[-1] in
                                      (('word', 'break'), ('word', 'continue')))
                tokens.append(('word', m[0])); i += len(m[0])
                expression = (None if possible_label else
                              (m[0] in prefix_words or
                               (m[0] == 'of' and 'for' in parens)) and not property_name)
            else:
                symbol = source[i]
                if templates and symbol in ('{', '}'):
                    templates[-1]['braces'] += 1 if symbol == '{' else -1
                if source.startswith('...', i):
                    symbol = '...'
                elif source[i:i+2] in ('++', '--', '?.'):
                    symbol = source[i:i+2]
                if symbol == '(':
                    previous = tokens[-1] if tokens else None
                    control = (previous[1] if previous is not None
                               and previous[0] == 'word' and previous[1] in controls
                               and (len(tokens) < 2 or tokens[-2] not in
                                    (('punct', '.'), ('punct', '?.'))) else None)
                    # for await (...) has the same statement-body lexical goal.
                    if previous == ('word', 'await') and tokens[-2:] == [
                            ('word', 'for'), ('word', 'await')]:
                        control = 'for'
                    parens.append(control)
                    expression = True
                elif symbol == ')':
                    expression = bool(parens.pop()) if parens else None
                elif symbol == '}':
                    expression = None
                elif symbol in (']', '.', '?.'):
                    expression = False
                elif symbol not in ('++', '--'):
                    expression = True
                tokens.append(('punct', symbol)); i += len(symbol)
    return [] if templates else tokens


def static_fields(tokens):
    """Read only direct properties of the first, literal object argument.

    Nested objects, arrays and calls are property values, never tool arguments.
    Unknown expressions stay unknown; a later duplicate or spread can overwrite
    an earlier literal just as it can in JavaScript.
    """
    unknown = dict.fromkeys(('cmd', 'workdir', 'cwd'))
    if not tokens or tokens[0] != ('punct', '{'):
        return unknown
    stack, properties, part = ['}'], [], []
    pairs = {'{': '}', '[': ']', '(': ')'}
    for i, token in enumerate(tokens[1:], 1):
        if token[0] == 'punct':
            symbol = token[1]
            if symbol in pairs:
                stack.append(pairs[symbol])
            elif symbol in ('}', ']', ')'):
                if not stack or stack.pop() != symbol:
                    return unknown
                if not stack:
                    # Reject expressions such as {...} || anotherObject.
                    if i+1 < len(tokens) and tokens[i+1] != ('punct', ','):
                        return unknown
                    properties.append(part)
                    break
            elif symbol == ',' and len(stack) == 1:
                properties.append(part)
                part = []
                continue
        part.append(token)
    else:
        return unknown  # Incomplete object, never a partially decoded call.
    result = {}
    for prop in properties:
        if not prop:
            continue
        if prop[0] in (('punct', '.'), ('punct', '...'), ('punct', '[')):
            # Spread/computed keys can replace any field, including cwd.
            result.update(unknown)
            continue
        key = prop[0][1]
        if prop[0] in (('word', 'get'), ('word', 'set')) and len(prop) > 1:
            key = prop[1][1]
        if key in unknown:
            result[key] = (prop[2][1] if len(prop) == 3
                           and prop[1] == ('punct', ':')
                           and prop[2][0] == 'string' else None)
    return result


def tool_calls(source):
    """Yield calls on the bare tools binding and depth-aware static fields."""
    ts = js_tokens(source)
    for i in range(len(ts) - 3):
        if (ts[i] != ('word', 'tools') or ts[i + 1] != ('punct', '.')
                or (i > 0 and ts[i - 1] in (('punct', '.'), ('punct', '?.')))
                or ts[i + 2][0] != 'word' or ts[i + 3] != ('punct', '(')):
            continue
        name = ts[i + 2][1]
        depth, body = 1, []
        for token in ts[i + 4:]:
            if token == ('punct', '('): depth += 1
            if token == ('punct', ')'): depth -= 1
            if depth == 0: break
            body.append(token)
        yield name, static_fields(body) if depth == 0 else dict.fromkeys(('cmd', 'workdir', 'cwd'))


def inner_calls(source):
    return [(name, args.get('cmd')) for name, args in tool_calls(source)]


def prefix_hash(path, size):
    h = hashlib.sha256()
    with path.open('rb') as stream:
        remaining = size
        while remaining:
            block = stream.read(min(1024 * 1024, remaining))
            if not block: raise ValueError('source snapshot was truncated')
            h.update(block); remaining -= len(block)
    return h.hexdigest()
