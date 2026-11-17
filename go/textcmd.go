package main

import (
	"fmt"
	"io"
	"strconv"
	"strings"
)

func (s *Shell) textCommand(name string, args []string, in io.Reader, out, errout io.Writer, dir string) int {
	fail := func(msg string) int { fmt.Fprintln(errout, name+": "+msg); return 1 }
	var flags string
	var operands []string
	delimiter := "\t"
	var fields string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if (a == "-d" && name == "cut") || a == "-f" || a == "-c" && name == "cut" {
			if i+1 == len(args) {
				return fail("missing option argument")
			}
			i++
			if a == "-d" {
				delimiter = args[i]
			} else {
				fields = args[i]
			}
			flags += a
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags += strings.TrimPrefix(a, "-")
			continue
		}
		operands = append(operands, a)
	}
	read := func(p string) (string, bool) {
		if p == "-" {
			b, e := io.ReadAll(io.LimitReader(in, 64<<20))
			return string(b), e == nil
		}
		v, ok := s.fs.Read(resolve(dir, p))
		return v, ok
	}
	if name == "tr" {
		b, e := io.ReadAll(io.LimitReader(in, 64<<20))
		if e != nil {
			return fail(e.Error())
		}
		if len(operands) < 1 {
			return fail("missing set")
		}
		src := trSet(operands[0])
		dst := ""
		if len(operands) > 1 {
			dst = trSet(operands[1])
		}
		var result strings.Builder
		for _, c := range string(b) {
			i := strings.IndexRune(src, c)
			if i < 0 {
				result.WriteRune(c)
			} else if strings.Contains(flags, "d") {
			} else if dst != "" {
				r := []rune(dst)
				if i >= len(r) {
					i = len(r) - 1
				}
				result.WriteRune(r[i])
			} else {
				return fail("missing second set")
			}
		}
		io.WriteString(out, result.String())
		return 0
	}
	if len(operands) == 0 {
		operands = []string{"-"}
	}
	for _, p := range operands {
		data, ok := read(p)
		if !ok {
			return fail(p + ": No such file")
		}
		lines := strings.Split(strings.TrimSuffix(data, "\n"), "\n")
		if data == "" {
			lines = nil
		}
		switch name {
		case "nl":
			for i, line := range lines {
				if line == "" {
					fmt.Fprintln(out)
				} else {
					fmt.Fprintf(out, "%6d\t%s\n", i+1, line)
				}
			}
		case "uniq":
			for i := 0; i < len(lines); {
				j := i + 1
				for j < len(lines) && lines[j] == lines[i] {
					j++
				}
				if !strings.Contains(flags, "d") || j-i > 1 {
					if strings.Contains(flags, "c") {
						fmt.Fprintf(out, "%7d ", j-i)
					}
					fmt.Fprintln(out, lines[i])
				}
				i = j
			}
		case "cut":
			if fields == "" {
				return fail("missing field or character list")
			}
			selects, e := parseSelection(fields)
			if e != nil {
				return fail(e.Error())
			}
			if len(delimiter) != 1 {
				return fail("delimiter must be one byte")
			}
			for _, line := range lines {
				var units []string
				sep := delimiter
				if strings.Contains(flags, "-c") {
					for _, r := range line {
						units = append(units, string(r))
					}
					sep = ""
				} else {
					if !strings.Contains(line, delimiter) {
						fmt.Fprintln(out, line)
						continue
					}
					units = strings.Split(line, delimiter)
				}
				var selected []string
				for i, v := range units {
					if selects(i + 1) {
						selected = append(selected, v)
					}
				}
				fmt.Fprintln(out, strings.Join(selected, sep))
			}
		}
	}
	return 0
}
func parseSelection(s string) (func(int) bool, error) {
	type pair struct{ a, b int }
	var ranges []pair
	for _, part := range strings.Split(s, ",") {
		a, b, rangeFound := strings.Cut(part, "-")
		lo, hi := 1, int(^uint(0)>>1)
		var e error
		if a != "" {
			lo, e = strconv.Atoi(a)
			if e != nil || lo < 1 {
				return nil, fmt.Errorf("invalid list")
			}
		}
		if rangeFound {
			if b != "" {
				hi, e = strconv.Atoi(b)
				if e != nil || hi < lo {
					return nil, fmt.Errorf("invalid list")
				}
			}
		} else {
			hi = lo
		}
		ranges = append(ranges, pair{lo, hi})
	}
	return func(n int) bool {
		for _, p := range ranges {
			if n >= p.a && n <= p.b {
				return true
			}
		}
		return false
	}, nil
}
func trSet(s string) string {
	var b strings.Builder
	r := []rune(s)
	for i := 0; i < len(r); i++ {
		if i+2 < len(r) && r[i+1] == '-' && r[i] <= r[i+2] {
			for c := r[i]; c <= r[i+2]; c++ {
				b.WriteRune(c)
			}
			i += 2
		} else {
			b.WriteRune(r[i])
		}
	}
	return b.String()
}
func simpleDiff(a, b, an, bn string) string {
	if a == b {
		return ""
	}
	al := strings.SplitAfter(a, "\n")
	bl := strings.SplitAfter(b, "\n")
	if al[len(al)-1] == "" {
		al = al[:len(al)-1]
	}
	if bl[len(bl)-1] == "" {
		bl = bl[:len(bl)-1]
	}
	var out strings.Builder
	fmt.Fprintf(&out, "--- %s\n+++ %s\n@@ -1,%d +1,%d @@\n", an, bn, len(al), len(bl))
	for _, l := range al {
		out.WriteByte('-')
		out.WriteString(l)
		if !strings.HasSuffix(l, "\n") {
			out.WriteString("\n\\ No newline at end of file\n")
		}
	}
	for _, l := range bl {
		out.WriteByte('+')
		out.WriteString(l)
		if !strings.HasSuffix(l, "\n") {
			out.WriteString("\n\\ No newline at end of file\n")
		}
	}
	return out.String()
}
func (s *Shell) gitCommand(args []string, out, errout io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(errout, "git: expected status or diff")
		return 1
	}
	changed := s.fs.Changed()
	switch args[0] {
	case "status":
		if len(changed) == 0 {
			fmt.Fprintln(out, "nothing to commit, working tree clean")
		} else {
			fmt.Fprintln(out, "Changes in virtual overlay:")
			for _, p := range changed {
				fmt.Fprintln(out, "  "+p)
			}
		}
		return 0
	case "diff":
		for _, p := range changed {
			old := s.fs.w.files[p]
			now, _ := s.fs.Read(p)
			fmt.Fprint(out, simpleDiff(old, now, "a"+p, "b"+p))
		}
		return 0
	default:
		fmt.Fprintln(errout, "git: only status and diff are available in this world")
		return 1
	}
}
func (s *Shell) diffCommand(args []string, out, errout io.Writer, dir string) int {
	var files []string
	for _, a := range args {
		if a != "-u" {
			files = append(files, a)
		}
	}
	if len(files) != 2 {
		fmt.Fprintln(errout, "diff: expected two files")
		return 2
	}
	a, ok := s.fs.Read(resolve(dir, files[0]))
	if !ok {
		fmt.Fprintln(errout, "diff: file not found:", files[0])
		return 2
	}
	b, ok := s.fs.Read(resolve(dir, files[1]))
	if !ok {
		fmt.Fprintln(errout, "diff: file not found:", files[1])
		return 2
	}
	if a == b {
		return 0
	}
	fmt.Fprint(out, simpleDiff(a, b, files[0], files[1]))
	return 1
}
