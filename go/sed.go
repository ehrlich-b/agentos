package main

import (
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

type sedOp struct {
	lo, hi int
	kind   byte
	re     *regexp.Regexp
	repl   string
	global bool
}

var sedAddress = regexp.MustCompile(`^(?:(\d+)(?:,(\d+))?)?([pd])$`)

func parseSed(script string) ([]sedOp, error) {
	var ops []sedOp
	for _, s := range strings.Split(script, ";") {
		s = strings.TrimSpace(s)
		if m := sedAddress.FindStringSubmatch(s); m != nil {
			lo := 1
			hi := int(^uint(0) >> 1)
			if m[1] != "" {
				lo, _ = strconv.Atoi(m[1])
				hi = lo
			}
			if m[2] != "" {
				hi, _ = strconv.Atoi(m[2])
			}
			ops = append(ops, sedOp{lo: lo, hi: hi, kind: m[3][0]})
			continue
		}
		if len(s) < 3 || s[0] != 's' {
			return nil, fmt.Errorf("unsupported expression %q", s)
		}
		delim := s[1]
		var parts []string
		var b strings.Builder
		escaped := false
		for i := 2; i < len(s); i++ {
			c := s[i]
			if c == delim && !escaped {
				parts = append(parts, b.String())
				b.Reset()
				continue
			}
			if escaped {
				b.WriteByte('\\')
				b.WriteByte(c)
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			b.WriteByte(c)
		}
		parts = append(parts, b.String())
		if len(parts) != 3 {
			return nil, fmt.Errorf("invalid substitution %q", s)
		}
		re, e := regexp.Compile(breToRE2(parts[0]))
		if e != nil {
			return nil, e
		}
		if parts[2] != "" && parts[2] != "g" {
			return nil, fmt.Errorf("unsupported substitution flags")
		}
		ops = append(ops, sedOp{lo: 1, hi: int(^uint(0) >> 1), kind: 's', re: re, repl: parts[1], global: parts[2] == "g"})
	}
	return ops, nil
}
func sedReplace(re *regexp.Regexp, line, repl string, global bool) string {
	matches := re.FindAllStringSubmatchIndex(line, -1)
	if !global && len(matches) > 1 {
		matches = matches[:1]
	}
	var out strings.Builder
	prev := 0
	for _, m := range matches {
		out.WriteString(line[prev:m[0]])
		for i := 0; i < len(repl); i++ {
			switch {
			case repl[i] == '&':
				out.WriteString(line[m[0]:m[1]])
			case repl[i] == '\\' && i+1 < len(repl):
				i++
				c := repl[i]
				if c >= '1' && c <= '9' {
					idx := int(c-'0') * 2
					if idx+1 < len(m) && m[idx] >= 0 {
						out.WriteString(line[m[idx]:m[idx+1]])
					}
				} else {
					out.WriteByte(c)
				}
			default:
				out.WriteByte(repl[i])
			}
		}
		prev = m[1]
	}
	out.WriteString(line[prev:])
	return out.String()
}
func (s *Shell) sedCommand(args []string, in io.Reader, out, errout io.Writer, dir string) int {
	quiet, inplace := false, false
	var scripts, files []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "-n":
			quiet = true
		case "-i":
			inplace = true
		case "-e":
			i++
			if i >= len(args) {
				fmt.Fprintln(errout, "sed: missing expression")
				return 1
			}
			scripts = append(scripts, args[i])
		default:
			if len(scripts) == 0 {
				scripts = append(scripts, a)
			} else {
				files = append(files, a)
			}
		}
	}
	if len(scripts) == 0 {
		fmt.Fprintln(errout, "sed: missing expression")
		return 1
	}
	var ops []sedOp
	for _, script := range scripts {
		o, e := parseSed(script)
		if e != nil {
			fmt.Fprintln(errout, "sed:", e)
			return 1
		}
		ops = append(ops, o...)
	}
	if len(files) == 0 {
		files = []string{"-"}
	}
	for _, file := range files {
		var text string
		if file == "-" {
			b, e := io.ReadAll(io.LimitReader(in, 64<<20))
			if e != nil {
				return 1
			}
			text = string(b)
		} else {
			var ok bool
			text, ok = s.fs.Read(resolve(dir, file))
			if !ok {
				fmt.Fprintln(errout, "sed: file not found:", file)
				return 1
			}
		}
		var result strings.Builder
		for i, line := range strings.SplitAfter(text, "\n") {
			if line == "" {
				continue
			}
			deleted := false
			for _, op := range ops {
				if i+1 < op.lo || i+1 > op.hi {
					continue
				}
				switch op.kind {
				case 'd':
					deleted = true
				case 'p':
					result.WriteString(line)
				case 's':
					line = sedReplace(op.re, line, op.repl, op.global)
				}
				if deleted {
					break
				}
			}
			if !quiet && !deleted {
				result.WriteString(line)
			}
		}
		if inplace {
			if file == "-" {
				fmt.Fprintln(errout, "sed: -i requires a file")
				return 1
			}
			if e := s.fs.Write(resolve(dir, file), result.String()); e != nil {
				fmt.Fprintln(errout, e)
				return 1
			}
		} else {
			io.WriteString(out, result.String())
		}
	}
	return 0
}
