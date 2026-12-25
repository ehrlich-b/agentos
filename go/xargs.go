package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"mvdan.cc/sh/v3/syntax"
)

const utilityArgCap = 128 << 10

var xargsOptions = commandOptions{
	flags: "0r", values: "nI",
	long: map[string]string{"--null": "0", "--no-run-if-empty": "r", "--max-args": "n", "--replace": "I"},
}

// runUtility sends argv through the virtual command dispatcher. Echo and printf
// use the interpreter's builtins with each argument quoted as a literal word.
func (s *Shell) runUtility(ctx context.Context, caller string, argv []string, origins []shellTaint, in io.Reader, out, errout io.Writer, dir string) (status int, launchFailed bool) {
	name := argv[0]
	policy, _ := ctx.Value(shellPolicyRunKey{}).(*shellPolicyRun)
	if policy != nil {
		if refused := policy.result(nil); refused != nil {
			return commandError(errout, caller, refused, refused.status), false
		}
	}
	if refused := shellPathEscape(dir, name); refused != nil {
		return commandError(errout, caller, refused, refused.status), false
	}
	if refused := checkShellPolicy(ctx, path.Base(name), argv[1:], origins); refused != nil {
		return commandError(errout, caller, refused, refused.status), false
	}
	ctx = context.WithValue(ctx, shellOriginsKey{}, origins)
	if name != "echo" && name != "printf" {
		fail := func(code int, message string) (int, bool) {
			label := argv[0]
			if caller == "find" {
				label = quoteFindPath(label)
			}
			fmt.Fprintf(errout, "%s: %s: %s\n", caller, label, message)
			return code, true
		}
		if name == "" {
			return fail(127, "No such file or directory")
		}
		executable, status, message := s.resolveExecutable(dir, name)
		if status == 126 {
			refused := policyRefusal("executable-path", status, fmt.Sprintf("%s: unsupported executable %q: %s", caller, name, message))
			return commandError(errout, caller, refused, status), false
		}
		if status != 0 {
			return fail(status, message)
		}
		name = path.Base(executable)
		return s.command(ctx, name, argv[1:], in, out, errout, dir), false
	}
	var cmd strings.Builder
	cmd.WriteString(name)
	for _, arg := range argv[1:] {
		word, err := syntax.Quote(arg, syntax.LangBash)
		if err != nil {
			fmt.Fprintf(errout, "%s: %v\n", caller, err)
			return 1, false
		}
		cmd.WriteByte(' ')
		cmd.WriteString(word)
	}
	err := s.run(ctx, cmd.String(), dir, in, out, errout, false)
	var refused *shellRefusal
	if errors.As(err, &refused) {
		return commandError(errout, caller, refused, refused.status), false
	}
	return shellExitStatus(err), false
}

type utilityOutput struct {
	io.Writer
	mu  sync.Mutex
	err error
}

func (w *utilityOutput) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err == nil {
		w.err = err
	}
	return n, err
}

