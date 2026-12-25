package main

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strconv"
	"strings"
)

type findOption uint8

const (
	findTest findOption = iota
	findValue
	findAction
	findExec
)

var findOptions = map[string]findOption{
	"-name": findValue, "-iname": findValue, "-path": findValue,
	"-type": findValue, "-maxdepth": findValue, "-mindepth": findValue,
	"-newer": findValue, "-size": findValue, "-empty": findTest,
	"-prune": findTest, "-print": findAction, "-print0": findAction, "-exec": findExec,
	"-a": findTest, "-and": findTest, "-o": findTest, "-or": findTest, "-not": findTest,
}

type findEntry struct {
	path, display string
	info          fs.FileInfo
	prune         bool
}

type findExpr func(*findEntry) bool

type findParser struct {
	args           []string
	fs             *FS
	dir            string
	max, min       int
	print          func(string, string)
	exec           func([]string, []shellTaint) int
	origins        []shellTaint
	refused        bool
	batches        []*findBatch
	explicit       bool
	commandTooLong bool
}

type findBatch struct {
	command []string
	origins []shellTaint
	paths   []string
	bytes   int
	failed  bool
}

func (b *findBatch) flush(run func([]string, []shellTaint) int) {
	if len(b.paths) != 0 {
		b.failed = run(append(b.command, b.paths...), appendShellOrigins(b.origins, len(b.paths), traversalTaint)) != 0 || b.failed
		b.paths, b.bytes = b.paths[:0], 0
	}
}

func (p *findParser) parse(depth int) (findExpr, error) {
	if depth > 128 {
		return nil, fmt.Errorf("expression nesting limit exceeded")
	}
	// Each clause is an implicit or explicit conjunction. Disjunctions
	// short-circuit between clauses, as conjunctions do between predicates.
	var clauses [][]findExpr
	for {
		var clause []findExpr
		for len(p.args) != 0 && !contains([]string{")", "-o", "-or"}, p.args[0]) {
			if p.args[0] == "-a" || p.args[0] == "-and" {
				op := p.args[0]
				p.args = p.args[1:]
				if len(clause) == 0 || len(p.args) == 0 {
					return nil, fmt.Errorf("misplaced operator %s", op)
				}
			}
			expr, err := p.primary(depth)
			if err != nil {
				return nil, err
			}
			clause = append(clause, expr)
		}
		if len(clause) == 0 {
			return nil, fmt.Errorf("missing expression")
		}
		clauses = append(clauses, clause)
		if len(p.args) == 0 || p.args[0] == ")" {
			break
		}
		p.args = p.args[1:]
	}
	return func(e *findEntry) bool {
		for _, clause := range clauses {
			result := true
			for _, test := range clause {
				matched := test(e)
				if p.commandTooLong || p.refused {
					return false
				}
				if !matched {
					result = false
					break
				}
			}
			if result {
				return true
			}
		}
		return false
	}, nil
}

func (p *findParser) primary(depth int) (findExpr, error) {
	if depth > 128 || len(p.args) == 0 {
		return nil, fmt.Errorf("missing or overly nested expression")
	}
	arg := p.args[0]
	p.args = p.args[1:]
	switch arg {
	case "(":
		expr, err := p.parse(depth + 1)
		if err != nil {
			return nil, err
		}
		if len(p.args) == 0 || p.args[0] != ")" {
			return nil, fmt.Errorf("missing closing parenthesis")
		}
		p.args = p.args[1:]
		return expr, nil
	case "!", "-not":
		expr, err := p.primary(depth + 1)
		if err != nil {
			return nil, err
		}
		return func(e *findEntry) bool { return !expr(e) }, nil
	}
	spec, ok := findOptions[arg]
	if !ok {
		return nil, unsupportedf("option %s", arg)
	}
	var value string
	switch spec {
	case findValue:
		if len(p.args) == 0 {
			return nil, fmt.Errorf("%s requires an argument", arg)
		}
		value, p.args = p.args[0], p.args[1:]
	case findAction, findExec:
		p.explicit = true
	}
	switch arg {
	case "-name", "-iname", "-path":
		return func(e *findEntry) bool {
			if arg == "-path" {
				return searchGlobMatch(value, e.display)
			}
			name := path.Base(e.display)
			if arg == "-iname" {
				return searchGlobMatch(strings.ToLower(value), strings.ToLower(name))
			}
			return searchGlobMatch(value, name)
		}, nil
	case "-type":
		types := map[string]fs.FileMode{
			"f": 0, "d": fs.ModeDir, "c": fs.ModeDevice | fs.ModeCharDevice,
			"b": fs.ModeDevice, "l": fs.ModeSymlink, "p": fs.ModeNamedPipe,
			"s": fs.ModeSocket, "D": fs.ModeIrregular,
		}
		mode, ok := types[value]
		if !ok {
			return nil, fmt.Errorf("unknown argument to -type: %s", value)
		}
		return func(e *findEntry) bool { return e.info.Mode().Type() == mode }, nil
	case "-maxdepth", "-mindepth":
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("invalid depth %q", value)
		}
		if arg == "-maxdepth" {
			p.max = n
		} else {
			p.min = n
		}
		return func(*findEntry) bool { return true }, nil
	case "-newer":
		if refused := shellPathEscape(p.dir, value); refused != nil {
			return nil, refused
		}
		ref := resolve(p.dir, value)
		info, err := p.fs.Stat(ref)
		if err != nil {
			return nil, fmt.Errorf("%s: No such file or directory", quoteFindPath(value))
		}
		if !info.IsDir() && strings.HasSuffix(value, "/") {
			return nil, fmt.Errorf("%s: Not a directory", quoteFindPath(value))
		}
		return func(e *findEntry) bool { return e.info.ModTime().After(info.ModTime()) }, nil
	case "-size":
		return findSize(value)
	case "-empty":
		return func(e *findEntry) bool {
			if e.info.IsDir() {
				children, err := p.fs.List(e.path)
				return err == nil && len(children) == 0
			}
			return e.info.Mode().IsRegular() && e.info.Size() == 0
		}, nil
	case "-prune":
		return func(e *findEntry) bool { e.prune = true; return true }, nil
	case "-print", "-print0":
		separator := "\n"
		if arg == "-print0" {
			separator = "\x00"
		}
		return func(e *findEntry) bool { p.print(e.display, separator); return true }, nil
	case "-exec":
		return p.execExpr()
	default:
		return nil, fmt.Errorf("misplaced operator %s", arg)
	}
}

