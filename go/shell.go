package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

var commandNames = append([]string{"bash", "cat", "head", "tail", "wc", "ls", "find", "sed", "sort", "mkdir", "touch", "cp", "mv", "rm", "tee", "xargs", "basename", "dirname", "date", "true", "false", "lake", "lean", "elan", "which", "uniq", "cut", "tr", "nl", "diff", "git", "sh", "env", "id", "uname", "seq", "awk", "lean_check", "python3", "python", "perl", "sudo"}, slices.Sorted(maps.Keys(searchCommandDefinitions))...)

type Shell struct {
	fs             *FS
	cwd            string
	census         map[string]int
	randomSeed     uint64
	leanCheck      func(context.Context, string, string) (string, bool)
	leanTimeout    time.Duration
	commandOptions commandOptionLimits
	sudo           *sudoSession
	mu             sync.Mutex
}

func NewShell(f *FS) *Shell {
	return &Shell{fs: f, cwd: f.w.workingDirectory()}
}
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
	var refusal *shellRefusal
	if errors.As(err, &refusal) {
		return refusal.status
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

// Run returns stdout, stderr and the command's exit error separately.
func (s *Shell) Run(ctx context.Context, cmd string) (stdout, stderr string, err error) {
	out, diagnostics := &limitedOutput{}, &limitedOutput{}
	err = s.runCaptured(ctx, cmd, out, diagnostics)
	return out.String(), diagnostics.String(), err
}

// The model's bash tool exposes a single transcript.
func (s *Shell) runForTool(ctx context.Context, cmd string) (string, error) {
	out := &limitedOutput{}
	err := s.runCaptured(ctx, cmd, out, out)
	return out.String(), err
}

func (s *Shell) runCaptured(ctx context.Context, cmd string, stdout, stderr io.Writer) error {
	s.fs.shellMu.Lock()
	defer s.fs.shellMu.Unlock()
	restore := s.fs.saveOverlay()
	cwd := s.cwd
	policy := new(shellPolicyRun)
	ctx = context.WithValue(ctx, shellPolicyRunKey{}, policy)
	seed := s.randomSeed
	err := s.run(ctx, cmd, cwd, strings.NewReader(""), stdout, stderr, true)
	if refused := policy.result(nil); refused != nil {
		err = refused
		s.randomSeed = seed
	}
	var refusal *shellRefusal
	var status interp.ExitStatus
	switch {
	case errors.As(err, &refusal):
		restore()
		s.cwd = cwd
		fmt.Fprintln(stderr, refusal.message)
	case err != nil && !errors.As(err, &status):
		fmt.Fprintln(stderr, err)
	}
	return err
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
	if len(cmd) > 1<<20 {
		return fmt.Errorf("shell command exceeds 1 MiB limit")
	}
	tree, err := syntax.NewParser().Parse(strings.NewReader(cmd), "")
	if err != nil {
		return err
	}
	policy, _ := ctx.Value(shellPolicyRunKey{}).(*shellPolicyRun)
	if policy == nil {
		policy = new(shellPolicyRun)
		ctx = context.WithValue(ctx, shellPolicyRunKey{}, policy)
	}
	program, refused := analyzeShell(tree)
	if refused != nil {
		return policy.result(refused)
	}
	if saveDir && len(tree.Stmts) == 1 {
		stmt := tree.Stmts[0]
		if call, ok := stmt.Cmd.(*syntax.CallExpr); ok && len(call.Args) != 0 {
			word := analyzeShellWord(call.Args[0])
			if oneOf(word.literal, "sudo", "/bin/sudo", "/usr/bin/sudo") {
				return s.runSudo(ctx, cmd, stmt, call, dir, input, stdout, stderr)
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	runner, err := interp.New(func(r *interp.Runner) error { r.Dir = dir; return nil }, interp.Env(expand.ListEnviron("HOME=/home/agent", "USER=agent", "PATH=/usr/bin:/bin", "PWD="+dir, "LANG=C.UTF-8", "TERM=dumb", "SHELL=/bin/bash", "UID=1000", "EUID=1000", "GID=1000")), interp.StdIO(input, stdout, stderr),
		interp.InProcessPipes(),
		interp.OpenHandler(func(ctx context.Context, p string, flag int, perm os.FileMode) (io.ReadWriteCloser, error) {
			dir := interp.HandlerCtx(ctx).Dir
			if refused := shellPathEscape(dir, p); refused != nil {
				return nil, policy.result(refused)
			}
			p = resolve(dir, p)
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
				if info, err := s.fs.Stat(path.Join(p, e.name)); err == nil {
					out = append(out, fs.FileInfoToDirEntry(info))
				}
			}
			return out, nil
		}),
		interp.ProcSubstHandler(func(context.Context, syntax.ProcOperator) (*interp.ProcSubstFile, error) {
			return nil, fmt.Errorf("process substitution unavailable")
		}),
		interp.CallHandler(func(ctx context.Context, args []string) ([]string, error) {
			if refused := policy.result(nil); refused != nil {
				return nil, refused
			}
			h := interp.HandlerCtx(ctx)
			name := args[0]
			if strings.ContainsRune(name, '/') {
				if refused := shellPathEscape(h.Dir, name); refused != nil {
					return nil, policy.result(refused)
				}
				executable, status, _ := s.resolveExecutable(h.Dir, name)
				if status != 0 {
					return nil, policy.result(policyRefusal("executable-path", status, fmt.Sprintf("unsupported executable %q", name)))
				}
				name = path.Base(executable)
			}
			if refused := checkShellPolicy(ctx, name, args[1:], program.origins(h.Pos, args)); refused != nil {
				return nil, policy.result(refused)
			}
			switch name {
			case "cd", "pushd":
				paths := args[1:]
				if name == "pushd" && len(paths) != 0 && paths[0] == "-n" {
					paths = paths[1:]
				}
				if name == "cd" {
					switch {
					case len(paths) == 0:
						paths = []string{h.Env.Get("HOME").String()}
					case len(paths) == 1 && paths[0] == "-":
						paths = []string{h.Env.Get("OLDPWD").String()}
					}
				}
				if refused := checkShellPaths(h.Dir, paths); refused != nil {
					return nil, policy.result(refused)
				}
			case "command":
				if len(args) > 1 && (args[1] == "-v" || args[1] == "-V") {
					lookup := "agentos-command-v"
					if args[1] == "-V" {
						lookup = "agentos-type"
					}
					return append([]string{lookup}, args[2:]...), nil
				}
				return nil, policy.result(policyRefusal("command-wrapper", 2, "bash: unsupported command invocation"))
			case "type":
				return append([]string{"agentos-type"}, args[1:]...), nil
			case "hash":
				return append([]string{"agentos-hash"}, args[1:]...), nil
			case "printf":
				if len(args) > 1 && args[1] == "--" {
					args = append([]string{name}, args[2:]...)
				} else if len(args) > 1 && optionToken(args[1]) {
					return nil, &shellRefusal{fmt.Sprintf("printf: unsupported option %q", args[1]), 2}
				}
				if len(args) > 1 {
					if _, _, err := expand.Format(nil, args[1], []string{}); err != nil {
						return nil, &shellRefusal{fmt.Sprintf("printf: unsupported format %q: %q", args[1], err.Error()), 1}
					}
				}
			case "pwd", "true", "false":
				return append([]string{"agentos-" + name}, args[1:]...), nil
			}
			return args, nil
		}),
		interp.ExecHandlers(func(_ interp.ExecHandlerFunc) interp.ExecHandlerFunc {
			return func(ctx context.Context, args []string) error {
				ctx = context.WithValue(ctx, shellOriginsKey{}, program.origins(interp.HandlerCtx(ctx).Pos, args))
				return s.exec(ctx, args)
			}
		}),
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

// Resolve each component before processing ".." so a virtual executable
// cannot be reached through a missing directory or a regular file.
func (s *Shell) resolveExecutable(dir, name string) (string, int, string) {
	executable := dir
	if !strings.ContainsRune(name, '/') {
		executable = "/bin"
	} else if strings.HasPrefix(name, "/") {
		executable = "/"
	}
	for {
		component, rest, more := strings.Cut(name, "/")
		executable = path.Join(executable, component)
		info, err := s.fs.Stat(executable)
		if err != nil {
			return "", 127, "No such file or directory"
		}
		if !more {
			if !info.Mode().IsRegular() {
				return "", 126, "Permission denied"
			}
			break
		}
		if !info.IsDir() {
			return "", 126, "Not a directory"
		}
		name = rest
	}
	base := path.Base(executable)
	if (executable != "/bin/"+base && executable != "/usr/bin/"+base) || !contains(commandNames, base) {
		return "", 126, "Permission denied"
	}
	return executable, 0, ""
}

func (s *Shell) exec(ctx context.Context, args []string) error {
	h := interp.HandlerCtx(ctx)
	name := args[0]
	if strings.ContainsRune(name, '/') {
		name = path.Base(resolve(h.Dir, name))
	}
	diagnostics := &refusalOutput{Writer: h.Stderr}
	code := s.command(ctx, name, args[1:], h.Stdin, h.Stdout, diagnostics, h.Dir)
	if diagnostics.refusal != nil {
		if policy, ok := ctx.Value(shellPolicyRunKey{}).(*shellPolicyRun); ok {
			return policy.result(diagnostics.refusal)
		}
		return diagnostics.refusal
	}
	if code != 0 {
		return interp.NewExitStatus(uint8(code))
	}
	return nil
}
func (s *Shell) command(ctx context.Context, name string, args []string, in io.Reader, out, errout io.Writer, dir string) int {
	fail := func(format string, a ...any) int { fmt.Fprintf(errout, name+": "+format+"\n", a...); return 1 }
	switch name {
	case "agentos-command-v", "agentos-type", "agentos-hash", "agentos-pwd", "agentos-true", "agentos-false":
		name = strings.TrimPrefix(name, "agentos-")
	}
	if searchCommandDefinitions[name] != nil {
		return s.grepCommand(ctx, name, args, in, out, errout, dir)
	}
	reject := func(err error) int { return commandError(errout, name, err, 2) }
	switch name {
	case "sudo":
		return reject(policyRefusal("sudo-form", 2, "sudo: unsupported invocation (use a standalone sudo COMMAND)"))
	case "bash", "sh":
		options, operands, err := nestedShellOptions.parse(args)
		if err != nil {
			return reject(err)
		}
		if len(options) != 1 || len(operands) != 0 {
			return reject(policyRefusal("script-source", 2, name+": unsupported invocation (expected -c COMMAND)"))
		}
		e := s.run(ctx, options[0].value, dir, in, out, errout, false)
		var refusal *shellRefusal
		switch {
		case errors.As(e, &refusal):
			return commandError(errout, name, refusal, refusal.status)
		case e != nil:
			var status interp.ExitStatus
			if !errors.As(e, &status) {
				fmt.Fprintln(errout, e)
			}
		}
		return shellExitStatus(e)
	case "env", "id", "uname", "seq", "date", "basename", "dirname", "which", "command-v", "type", "hash", "pwd", "true", "false":
		return s.basicCommand(ctx, name, args, out, errout, dir)
	case "awk":
		return s.awkCommand(args, in, out, errout, dir)
	case "python3", "python", "perl":
		return commandError(errout, name, unsupportedf("command; use awk, sed, grep or the tools"), 127)
	case "lean_check":
		_, paths, err := (commandOptions{}).parse(args)
		if err != nil {
			return reject(err)
		}
		if len(paths) > 1 {
			return reject(unsupportedf("invocation (expected at most one path)"))
		}
		if refused := checkShellPaths(dir, paths); refused != nil {
			return reject(refused)
		}
		if s.leanCheck == nil {
			return fail("available only during a task attempt")
		}
		p := ""
		if len(paths) == 1 {
			p = paths[0]
		}
		result, ok := s.leanCheck(ctx, dir, p)
		fmt.Fprintln(out, result)
		if !ok {
			return 1
		}
		return 0
	case "lake", "lean", "elan":
		return reject(unsupportedf("command; use lean_check"))
	case "cat":
		options, files, err := fileOptions[name].parse(args)
		if err != nil {
			return reject(err)
		}
		if refused := checkShellPaths(dir, files); refused != nil {
			return reject(refused)
		}
		if len(files) == 0 {
			files = []string{"-"}
		}
		return s.catFiles(files, options, in, out, errout, dir)
	case "ls":
		return s.listCommand(args, out, errout, dir)
	case "mkdir", "touch", "rm", "cp", "mv", "tee":
		return s.fileCommand(name, args, in, out, errout, dir)
	case "xargs":
		return s.xargsCommand(ctx, args, in, out, errout, dir)
	case "head", "tail", "wc", "sort":
		return s.lineCommand(name, args, in, out, errout, dir)
	case "uniq", "cut", "tr", "nl":
		return s.textCommand(name, args, in, out, errout, dir)
	case "git":
		return s.gitCommand(args, errout, dir)
	case "diff":
		return s.diffCommand(ctx, args, in, out, errout, dir)
	case "sed":
		return s.sedCommand(args, in, out, errout, dir)
	case "find":
		return s.findWithInput(ctx, args, in, out, errout, dir)
	default:
		s.mu.Lock()
		if s.census == nil {
			s.census = make(map[string]int)
		}
		s.census[name]++
		s.mu.Unlock()
		return commandError(errout, "bash", unsupportedf("%q: command not found", name), 127)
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
