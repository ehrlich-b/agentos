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
				var err error
				lo, err = strconv.Atoi(m[1])
				if err != nil || lo == 0 {
					return nil, unsupportedf("line address %q", m[1])
				}
				hi = lo
			}
			if m[2] != "" {
				var err error
				hi, err = strconv.Atoi(m[2])
				if err != nil {
					return nil, unsupportedf("line address %q", m[2])
				}
				hi = max(lo, hi)
			}
			ops = append(ops, sedOp{lo: lo, hi: hi, kind: m[3][0]})
			continue
		}
		if len(s) < 3 || s[0] != 's' {
			return nil, unsupportedf("expression %q", s)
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
			return nil, unsupportedf("substitution %q", s)
		}
		re, e := regexp.Compile(breToRE2(parts[0]))
		if e != nil {
			return nil, unsupportedf("regular expression %q: %v", parts[0], e)
		}
		if parts[2] != "" && parts[2] != "g" {
			return nil, unsupportedf("substitution flags")
		}
		for i := 0; i < len(parts[1]); i++ {
			if parts[1][i] != '\\' || i+1 == len(parts[1]) {
				continue
			}
			i++
			c := parts[1][i]
			if c >= '1' && c <= '9' && int(c-'0') > re.NumSubexp() {
				return nil, unsupportedf("invalid replacement backreference \\%c", c)
			}
			if strings.ContainsRune("LUEluxdo", rune(c)) {
				return nil, unsupportedf("replacement escape \\%c", c)
			}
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
				} else if decoded, ok := sedEscapes[c]; ok {
					out.WriteByte(decoded)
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

var sedEscapes = map[byte]byte{'a': '\a', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v'}

var sedOptions = commandOptions{
	flags: "n", values: "e", attachedValues: "i",
	long: map[string]string{"--quiet": "n", "--silent": "n", "--expression": "e", "--in-place": "i"},
}

func (s *Shell) sedCommand(args []string, in io.Reader, out, errout io.Writer, dir string) int {
	opts, files, err := sedOptions.parse(args)
	if err != nil {
		return commandError(errout, "sed", err, 1)
	}
	quiet, inplace := hasOption(opts, "n"), hasOption(opts, "i")
	var scripts []string
	for _, opt := range opts {
		switch opt.name {
		case "e":
			scripts = append(scripts, opt.value)
		case "i":
			if opt.value != "" {
				return commandError(errout, "sed", unsupportedf("in-place backup suffix %q", opt.value), 1)
			}
		}
	}
	if len(scripts) == 0 && len(files) != 0 {
		scripts, files = files[:1], files[1:]
	}
	if len(scripts) == 0 {
		fmt.Fprintln(errout, "sed: missing expression")
		return 1
	}
	if refused := checkShellPaths(dir, files); refused != nil {
		return commandError(errout, "sed", refused, refused.status)
	}
	var ops []sedOp
	for _, script := range scripts {
		o, e := parseSed(script)
		if e != nil {
			return commandError(errout, "sed", e, 1)
		}
		ops = append(ops, o...)
	}
	if inplace && (len(files) == 0 || contains(files, "-")) {
		return commandError(errout, "sed", unsupportedf("in-place editing of standard input"), 1)
	}
	if len(files) == 0 {
		files = []string{"-"}
	}
	lineNo := 0
	for _, file := range files {
		if inplace {
			lineNo = 0
		}
		var text string
		if file == "-" {
			b, e := io.ReadAll(io.LimitReader(in, overlayCap+1))
			if e != nil {
				return 1
			}
			if len(b) > overlayCap {
				return commandError(errout, "sed", unsupportedf("input beyond the buffer limit"), 1)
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
		for text != "" {
			lineNo++
			line, rest, newline := strings.Cut(text, "\n")
			text = rest
			deleted := false
			for _, op := range ops {
				if lineNo < op.lo || lineNo > op.hi {
					continue
				}
				switch op.kind {
				case 'd':
					deleted = true
				case 'p':
					result.WriteString(line)
					if newline {
						result.WriteByte('\n')
					}
				case 's':
					line = sedReplace(op.re, line, op.repl, op.global)
				}
				if deleted {
					break
				}
			}
			if !quiet && !deleted {
				result.WriteString(line)
				if newline {
					result.WriteByte('\n')
				}
			}
		}
		if inplace {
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
