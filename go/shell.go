package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

var commandNames = []string{"bash", "cat", "head", "tail", "wc", "ls", "grep", "egrep", "fgrep", "rg", "find", "sed", "sort", "mkdir", "touch", "cp", "mv", "rm", "tee", "xargs", "basename", "dirname", "date", "true", "false", "lake", "lean", "elan", "which", "uniq", "cut", "tr", "nl", "diff", "git", "sh", "env", "id", "uname", "seq", "awk", "lean_check", "python3", "python", "perl"}

type Shell struct {
	fs          *FS
	cwd         string
	census      map[string]int
	randomSeed  uint64
	leanCheck   func(context.Context, string, string) (string, bool)
	leanTimeout time.Duration
	mu          sync.Mutex
}

func NewShell(f *FS) *Shell { return &Shell{fs: f, cwd: "/work/tauceti", census: map[string]int{}} }
func resolve(dir, p string) string {
	if strings.HasPrefix(p, "/") {
		return clean(p)
	}
	return clean(path.Join(dir, p))
}

type virtualFile struct {
	f                *FS
	p                string
	data             *strings.Reader
	writable, append bool
	off              int64
}

// nullFile is entirely virtual: it never opens the host's device.
type nullFile struct{}

func (nullFile) Read([]byte) (int, error)    { return 0, io.EOF }
func (nullFile) Write(p []byte) (int, error) { return len(p), nil }
func (nullFile) Close() error                { return nil }

func (v *virtualFile) Read(p []byte) (int, error) { return v.data.Read(p) }
func (v *virtualFile) Write(p []byte) (int, error) {
	if !v.writable {
		return 0, fs.ErrPermission
	}
	old, _ := v.f.Read(v.p)
	if v.append {
		v.off = int64(len(old))
	}
	if v.off > int64(len(old)) {
		old += strings.Repeat("\x00", int(v.off)-len(old))
	}
	end := int(v.off) + len(p)
	if end > len(old) {
		old += strings.Repeat("\x00", end-len(old))
	}
	s := old[:v.off] + string(p) + old[end:]
	if err := v.f.Write(v.p, s); err != nil {
		return 0, err
	}
	v.off = int64(end)
	return len(p), nil
}
func (v *virtualFile) Close() error { return nil }

type limitedOutput struct {
	first, last []byte
	total       int
	mu          sync.Mutex
}

