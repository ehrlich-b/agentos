package main

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
)

type grepConfig struct {
	flags, mode, list, filename string
	patterns, paths             []string
	filters                     []commandOption
	before, after, max          int
	context                     bool
}

func parseGrep(name string, opts []commandOption, operands map[string][]string) (grepConfig, error) {
	cfg := grepConfig{max: -1, before: -1, after: -1, paths: operands["paths"]}
	contextLines := 0
	switch name {
	case "egrep":
		cfg.mode = "E"
	case "fgrep":
		cfg.mode = "F"
	}
	for _, opt := range opts {
		switch opt.name {
		case "e":
			cfg.patterns = append(cfg.patterns, strings.Split(opt.value, "\n")...)
		case "A", "B", "C", "m":
			value, _ := strconv.Atoi(opt.value)
			switch opt.name {
			case "A":
				cfg.after, cfg.context = value, true
			case "B":
				cfg.before, cfg.context = value, true
			case "C":
				contextLines, cfg.context = value, true
			case "m":
				cfg.max = value
			}
		case "F", "E", "G":
			if cfg.mode != "" && cfg.mode != opt.name {
				return cfg, fmt.Errorf("conflicting matchers specified")
			}
			cfg.mode = opt.name
		case "l", "L":
			cfg.list = opt.name
		case "h", "H":
			cfg.filename = opt.name
		case "g", "--include", "--exclude":
			cfg.filters = append(cfg.filters, opt)
		default:
			cfg.flags += opt.name
		}
	}
	if cfg.mode == "" {
		cfg.mode = "G"
	}
	if cfg.before < 0 {
		cfg.before = contextLines
	}
	if cfg.after < 0 {
		cfg.after = contextLines
	}
	if len(cfg.patterns) == 0 {
		cfg.patterns = strings.Split(operands["pattern"][0], "\n")
	}
	return cfg, nil
}

func (cfg grepConfig) has(flag byte) bool {
	return strings.IndexByte(cfg.flags, flag) >= 0
}

type grepMatcher struct {
	expr, next *regexp.Regexp
}

func (cfg grepConfig) matcher() (grepMatcher, error) {
	for i, expr := range cfg.patterns {
		switch cfg.mode {
		case "F":
			expr = regexp.QuoteMeta(expr)
		case "G":
			expr = breToRE2(expr)
		}
		cfg.patterns[i] = "(?:" + expr + ")"
	}
	expr := strings.Join(cfg.patterns, "|")
	if cfg.has('i') {
		expr = "(?i:" + expr + ")"
	}
	if cfg.has('x') {
		expr = "^(?:" + expr + ")$"
	} else if cfg.has('w') {
		// Capture the match separately from its surrounding non-word bytes.
		const boundary = "[^[:alnum:]_]"
		tail := "(" + expr + ")(?:" + boundary + "|$)"
		first, err := regexp.Compile("(?:^|" + boundary + ")" + tail)
		if err != nil {
			return grepMatcher{}, err
		}
		next, err := regexp.Compile(boundary + tail)
		if err != nil {
			return grepMatcher{}, err
		}
		first.Longest()
		next.Longest()
		return grepMatcher{first, next}, nil
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return grepMatcher{}, err
	}
	re.Longest()
	return grepMatcher{expr: re}, nil
}

func (m grepMatcher) matches(line string) bool {
	return m.expr.MatchString(line)
}

func (m grepMatcher) printMatches(line string, print func(string)) {
	if m.next == nil {
		for _, pos := range m.expr.FindAllStringIndex(line, -1) {
			if pos[0] != pos[1] {
				print(line[pos[0]:pos[1]])
			}
		}
		return
	}
	re := m.expr
	for offset := 0; offset <= len(line); {
		pos := re.FindStringSubmatchIndex(line[offset:])
		if pos == nil {
			break
		}
		if pos[2] != pos[3] {
			print(line[offset+pos[2] : offset+pos[3]])
		}
		// The trailing delimiter is also the next match's leading delimiter.
		offset += max(pos[3], 1)
		re = m.next
	}
}