func (s *Shell) xargsCommand(ctx context.Context, args []string, in io.Reader, out, errout io.Writer, dir string) int {
	fail := func(err error) int { return commandError(errout, "xargs", err, 1) }
	warn := func(previous string) {
		if previous == "n" {
			fmt.Fprintln(errout, "xargs: warning: options --max-args and --replace/-I/-i are mutually exclusive, ignoring previous --max-args value")
		} else {
			fmt.Fprintln(errout, "xargs: warning: options --replace and --max-args/-n are mutually exclusive, ignoring previous --replace value")
		}
	}
	nul, noEmpty := false, false
	replace, count := "", 0
	origins := shellOrigins(ctx, len(args)+1)[1:]
	for len(args) > 0 && optionToken(args[0]) {
		if args[0] == "--" {
			args, origins = args[1:], origins[1:]
			break
		}
		// GNU's long spelling has an optional replacement marker.
		if args[0] == "--replace" {
			args = append([]string{"--replace={}"}, args[1:]...)
		}
		opts, n, err := xargsOptions.take(args)
		if err != nil {
			return fail(err)
		}
		for _, opt := range opts {
			switch opt.name {
			case "0":
				nul = true
			case "r":
				noEmpty = true
			case "I":
				if opt.value == "" {
					return fail(fmt.Errorf("empty replacement marker"))
				}
				if count != 0 {
					warn("n")
				}
				replace, count = opt.value, 0
			case "n":
				number, err := strconv.Atoi(opt.value)
				if err != nil || number <= 0 {
					return fail(fmt.Errorf("invalid number %q for -n", opt.value))
				}
				if replace != "" {
					if number == 1 {
						continue
					}
					warn("I")
				}
				replace, count = "", number
			}
		}
		args, origins = args[n:], origins[n:]
	}
	if len(args) == 0 {
		args, origins = []string{"echo"}, []shellTaint{0}
	}
	b, err := io.ReadAll(io.LimitReader(in, int64(scanByteCap)+1))
	if err != nil {
		return fail(err)
	}
	if len(b) > scanByteCap {
		return fail(fmt.Errorf("input limit exceeded"))
	}
	var words []string
	if nul {
		if len(b) > 0 {
			words = strings.Split(string(b), "\x00")
			if b[len(b)-1] == 0 {
				words = words[:len(words)-1]
			}
		}
	} else {
		if strings.IndexByte(string(b), 0) >= 0 {
			return fail(fmt.Errorf("NUL in input; use -0"))
		}
		words, err = splitXargs(string(b), replace != "")
		if err != nil {
			return fail(err)
		}
	}

	status := 0
	run := func(argv []string, labels []shellTaint) bool {
		if ctx.Err() != nil {
			status = 1
			return false
		}
		output := &utilityOutput{Writer: out}
		code, launchFailed := s.runUtility(ctx, "xargs", argv, labels, strings.NewReader(""), output, errout, dir)
		if diagnostic, ok := errout.(*refusalOutput); ok && diagnostic.refusal != nil {
			status = code
			return false
		}
		if launchFailed {
			status = code
			return false
		}
		if errors.Is(output.err, io.ErrClosedPipe) || errors.Is(output.err, syscall.EPIPE) {
			fmt.Fprintf(errout, "xargs: %s: terminated by signal 13\n", argv[0])
			status = 125
			return false
		}
		switch code {
		case 0:
		case 255:
			fmt.Fprintf(errout, "xargs: %s: exited with status 255; aborting\n", argv[0])
			status = 124
			return false
		default:
			status = 123
		}
		return true
	}
	if replace != "" {
		for _, word := range words {
			remaining := utilityArgCap
			// Check the expanded size before allocating any replacements.
			for i, arg := range args {
				occurrences := 0
				if i != 0 {
					occurrences = strings.Count(arg, replace)
				}
				remaining -= len(arg) - occurrences*len(replace) + 1
				if remaining < 0 || occurrences != 0 && len(word) > remaining/occurrences {
					return fail(fmt.Errorf("argument list too long"))
				}
				remaining -= occurrences * len(word)
			}
			argv := make([]string, len(args))
			labels := append([]shellTaint(nil), origins...)
			argv[0] = args[0]
			for i, arg := range args[1:] {
				argv[i+1] = strings.ReplaceAll(arg, replace, word)
				if strings.Contains(arg, replace) {
					labels[i+1] |= streamTaint
				}
			}
			if !run(argv, labels) {
				break
			}
		}
		return status
	}
	if len(words) == 0 && noEmpty {
		return 0
	}
	baseBytes := 0
	for _, arg := range args {
		baseBytes += len(arg) + 1
	}
	if baseBytes > utilityArgCap {
		return fail(fmt.Errorf("argument list too long"))
	}
	for {
		size, n := baseBytes, 0
		for n < len(words) && (count == 0 || n < count) && size+len(words[n])+1 <= utilityArgCap {
			size += len(words[n]) + 1
			n++
		}
		if n == 0 && len(words) != 0 {
			return fail(fmt.Errorf("argument line too long"))
		}
		argv := append(args[:len(args):len(args)], words[:n]...)
		if !run(argv, appendShellOrigins(origins, n, streamTaint)) {
			break
		}
		words = words[n:]
		if len(words) == 0 {
			break
		}
	}
	return status
}

func splitXargs(input string, lines bool) ([]string, error) {
	var words []string
	var word strings.Builder
	var quote byte
	started := false
	for i := 0; i < len(input); i++ {
		c := input[i]
		switch {
		case quote != 0:
			switch c {
			case quote:
				quote = 0
			case '\n':
				return nil, xargsQuoteError(quote)
			default:
				word.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote, started = c, true
		case c == '\\':
			if i+1 < len(input) {
				i++
				word.WriteByte(input[i])
				started = true
			}
		case c == '\n' || (!lines && (c == ' ' || c == '\t')):
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		case lines && !started && (c == ' ' || c == '\t'):
			continue
		default:
			word.WriteByte(c)
			started = true
		}
	}
	if quote != 0 {
		return nil, xargsQuoteError(quote)
	}
	if started {
		words = append(words, word.String())
	}
	return words, nil
}

func xargsQuoteError(quote byte) error {
	if quote == '\'' {
		return fmt.Errorf("unmatched single quote; by default quotes are special to xargs unless you use the -0 option")
	}
	return fmt.Errorf("unmatched double quote; by default quotes are special to xargs unless you use the -0 option")
}