func (o *limitedOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := len(p)
	o.total += n
	if len(o.first) < 8192 {
		k := 8192 - len(o.first)
		if k > len(p) {
			k = len(p)
		}
		o.first = append(o.first, p[:k]...)
		p = p[k:]
	}
	o.last = append(o.last, p...)
	if len(o.last) > 4096 {
		o.last = append([]byte(nil), o.last[len(o.last)-4096:]...)
	}
	return n, nil
}
func (o *limitedOutput) String() string {
	if o.total <= len(o.first)+len(o.last) {
		return string(o.first) + string(o.last)
	}
	return string(o.first) + fmt.Sprintf("\n... [%d bytes omitted] ...\n", o.total-len(o.first)-len(o.last)) + string(o.last)
}
func shellExitStatus(err error) int {
	if err == nil {
		return 0
	}
	var status interp.ExitStatus
	if errors.As(err, &status) {
		return int(status)
	}
	return 1
}
func shellCommandWords(cmd string) []string {
	tree, err := syntax.NewParser().Parse(strings.NewReader(cmd), "")
	if err != nil {
		return nil
	}
	var words []string
	syntax.Walk(tree, func(n syntax.Node) bool {
		if c, ok := n.(*syntax.CallExpr); ok && len(c.Args) > 0 {
			if lit := c.Args[0].Lit(); lit != "" {
				words = append(words, lit)
			}
		}
		return true
	})
	return words
}
func (s *Shell) Run(ctx context.Context, cmd string) (string, error) {
	out := &limitedOutput{}
	err := s.run(ctx, cmd, s.cwd, strings.NewReader(""), out, out, true)
	return out.String(), err
}
func (s *Shell) run(ctx context.Context, cmd, dir string, input io.Reader, stdout, stderr io.Writer, saveDir bool) error {
	timeout := 30 * time.Second
	if s.leanCheck != nil && strings.Contains(cmd, "lean_check") {
		timeout = s.leanTimeout
		if timeout <= 0 {
			timeout = defaultLeanTimeout
		}
		// Give the check's own deadline time to return a retryable tool result.
		timeout += time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if len(cmd) > 1<<20 {
		return fmt.Errorf("shell command exceeds 1 MiB limit")
	}
	tree, err := syntax.NewParser().Parse(strings.NewReader(cmd), "")
	if err != nil {
		return err
	}
	var unsupported string
	syntax.Walk(tree, func(n syntax.Node) bool {
		switch x := n.(type) {
		case *syntax.TimeClause:
			unsupported = "time"
		case *syntax.WhileClause, *syntax.ForClause, *syntax.FuncDecl:
			unsupported = "loops and functions"
		case *syntax.Stmt:
			if x.Background || x.Coprocess || x.Disown {
				unsupported = "background jobs"
			}
		}
		return true
	})
	if unsupported != "" {
		return fmt.Errorf("%s unavailable", unsupported)
	}
	runner, err := interp.New(func(r *interp.Runner) error { r.Dir = dir; return nil }, interp.Env(expand.ListEnviron("HOME=/home/agent", "USER=agent", "PATH=/bin:/usr/bin", "PWD="+dir, "LANG=C.UTF-8", "TERM=dumb", "SHELL=/bin/bash", "UID=1000", "EUID=1000", "GID=1000")), interp.StdIO(input, stdout, stderr),
		interp.OpenHandler(func(ctx context.Context, p string, flag int, perm os.FileMode) (io.ReadWriteCloser, error) {
			p = resolve(interp.HandlerCtx(ctx).Dir, p)
			if p == "/dev/null" {
				if flag&os.O_CREATE != 0 && flag&os.O_EXCL != 0 {
					return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrExist}
				}
				return nullFile{}, nil
			}
			text, exists := s.fs.Read(p)
			write := flag&(os.O_WRONLY|os.O_RDWR) != 0
			if s.fs.IsDir(p) {
				return nil, &fs.PathError{Op: "open", Path: p, Err: fmt.Errorf("is a directory")}
			}
			if !exists && flag&os.O_CREATE == 0 {
				return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
			}
			if flag&os.O_CREATE != 0 && flag&os.O_EXCL != 0 && exists {
				return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrExist}
			}
			if write && (!exists || flag&os.O_TRUNC != 0) {
				if err := s.fs.Write(p, ""); err != nil {
					return nil, &fs.PathError{Op: "open", Path: p, Err: err}
				}
				text = ""
			}
			return &virtualFile{f: s.fs, p: p, data: strings.NewReader(text), writable: write, append: flag&os.O_APPEND != 0}, nil
		}),
		interp.StatHandler(func(_ context.Context, p string, _ bool) (fs.FileInfo, error) { return s.fs.Stat(p) }),
		interp.AccessHandler(func(_ context.Context, p string, _ interp.AccessMode) error { _, err := s.fs.Stat(p); return err }),
		interp.ReadDirHandler2(func(ctx context.Context, p string) ([]fs.DirEntry, error) {
			p = resolve(interp.HandlerCtx(ctx).Dir, p)
			entries, err := s.fs.List(p)
			if err != nil {
				return nil, &fs.PathError{Op: "readdir", Path: p, Err: fs.ErrNotExist}
			}
			out := make([]fs.DirEntry, 0, len(entries))
			for _, e := range entries {
				out = append(out, fs.FileInfoToDirEntry(fileInfo{e.name, e.size, e.isDir}))
			}
			return out, nil
		}),
		interp.ProcSubstHandler(func(context.Context, syntax.ProcOperator) (*interp.ProcSubstFile, error) {
			return nil, fmt.Errorf("process substitution unavailable")
		}),
		interp.CallHandler(func(_ context.Context, args []string) ([]string, error) {
			if args[0] == "eval" || args[0] == "source" || args[0] == "." || args[0] == "exec" {
				return append([]string{"agentos-disabled-builtin"}, args[1:]...), nil
			}
			if args[0] == "builtin" {
				return append([]string{"agentos-disabled-builtin"}, args[1:]...), nil
			}
			if args[0] == "pwd" {
				return []string{"pwd", "-L"}, nil
			}
			if len(args) > 1 && args[0] == "command" && args[1] != "-v" && args[1] != "-V" {
				return append([]string{"agentos-disabled-command"}, args[1:]...), nil
			}
			if len(args) > 0 && (args[0] == "type" || args[0] == "hash" || args[0] == "command" && len(args) > 1 && (args[1] == "-v" || args[1] == "-V")) {
				n := 1
				if args[0] == "command" {
					n = 2
				}
				return append([]string{"which"}, args[n:]...), nil
			}
			return args, nil
		}),
		interp.ExecHandlers(func(_ interp.ExecHandlerFunc) interp.ExecHandlerFunc { return s.exec }),
	)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.randomSeed++
	seedValue := s.randomSeed
	s.mu.Unlock()
	seed, _ := syntax.NewParser().Parse(strings.NewReader(fmt.Sprintf("RANDOM=%d", seedValue)), "")
	if err = runner.Run(ctx, seed); err != nil {
		return err
	}
	err = runner.Run(ctx, tree)
	runner.WaitBackground()
	if saveDir {
		s.cwd = runner.Dir
	}
	return err
}
func (s *Shell) exec(ctx context.Context, args []string) error {
	h := interp.HandlerCtx(ctx)
	name := path.Base(args[0])
	code := s.command(ctx, name, args[1:], h.Stdin, h.Stdout, h.Stderr, h.Dir)
	if code != 0 {
		return interp.NewExitStatus(uint8(code))
	}
	return nil
}
func (s *Shell) command(ctx context.Context, name string, args []string, in io.Reader, out, errout io.Writer, dir string) int {
	fail := func(format string, a ...any) int { fmt.Fprintf(errout, name+": "+format+"\n", a...); return 1 }
	read := func(p string) (string, bool) {
		if p == "-" {
			b, e := io.ReadAll(io.LimitReader(in, 64<<20))
			return string(b), e == nil
		}
		v, ok := s.fs.Read(resolve(dir, p))
		if !ok {
			fail("%s: No such file", p)
		}
		return v, ok
	}
	switch name {
	case "bash", "sh":
		if len(args) != 2 || args[0] != "-c" {
			return fail("only -c COMMAND is supported")
		}
		e := s.run(ctx, args[1], dir, in, out, errout, false)
		if e != nil {
			return shellExitStatus(e)
		}
		return 0
	case "env":
		if len(args) != 0 {
			return fail("arguments are not supported")
		}
		fmt.Fprintf(out, "HOME=/home/agent\nUSER=agent\nPATH=/bin:/usr/bin\nPWD=%s\nLANG=C.UTF-8\nTERM=dumb\nSHELL=/bin/bash\n", dir)
		return 0
	case "id":
		if len(args) != 0 {
			return fail("arguments are not supported")
		}
		fmt.Fprintln(out, "uid=1000(agent) gid=1000(agent) groups=1000(agent)")
		return 0
	case "uname":
		if len(args) == 0 {
			args = []string{"-s"}
		}
		flags := strings.Join(args, "")
		if flags == "-a" {
			fmt.Fprintln(out, "Linux agentos 0.0.0 #1 x86_64 GNU/Linux")
			return 0
		}
		var values []string
		for _, c := range strings.TrimPrefix(flags, "-") {
			switch c {
			case 's':
				values = append(values, "Linux")
			case 'r':
				values = append(values, "0.0.0")
			case 'm':
				values = append(values, "x86_64")
			default:
				return fail("unsupported option: %c", c)
			}
		}
		fmt.Fprintln(out, strings.Join(values, " "))
		return 0
	case "seq":
		if len(args) < 1 || len(args) > 3 {
			return fail("expected LAST, FIRST LAST, or FIRST STEP LAST")
		}
		nums := []int{}
		for _, a := range args {
			n, e := strconv.Atoi(a)
			if e != nil {
				return fail("invalid number: %s", a)
			}
			nums = append(nums, n)
		}
		first, step, last := 1, 1, nums[0]
		if len(nums) > 1 {
			first, last = nums[0], nums[len(nums)-1]
		}
		if len(nums) == 3 {
			step = nums[1]
		}
		if step == 0 {
			return fail("zero increment")
		}
		for i, n := first, 0; step > 0 && i <= last || step < 0 && i >= last; n++ {
			if n >= 100000 {
				return fail("output limit exceeded")
			}
			if ctx.Err() != nil {
				return fail("cancelled")
			}
			fmt.Fprintln(out, i)
			next := i + step
			if step > 0 && next < i || step < 0 && next > i {
				break
			}
			i = next
		}
		return 0
	case "awk":
		return s.awkCommand(args, in, out, errout, dir)
	case "true":
		return 0
	case "false":
		return 1
	case "python3", "python", "perl":
		fmt.Fprintln(out, "This machine has no Python or Perl; use awk, sed, grep or the tools.")
		return 1
	case "lean_check":
		if len(args) > 1 {
			return fail("expected at most one path")
		}
		if s.leanCheck == nil {
			return fail("available only during a task attempt")
		}
		p := ""
		if len(args) == 1 {
			p = args[0]
		}
		result, ok := s.leanCheck(ctx, dir, p)
		fmt.Fprintln(out, result)
		if !ok {
			return 1
		}
		return 0
	case "lake", "lean", "elan":
		return fail("Lean runs through the lean_check tool")
	case "which":
		status := 0
		for _, a := range args {
			found := false
			for _, n := range commandNames {
				if a == n {
					found = true
					break
				}
			}
			if found {
				fmt.Fprintln(out, "/bin/"+a)
			} else {
				status = 1
			}
		}
		return status
	case "date":
		fmt.Fprintln(out, epoch.Format("Mon Jan _2 15:04:05 MST 2006"))
		return 0
	case "basename":
		if len(args) == 0 {
			return fail("missing operand")
		}
		fmt.Fprintln(out, path.Base(args[0]))
		return 0
	case "dirname":
		if len(args) == 0 {
			return fail("missing operand")
		}
		fmt.Fprintln(out, path.Dir(args[0]))
		return 0
	case "cat":
		numbered := false
		if len(args) > 0 && args[0] == "-n" {
			numbered = true
			args = args[1:]
		}
		if len(args) == 0 {
			args = []string{"-"}
		}
		n := 1
		status := 0
		for _, a := range args {
			v, ok := read(a)
			if !ok {
				status = 1
				continue
			}
			if !numbered {
				io.WriteString(out, v)
			} else {
				for _, l := range strings.SplitAfter(v, "\n") {
					if l != "" {
						fmt.Fprintf(out, "%6d\t%s", n, l)
						n++
					}
				}
			}
		}
		return status
	case "ls":
		return s.listCommand(args, out, errout, dir)
	case "mkdir":
		for _, a := range args {
			if a != "-p" {
				if e := s.fs.Mkdir(resolve(dir, a)); e != nil {
					return fail("%v", e)
				}
			}
		}
		return 0
	case "touch":
		for _, a := range args {
			p := resolve(dir, a)
			if !s.fs.Exists(p) {
				if e := s.fs.Write(p, ""); e != nil {
					return fail("%v", e)
				}
			}
		}
		return 0
	case "rm":
		recursive, force := false, false
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				recursive = recursive || strings.ContainsAny(a, "rR")
				force = force || strings.Contains(a, "f")
			}
		}
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			p := resolve(dir, a)
			if s.fs.IsDir(p) {
				if !recursive {
					return fail("%s: is a directory", a)
				}
				if p == "/" {
					return fail("refusing to remove root")
				}
				var paths []string
				_ = s.fs.Walk(p, -1, func(p string, isDir bool, depth int) bool { paths = append(paths, p); return true })
				for i := len(paths) - 1; i >= 0; i-- {
					s.fs.RemoveTreeEntry(paths[i])
				}
				continue
			}
			if !s.fs.Remove(p) && !force {
				return fail("%s: cannot remove", a)
			}
		}
		return 0
	case "cp", "mv":
		if len(args) != 2 {
			return fail("expected two paths")
		}
		v, ok := read(args[0])
		if !ok {
			return 1
		}
		dest := resolve(dir, args[1])
		if s.fs.IsDir(dest) {
			dest = path.Join(dest, path.Base(args[0]))
		}
		if e := s.fs.Write(dest, v); e != nil {
			return fail("%v", e)
		}
		if name == "mv" {
			s.fs.Remove(resolve(dir, args[0]))
		}
		return 0
	case "xargs":
		nul := false
		replace := ""
		for len(args) > 0 && strings.HasPrefix(args[0], "-") {
			a := args[0]
			args = args[1:]
			switch {
			case a == "-0":
				nul = true
			case a == "-I":
				if len(args) == 0 {
					return fail("-I requires an argument")
				}
				replace, args = args[0], args[1:]
			case strings.HasPrefix(a, "-I") && len(a) > 2:
				replace = a[2:]
			case a == "--":
				goto xargsOptionsDone
			default:
				return fail("unsupported option %s", a)
			}
		}
	xargsOptionsDone:
		b, e := io.ReadAll(io.LimitReader(in, 64<<20))
		if e != nil {
			return fail("%v", e)
		}
		var words []string
		if nul {
			if len(b) > 0 {
				words = strings.Split(string(b), "\x00")
				if b[len(b)-1] == 0 {
					words = words[:len(words)-1]
				}
			}
		} else if replace != "" {
			if len(b) > 0 {
				words = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
			}
		} else {
			words, e = splitXargs(string(b))
			if e != nil {
				return fail("%v", e)
			}
		}
		if len(args) == 0 {
			args = []string{"echo"}
		}
		run := func(argv []string) int {
			if argv[0] == "echo" {
				fmt.Fprintln(out, strings.Join(argv[1:], " "))
				return 0
			}
			return s.command(ctx, path.Base(argv[0]), argv[1:], strings.NewReader(""), out, errout, dir)
		}
		if replace != "" {
			status := 0
			for _, word := range words {
				argv := make([]string, len(args))
				for i, arg := range args {
					argv[i] = strings.ReplaceAll(arg, replace, word)
				}
				if run(argv) != 0 {
					status = 1
				}
			}
			return status
		}
		return run(append(args, words...))
	case "tee":
		b, e := io.ReadAll(io.LimitReader(in, 64<<20))
		if e != nil {
			return fail("%v", e)
		}
		out.Write(b)
		for _, a := range args {
			if e := s.fs.Write(resolve(dir, a), string(b)); e != nil {
				return fail("%v", e)
			}
		}
		return 0
	case "head", "tail":
		n := 10
		if len(args) > 0 && strings.HasPrefix(args[0], "-") {
			v := strings.TrimPrefix(args[0], "-")
			args = args[1:]
			if v == "n" && len(args) > 0 {
				v = args[0]
				args = args[1:]
			}
			if k, e := strconv.Atoi(v); e == nil {
				n = k
			}
		}
		if len(args) == 0 {
			args = []string{"-"}
		}
		for _, a := range args {
			v, ok := read(a)
			if !ok {
				return 1
			}
			lines := strings.SplitAfter(v, "\n")
			if lines[len(lines)-1] == "" {
				lines = lines[:len(lines)-1]
			}
			if n < 0 {
				n = 0
			}
			if n > len(lines) {
				n = len(lines)
			}
			if name == "head" {
				lines = lines[:n]
			} else {
				lines = lines[len(lines)-n:]
			}
			io.WriteString(out, strings.Join(lines, ""))
		}
		return 0
	case "wc":
		flags := ""
		for len(args) > 0 && strings.HasPrefix(args[0], "-") {
			flags += strings.TrimPrefix(args[0], "-")
			args = args[1:]
		}
		if len(args) == 0 {
			args = []string{"-"}
		}
		for _, a := range args {
			v, ok := read(a)
			if !ok {
				return 1
			}
			if flags == "" || strings.Contains(flags, "l") {
				fmt.Fprintf(out, " %d", strings.Count(v, "\n"))
			}
			if flags == "" || strings.Contains(flags, "w") {
				fmt.Fprintf(out, " %d", len(strings.Fields(v)))
			}
			if flags == "" || strings.Contains(flags, "c") {
				fmt.Fprintf(out, " %d", len(v))
			}
			if a != "-" {
				fmt.Fprintf(out, " %s", a)
			}
			fmt.Fprintln(out)
		}
		return 0
	case "sort":
		v, ok := readInput(args, read)
		if !ok {
			return 1
		}
		lines := strings.Split(strings.TrimSuffix(v, "\n"), "\n")
		sort.Strings(lines)
		if contains(args, "-r") {
			for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
				lines[i], lines[j] = lines[j], lines[i]
			}
		}
		prev := ""
		for i, l := range lines {
			if contains(args, "-u") && i > 0 && l == prev {
				continue
			}
			fmt.Fprintln(out, l)
			prev = l
		}
		return 0
	case "uniq", "cut", "tr", "nl":
		return s.textCommand(name, args, in, out, errout, dir)
	case "git":
		return s.gitCommand(args, out, errout)
	case "diff":
		return s.diffCommand(args, out, errout, dir)
	case "sed":
		return s.sedCommand(args, in, out, errout, dir)
	case "grep", "egrep", "fgrep", "rg":
		return s.grepCommand(ctx, name, args, in, out, errout, dir)
	case "find":
		return s.findCommand(ctx, args, out, errout, dir)
	default:
		s.mu.Lock()
		s.census[name]++
		s.mu.Unlock()
		fmt.Fprintf(errout, "bash: %s: command not found\n", name)
		return 127
	}
}
func contains(a []string, s string) bool {
	for _, x := range a {
		if x == s {
			return true
		}
	}
	return false
}
func readInput(args []string, read func(string) (string, bool)) (string, bool) {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return read(a)
		}
	}
	return read("-")
}
func (s *Shell) listCommand(args []string, out, errout io.Writer, dir string) int {
	flags := ""
	var paths []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flags += strings.TrimPrefix(a, "-")
		} else {
			paths = append(paths, a)
		}
	}
	if len(paths) == 0 {
		paths = []string{"."}
	}
	status := 0
	for _, p := range paths {
		q := resolve(dir, p)
		if v, ok := s.fs.Read(q); ok {
			if strings.Contains(flags, "l") {
				fmt.Fprintf(out, "-rw-r--r-- 1 agent agent %d Jan  1 00:00 ", len(v))
			}
			fmt.Fprintln(out, p)
			continue
		}
		es, e := s.fs.List(q)
		if e != nil {
			fmt.Fprintf(errout, "ls: %v\n", e)
			status = 1
			continue
		}
		if len(paths) > 1 {
			fmt.Fprintf(out, "%s:\n", p)
		}
		for _, x := range es {
			if strings.HasPrefix(x.name, ".") && !strings.Contains(flags, "a") {
				continue
			}
			if strings.Contains(flags, "l") {
				mode := "-"
				if x.isDir {
					mode = "d"
				}
				fmt.Fprintf(out, "%srw-r--r-- 1 agent agent %d Jan  1 00:00 ", mode, x.size)
			}
			fmt.Fprintln(out, x.name)
		}
	}
	return status
}

// splitXargs implements whitespace splitting, quotes and escapes for simple xargs.
func splitXargs(input string) ([]string, error) {
	var words []string
	var word strings.Builder
	var quote rune
	escaped, started := false, false
	for _, c := range input {
		if escaped {
			word.WriteRune(c)
			escaped = false
			started = true
			continue
		}
		if c == '\\' && quote != '\'' {
			escaped = true
			started = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				word.WriteRune(c)
			}
			started = true
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			started = true
			continue
		}
		if c == ' ' || c == '\n' || c == '\t' {
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
			continue
		}
		word.WriteRune(c)
		started = true
	}
	if quote != 0 || escaped {
		return nil, fmt.Errorf("unmatched quote or escape")
	}
	if started {
		words = append(words, word.String())
	}
	return words, nil
}