func breToRE2(s string) string {
	var b strings.Builder
	inClass := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) {
			i++
			n := s[i]
			if inClass || !strings.ContainsRune("()+?|{}", rune(n)) {
				b.WriteByte('\\')
			}
			b.WriteByte(n)
			continue
		}
		if !inClass && strings.ContainsRune("()+?|{}", rune(c)) {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
		if c == '[' {
			inClass = true
		} else if c == ']' {
			inClass = false
		}
	}
	return b.String()
}

func (cfg grepConfig) allowed(file, dir string) bool {
	if len(cfg.filters) == 0 {
		return true
	}
	allowed := cfg.filters[0].name == "--exclude"
	for _, filter := range cfg.filters {
		if matchesSearchGlob(filter.value, file, dir) {
			allowed = filter.name != "--exclude"
		}
	}
	return allowed
}

func (s *Shell) grepCommand(ctx context.Context, name string, args []string, in io.Reader, out, errout io.Writer, dir string) int {
	return s.grep(ctx, name, args, in, out, errout, dir, scanFileCap, scanByteCap)
}

func (s *Shell) grep(ctx context.Context, name string, args []string, in io.Reader, out, errout io.Writer, dir string, fileCap, byteCap int) int {
	if name == "rg" {
		return s.rgCommand(ctx, args, in, out, errout, dir)
	}
	definition := searchCommandDefinitions[name]
	opts, operands, err := definition.parse(args, s.commandOptions[definition.Command])
	if err != nil {
		return definition.argumentError(errout, err)
	}
	cfg, err := parseGrep(name, opts, operands)
	if err != nil {
		return commandError(errout, name, err, 2)
	}
	if refused := checkShellPaths(dir, cfg.paths); refused != nil {
		return commandError(errout, name, refused, refused.status)
	}
	match, err := cfg.matcher()
	if err != nil {
		if parseErr, ok := err.(*syntax.Error); ok && parseErr.Code == syntax.ErrMissingBracket {
			fmt.Fprintln(errout, name+": Invalid regular expression")
			return 2
		}
		return commandError(errout, definition.file, fmt.Errorf("invalid pattern: %w", err), 2)
	}
	if cfg.max == 0 {
		return 1
	}
	recursive := cfg.has('r') || cfg.has('R')
	implicitRoot := recursive && len(cfg.paths) == 0
	if len(cfg.paths) == 0 {
		cfg.paths = []string{"-"}
		if recursive {
			cfg.paths[0] = "."
		}
	}
	needsSlot := len(cfg.paths) > 1
	for _, arg := range cfg.paths {
		if arg == "-" {
			data, err := io.ReadAll(io.LimitReader(in, int64(byteCap)+1))
			if err != nil {
				return 2
			}
			in = strings.NewReader(string(data))
		} else if recursive && s.fs.IsDir(resolve(dir, arg)) {
			needsSlot = true
		}
	}
	if needsSlot {
		release := acquireScan(ctx)
		if release == nil {
			fmt.Fprintln(errout, name+": search busy or cancelled; narrow your search")
			return 2
		}
		defer release()
	}

	files, bytes, visited := 0, 0, 0
	budgetHit, matched := false, false
	status := 1
	printed := false
	scan := func(display, data string, fromWalk bool) bool {
		files++
		bytes += len(data)
		if files > fileCap || bytes > byteCap {
			budgetHit = true
			return false
		}
		prefix := cfg.filename == "H" || cfg.filename != "h" && (fromWalk || len(cfg.paths) > 1)
		found := cfg.scanFile(ctx, match, name, display, data, prefix, out, errout, &printed)
		matched = matched || found
		return !(matched && cfg.has('q'))
	}
	for _, operand := range cfg.paths {
		if operand == "-" {
			b, err := io.ReadAll(io.LimitReader(in, int64(byteCap)+1))
			if err != nil {
				fmt.Fprintln(errout, name+":", err)
				status = 2
				continue
			}
			if !scan("(standard input)", string(b), false) {
				break
			}
			continue
		}
		root := resolve(dir, operand)
		data, file := s.fs.Read(root)
		if operand == "" {
			file = false
		}
		if file && !strings.HasSuffix(operand, "/") {
			if cfg.allowed(root, dir) && !scan(operand, data, false) {
				break
			}
			continue
		}
		if operand != "" && s.fs.IsDir(root) && recursive {
			_ = s.fs.Walk(root, -1, func(p string, isDir bool, _ int) bool {
				visited++
				if visited > fileCap || ctx.Err() != nil {
					budgetHit = true
					return false
				}
				if isDir {
					return true
				}
				rel := strings.TrimPrefix(p, strings.TrimSuffix(root, "/")+"/")
				display := rel
				if !implicitRoot {
					display = childDisplay(strings.TrimRight(operand, "/"), rel)
				}
				if !cfg.allowed(p, dir) {
					return true
				}
				data, _ := s.fs.Read(p)
				return scan(display, data, true)
			})
			if budgetHit || matched && cfg.has('q') {
				break
			}
			continue
		}
		if !cfg.has('s') {
			message := "No such file or directory"
			if operand != "" && s.fs.IsDir(root) {
				message = "Is a directory"
			} else if file {
				message = "Not a directory"
			}
			fmt.Fprintf(errout, "%s: %s: %s\n", name, operand, message)
		}
		status = 2
	}
	if budgetHit || ctx.Err() != nil {
		fmt.Fprintln(errout, name+": scan limit exceeded or cancelled; results are incomplete; narrow your search")
		return 2
	}
	if matched && (status != 2 || cfg.has('q')) {
		return 0
	}
	return status
}