func findSize(value string) (findExpr, error) {
	units := map[byte]int64{'b': 512, 'c': 1, 'w': 2, 'k': 1 << 10, 'M': 1 << 20, 'G': 1 << 30}
	number := value
	unit := int64(512)
	if len(number) != 0 {
		if u, ok := units[number[len(number)-1]]; ok {
			unit = u
			number = number[:len(number)-1]
		}
	}
	sign := byte('=')
	if len(number) != 0 && (number[0] == '-' || number[0] == '+') {
		sign, number = number[0], number[1:]
	}
	n, err := strconv.ParseUint(number, 10, 63)
	if err != nil {
		return nil, fmt.Errorf("invalid -size argument %q", value)
	}
	return func(e *findEntry) bool {
		size := uint64((e.info.Size() + unit - 1) / unit)
		switch sign {
		case '+':
			return size > n
		case '-':
			return size < n
		default:
			return size == n
		}
	}, nil
}

func (p *findParser) execExpr() (findExpr, error) {
	origins := p.origins[len(p.origins)-len(p.args):]
	for i, arg := range p.args {
		switch {
		case arg == ";":
			command := p.args[:i]
			p.args = p.args[i+1:]
			if len(command) == 0 {
				return nil, fmt.Errorf("-exec requires a command")
			}
			remaining, replacements := utilityArgCap, 0
			for _, arg := range command {
				count := strings.Count(arg, "{}")
				remaining -= len(arg) - 2*count + 1 // Literal bytes and the argument terminator.
				if count > remaining-replacements {
					// A displayed path is always at least one byte long.
					remaining = -1
					break
				}
				replacements += count
			}
			return func(e *findEntry) bool {
				// Bound the entire expansion before allocating it. Division avoids
				// multiplying untrusted template and path lengths to check the cap.
				if remaining < 0 || replacements > 0 && len(e.display) > remaining/replacements {
					p.commandTooLong = true
					return false
				}
				argv := make([]string, len(command))
				labels := append([]shellTaint(nil), origins[:i]...)
				for i, arg := range command {
					argv[i] = strings.ReplaceAll(arg, "{}", e.display)
					if strings.Contains(arg, "{}") {
						labels[i] |= traversalTaint
					}
				}
				return p.exec(argv, labels) == 0
			}, nil
		case arg == "+" && i > 0 && p.args[i-1] == "{}":
			command := p.args[: i-1 : i-1]
			p.args = p.args[i+1:]
			if len(command) == 0 {
				return nil, fmt.Errorf("-exec requires a command")
			}
			baseBytes := 0
			for _, arg := range command {
				if strings.Contains(arg, "{}") {
					return nil, fmt.Errorf("Only one instance of {} is supported with -exec ... +")
				}
				baseBytes += len(arg) + 1
			}
			if baseBytes >= utilityArgCap {
				return nil, fmt.Errorf("-exec command exceeds argument limit")
			}
			batch := &findBatch{command: command, origins: origins[:i-1]}
			p.batches = append(p.batches, batch)
			return func(e *findEntry) bool {
				size := len(e.display) + 1
				if baseBytes+size > utilityArgCap {
					batch.failed = true
					return true
				}
				if baseBytes+batch.bytes+size > utilityArgCap {
					batch.flush(p.exec)
				}
				batch.paths = append(batch.paths, e.display)
				batch.bytes += size
				return true
			}, nil
		}
	}
	return nil, fmt.Errorf("-exec requires a terminating ; or {} +")
}

func quoteFindPath(p string) string {
	return "'" + strings.ReplaceAll(p, "'", "'\\''") + "'"
}

