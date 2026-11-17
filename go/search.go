package main

import (
	"context"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
)

const scanFileCap = 4096
const scanByteCap = 64 << 20

var scanSlots = make(chan struct{}, 2)

func acquireScan(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case scanSlots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *Shell) grepCommand(ctx context.Context, name string, args []string, in io.Reader, out, errout io.Writer, dir string) int {
	if !acquireScan(ctx) {
		fmt.Fprintln(errout, name+": search busy or cancelled; narrow your search")
		return 2
	}
	defer func() { <-scanSlots }()
	var flags, pattern string
	var paths, include, exclude []string
	max := -1
	recursive := name == "rg"
	literal := name == "fgrep"
	seenPattern := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			args = args[i+1:]
			for _, v := range args {
				if !seenPattern {
					pattern = v
					seenPattern = true
				} else {
					paths = append(paths, v)
				}
			}
			break
		}
		if strings.HasPrefix(a, "--include=") {
			include = append(include, strings.TrimPrefix(a, "--include="))
			continue
		}
		if strings.HasPrefix(a, "--exclude=") {
			exclude = append(exclude, strings.TrimPrefix(a, "--exclude="))
			continue
		}
		if a == "-e" || a == "-g" || a == "-m" {
			if i+1 >= len(args) {
				fmt.Fprintln(errout, name+": missing option argument")
				return 2
			}
			i++
			switch a {
			case "-e":
				pattern = args[i]
				seenPattern = true
			case "-g":
				include = append(include, args[i])
			case "-m":
				max, _ = strconv.Atoi(args[i])
			}
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags += strings.TrimPrefix(a, "-")
			continue
		}
		if !seenPattern {
			pattern = a
			seenPattern = true
		} else {
			paths = append(paths, a)
		}
	}
	if !seenPattern {
		fmt.Fprintln(errout, name+": missing pattern")
		return 2
	}
	recursive = recursive || strings.ContainsAny(flags, "rR")
	literal = literal || strings.Contains(flags, "F")
	expr := pattern
	if literal {
		expr = regexp.QuoteMeta(expr)
	} else if name == "grep" && !strings.Contains(flags, "E") {
		expr = breToRE2(expr)
	}
	if strings.Contains(flags, "w") {
		expr = `\b(?:` + expr + `)\b`
	}
	if strings.Contains(flags, "i") {
		expr = "(?i)" + expr
	}
	re, e := regexp.Compile(expr)
	if e != nil {
		fmt.Fprintf(errout, "%s: %v\n", name, e)
		return 2
	}
	if len(paths) == 0 {
		if name == "rg" {
			paths = []string{"."}
		} else {
			paths = []string{"-"}
		}
	}
	type item struct{ display, data string }
	var files []item
	fileCount, byteCount := 0, 0
	visited := 0
	budgetHit := false
	addFile := func(display, data string) {
		fileCount++
		byteCount += len(data)
		if fileCount > scanFileCap || byteCount > scanByteCap {
			budgetHit = true
			return
		}
		files = append(files, item{display, data})
	}
	allowed := func(p string) bool {
		for _, g := range exclude {
			if ok, _ := path.Match(g, path.Base(p)); ok {
				return false
			}
		}
		if len(include) == 0 {
			return true
		}
		for _, g := range include {
			if ok, _ := path.Match(g, path.Base(p)); ok {
				return true
			}
			if ok, _ := path.Match(g, p); ok {
				return true
			}
		}
		return false
	}
	status := 0
	for _, a := range paths {
		if a == "-" {
			b, e := io.ReadAll(io.LimitReader(in, 64<<20))
			if e != nil {
				return 2
			}
			addFile("", string(b))
			continue
		}
		root := resolve(dir, a)
		if data, ok := s.fs.Read(root); ok {
			if allowed(a) {
				addFile(a, data)
			}
			continue
		}
		if !s.fs.IsDir(root) {
			if !strings.Contains(flags, "s") {
				fmt.Fprintf(errout, "%s: %s: No such file\n", name, a)
			}
			status = 2
			continue
		}
		if !recursive {
			fmt.Fprintf(errout, "%s: %s: Is a directory\n", name, a)
			status = 2
			continue
		}
		_ = s.fs.Walk(root, -1, func(p string, isDir bool, _ int) bool {
			if ctx.Err() != nil {
				return false
			}
			visited++
			if visited > scanFileCap {
				budgetHit = true
				return false
			}
			if !isDir {
				rel := strings.TrimPrefix(strings.TrimPrefix(p, root), "/")
				display := path.Join(a, rel)
				if a == "." {
					display = rel
				}
				if allowed(display) {
					data, _ := s.fs.Read(p)
					addFile(display, data)
					if budgetHit {
						return false
					}
				}
			}
			return true
		})
	}
	if budgetHit {
		fmt.Fprintln(errout, name+": scan limit exceeded; results are incomplete; narrow your search")
	}
	matched := false
	scanned := 0
	for _, f := range files {
		count := 0
		lines := strings.Split(strings.TrimSuffix(f.data, "\n"), "\n")
		if f.data == "" {
			lines = nil
		}
		for i, line := range lines {
			scanned += len(line)
			if scanned > 64<<20 {
				fmt.Fprintln(errout, name+": scan limit exceeded")
				return 2
			}
			if ctx.Err() != nil {
				return 2
			}
			found := re.MatchString(line)
			if strings.Contains(flags, "v") {
				found = !found
			}
			if !found {
				continue
			}
			matched = true
			count++
			if strings.Contains(flags, "q") {
				if budgetHit {
					return 2
				}
				return 0
			}
			if strings.ContainsAny(flags, "lLc") {
				if max >= 0 && count >= max {
					break
				}
				continue
			}
			prefix := ""
			if name == "rg" || strings.Contains(flags, "H") || len(files) > 1 {
				if !strings.Contains(flags, "h") && f.display != "" {
					prefix = f.display + ":"
				}
			}
			if name == "rg" || strings.Contains(flags, "n") {
				prefix += strconv.Itoa(i+1) + ":"
			}
			if strings.Contains(flags, "o") && !strings.Contains(flags, "v") {
				for _, part := range re.FindAllString(line, -1) {
					fmt.Fprintln(out, prefix+part)
				}
			} else {
				fmt.Fprintln(out, prefix+line)
			}
			if max >= 0 && count >= max {
				break
			}
		}
		if strings.Contains(flags, "l") && count > 0 {
			fmt.Fprintln(out, f.display)
		}
		if strings.Contains(flags, "L") && count == 0 {
			fmt.Fprintln(out, f.display)
			matched = true
		}
		if strings.Contains(flags, "c") {
			if len(files) > 1 || strings.Contains(flags, "H") {
				fmt.Fprintf(out, "%s:", f.display)
			}
			fmt.Fprintln(out, count)
		}
	}
	if budgetHit {
		return 2
	}
	if status != 0 {
		return status
	}
	if !matched {
		return 1
	}
	return 0
}
func breToRE2(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) {
			i++
			n := s[i]
			if strings.ContainsRune("()+?|{}", rune(n)) {
				b.WriteByte(n)
			} else {
				b.WriteByte('\\')
				b.WriteByte(n)
			}
		} else {
			if strings.ContainsRune("()+?|{}", rune(c)) {
				b.WriteByte('\\')
			}
			b.WriteByte(c)
		}
	}
	return b.String()
}
func (s *Shell) findCommand(ctx context.Context, args []string, out, errout io.Writer, dir string) int {
	if !acquireScan(ctx) {
		fmt.Fprintln(errout, "find: search busy or cancelled; narrow your search")
		return 2
	}
	defer func() { <-scanSlots }()
	var roots []string
	i := 0
	for i < len(args) && !strings.HasPrefix(args[i], "-") {
		roots = append(roots, args[i])
		i++
	}
	if len(roots) == 0 {
		roots = []string{"."}
	}
	type pred struct{ kind, value string }
	var ps []pred
	max := -1
	min := 0
	separator := "\n"
	for i < len(args) {
		a := args[i]
		i++
		if a == "-print" || a == "-print0" {
			if a == "-print0" {
				separator = "\x00"
			}
			continue
		}
		if a != "-name" && a != "-iname" && a != "-path" && a != "-type" && a != "-maxdepth" && a != "-mindepth" {
			fmt.Fprintf(errout, "find: unsupported predicate %s\n", a)
			return 1
		}
		if i >= len(args) {
			fmt.Fprintf(errout, "find: %s requires an argument\n", a)
			return 1
		}
		v := args[i]
		i++
		if a == "-maxdepth" {
			max, _ = strconv.Atoi(v)
		} else if a == "-mindepth" {
			min, _ = strconv.Atoi(v)
		} else {
			ps = append(ps, pred{a, v})
		}
	}
	status := 0
	visited := 0
	budgetHit := false
	for _, root := range roots {
		r := resolve(dir, root)
		e := s.fs.Walk(r, max, func(p string, isDir bool, depth int) bool {
			visited++
			if ctx.Err() != nil || visited > scanFileCap {
				budgetHit = true
				return false
			}
			if max >= 0 && depth > max {
				return true
			}
			if depth < min {
				return true
			}
			rel := strings.TrimPrefix(strings.TrimPrefix(p, r), "/")
			display := root
			if rel != "" {
				display = path.Join(root, rel)
				if root == "." {
					display = "./" + rel
				}
			}
			for _, p := range ps {
				switch p.kind {
				case "-type":
					if (p.value == "d") != isDir || p.value != "d" && p.value != "f" {
						return true
					}
				case "-name", "-iname", "-path":
					v := path.Base(display)
					pattern := p.value
					if p.kind == "-path" {
						v = display
					}
					if p.kind == "-iname" {
						v = strings.ToLower(v)
						pattern = strings.ToLower(pattern)
					}
					if ok, _ := path.Match(pattern, v); !ok {
						return true
					}
				}
			}
			fmt.Fprint(out, display, separator)
			return true
		})
		if e != nil {
			fmt.Fprintf(errout, "find: %v\n", e)
			status = 1
		}
		if budgetHit {
			if ctx.Err() != nil {
				fmt.Fprintln(errout, "find: search cancelled; results are incomplete")
			} else {
				fmt.Fprintf(errout, "find: scan limit exceeded (%d entries); results are incomplete; narrow your search. Run ls %q to choose a subdirectory, then search that subdirectory, or use -maxdepth to limit traversal.\n", scanFileCap, root)
			}
			return 2
		}
	}
	return status
}