func (cfg grepConfig) scanFile(ctx context.Context, match grepMatcher, name, display, data string, prefix bool, out, errout io.Writer, printed *bool) bool {
	binary := strings.ContainsRune(data, 0)
	count, end, last := 0, 0, -1
	var lines []string
	if data != "" {
		lines = strings.Split(strings.TrimSuffix(data, "\n"), "\n")
	}
	showContext := cfg.context && !cfg.has('o')
	print := func(index int, sep, text string) {
		if prefix {
			fmt.Fprint(out, display, sep)
		}
		if cfg.has('n') {
			fmt.Fprint(out, index+1, sep)
		}
		fmt.Fprintln(out, text)
	}
	for i, line := range lines {
		if ctx.Err() != nil {
			return false
		}
		selected := (cfg.max < 0 || count < cfg.max) && match.matches(line) != cfg.has('v')
		if selected {
			count++
			if cfg.has('q') {
				return true
			}
			if cfg.list != "" {
				break
			}
			if !cfg.has('c') {
				if binary {
					fmt.Fprintf(errout, "%s: %s: binary file matches\n", name, display)
					break
				}
				switch {
				case showContext:
					start := max(last+1, i-cfg.before)
					if *printed && (last < 0 || start > last+1) {
						fmt.Fprintln(out, "--")
					}
					for j := start; j < i; j++ {
						print(j, "-", lines[j])
					}
					print(i, ":", line)
					*printed, last, end = true, i, i+min(cfg.after, len(lines)-1-i)
				case cfg.has('o'):
					if !cfg.has('v') {
						match.printMatches(line, func(part string) { print(i, ":", part) })
					}
				default:
					print(i, ":", line)
				}
			}
		} else if showContext && last >= 0 && i <= end {
			print(i, "-", line)
			last = i
		}
		if cfg.max == count && i >= end {
			break
		}
	}
	switch {
	case cfg.has('q'):
	case cfg.list == "l" && count != 0, cfg.list == "L" && count == 0:
		fmt.Fprintln(out, display)
	case cfg.list == "" && cfg.has('c'):
		if prefix {
			fmt.Fprint(out, display, ":")
		}
		fmt.Fprintln(out, count)
	}
	return count != 0
}