func (s *Shell) findCommand(ctx context.Context, args []string, out, errout io.Writer, dir string) int {
	return s.findWithInput(ctx, args, strings.NewReader(""), out, errout, dir)
}

func (s *Shell) findWithInput(ctx context.Context, args []string, in io.Reader, out, errout io.Writer, dir string) int {
	origins := shellOrigins(ctx, len(args)+1)[1:]
	if len(args) > 0 && args[0] == "--" {
		args, origins = args[1:], origins[1:]
	}
	i := 0
	for i < len(args) && !optionToken(args[i]) && !contains([]string{"!", "(", ")", ","}, args[i]) {
		i++
	}
	roots := args[:i]
	if len(roots) == 0 {
		roots = []string{"."}
	}
	if refused := checkShellPaths(dir, roots); refused != nil {
		return commandError(errout, "find", refused, refused.status)
	}
	p := findParser{
		args: args[i:], origins: origins, fs: s.fs, dir: dir, max: -1,
		print: func(name, sep string) { fmt.Fprint(out, name, sep) },
	}
	expr := func(*findEntry) bool { return true }
	if len(p.args) != 0 {
		var err error
		expr, err = p.parse(0)
		if err != nil {
			return commandError(errout, "find", err, 1)
		}
		if len(p.args) != 0 {
			return commandError(errout, "find", unsupportedf("option %s", p.args[0]), 1)
		}
	}
	release := acquireScan(ctx)
	if release == nil {
		fmt.Fprintln(errout, "find: search busy or cancelled; narrow your search")
		return 2
	}
	defer release()
	childCtx := context.WithValue(ctx, scanSlotKey{}, new(scanSlot))
	p.exec = func(argv []string, labels []shellTaint) int {
		if p.refused {
			return 1
		}
		status, _ := s.runUtility(childCtx, "find", argv, labels, in, out, errout, dir)
		if diagnostic, ok := errout.(*refusalOutput); ok && diagnostic.refusal != nil {
			p.refused = true
		}
		return status
	}
	visitCap := scanFileCap
	filter, fileOnly, simple := false, false, true
	for i, arg := range args {
		if arg == "-o" || arg == "-or" || arg == "!" || arg == "-not" || arg == "," {
			simple = false
		}
		if i+1 < len(args) {
			if (arg == "-name" || arg == "-iname") && !strings.ContainsAny(args[i+1], "*?[\\") {
				filter = true
			}
			if arg == "-type" && args[i+1] == "f" {
				fileOnly = true
			}
		}
	}
	if simple && fileOnly {
		for _, arg := range args {
			if arg == "-name" || arg == "-iname" || arg == "-path" {
				filter = true
			}
		}
	}
	if simple && filter {
		visitCap = len(s.fs.w.files) + len(s.fs.w.dirs) + overlayEntryCap
	}
	status, visited := 0, 0
	for _, root := range roots {
		r := resolve(dir, root)
		info, err := s.fs.Stat(r)
		switch {
		case err != nil || root == "":
			fmt.Fprintf(errout, "find: %s: No such file or directory\n", quoteFindPath(root))
			status = 1
			continue
		case !info.IsDir() && strings.HasSuffix(root, "/"):
			fmt.Fprintf(errout, "find: %s: Not a directory\n", quoteFindPath(root))
			status = 1
			continue
		}
		err = s.fs.walk(r, p.max, func(file string, _ bool, depth int) walkAction {
			visited++
			if ctx.Err() != nil || visited > visitCap {
				return stopWalk
			}
			if depth < p.min {
				return descend
			}
			display := root
			if depth != 0 {
				display = childDisplay(root, strings.TrimPrefix(file, strings.TrimSuffix(r, "/")+"/"))
			}
			info, err := s.fs.Stat(file)
			if err != nil {
				fmt.Fprintf(errout, "find: %s: No such file or directory\n", quoteFindPath(display))
				status = 1
				return skipChildren
			}
			e := findEntry{path: file, display: display, info: info}
			matched := expr(&e)
			if p.commandTooLong || p.refused {
				return stopWalk
			}
			if matched && !p.explicit {
				p.print(display, "\n")
			}
			if e.prune {
				return skipChildren
			}
			return descend
		})
		if p.refused {
			return 1
		}
		if p.commandTooLong {
			fmt.Fprintln(errout, "find: command too long")
			return 1
		}
		if err != nil {
			fmt.Fprintln(errout, "find:", err)
			status = 1
		}
		if visited > visitCap || ctx.Err() != nil {
			if ctx.Err() != nil {
				fmt.Fprintln(errout, "find: search cancelled; results are incomplete")
			} else {
				fmt.Fprintf(errout, "find: scan limit exceeded (%d entries); results are incomplete; narrow your search. Run ls %q to choose a subdirectory, then search that subdirectory, or use -maxdepth to limit traversal.\n", visitCap, root)
			}
			status = 2
			break
		}
	}
	for _, batch := range p.batches {
		batch.flush(p.exec)
		if batch.failed && status == 0 {
			status = 1
		}
	}
	return status
}
