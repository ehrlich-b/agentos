package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var lineOptions = map[string]commandOptions{
	"head": headTailOptions,
	"tail": headTailOptions,
	"wc": {
		flags: "lwmc", long: map[string]string{
			"--lines": "l", "--words": "w", "--chars": "m", "--bytes": "c",
		},
	},
	"sort": {
		flags: "bfnrsu", values: "kt", long: map[string]string{
			"--ignore-leading-blanks": "b", "--ignore-case": "f", "--numeric-sort": "n",
			"--reverse": "r", "--stable": "s", "--unique": "u", "--key": "k", "--field-separator": "t",
		},
	},
}

var headTailOptions = commandOptions{
	flags: "qv", values: "nc", long: map[string]string{
		"--lines": "n", "--bytes": "c", "--quiet": "q", "--silent": "q", "--verbose": "v",
	},
}

func normalizeLineArgs(name string, args []string) []string {
	// Accept the historical leading -NUMBER spelling.
	if (name == "head" || name == "tail") && len(args) > 0 && optionToken(args[0]) {
		if count := args[0][1:]; strings.Trim(count, "0123456789") == "" {
			return append([]string{"-n", count}, args[1:]...)
		}
	}
	return args
}

func (s *Shell) lineCommand(name string, args []string, in io.Reader, out, errout io.Writer, dir string) int {
	fail := func(err error) int { return commandError(errout, name, err, 1) }
	options, files, err := lineOptions[name].parse(normalizeLineArgs(name, args))
	if err != nil {
		return fail(err)
	}
	if refused := checkShellPaths(dir, files); refused != nil {
		return fail(refused)
	}
	implicit := len(files) == 0
	if implicit {
		files = []string{"-"}
	}
	switch name {
	case "sort":
		return s.sortFiles(files, options, in, out, errout, dir)
	case "wc":
		return s.countFiles(files, implicit, options, in, out, fail, dir)
	default:
		return s.sliceFiles(name, files, options, in, out, fail, dir)
	}
}

func (s *Shell) sliceFiles(name string, files []string, options []commandOption, in io.Reader, out io.Writer, fail func(error) int, dir string) int {
	unit, count, sign, header := byte('n'), uint64(10), byte(0), ""
	for _, opt := range options {
		switch opt.name {
		case "c", "n":
			var ok bool
			count, sign, ok = textCount(opt.value)
			if !ok {
				return fail(unsupportedf("count %q", opt.value))
			}
			unit = opt.name[0]
		case "q", "v":
			header = opt.name
		}
	}
	showHeader := header == "v" || header != "q" && len(files) > 1
	if name == "head" && len(files) == 1 && files[0] == "-" && sign != '-' {
		if showHeader {
			printTextHeader(out, "-", false)
		}
		return headStream(in, out, unit, min(count, uint64(1<<63-1)), fail)
	}
	status, printed := 0, false
	for _, file := range files {
		data, err := s.readTextInput(dir, file, in)
		isDirectory := errors.Is(err, errTextIsDirectory)
		if showHeader && (err == nil || name == "head" && isDirectory) {
			printTextHeader(out, file, printed)
			printed = true
		}
		if err != nil {
			switch {
			case file == "-":
				status = fail(fmt.Errorf("error reading 'standard input': %w", err))
			case isDirectory:
				status = fail(fmt.Errorf("error reading %s: %w", quoteTextName(file), err))
			default:
				status = fail(fmt.Errorf("cannot open %s for reading: %w", quoteTextName(file), err))
			}
			continue
		}
		switch {
		case name == "head":
			io.WriteString(out, data[:textOffset(data, count, unit, sign == '-')])
		case sign == '+':
			skip := count
			if skip > 0 {
				skip--
			}
			io.WriteString(out, data[textOffset(data, skip, unit, false):])
		default:
			io.WriteString(out, data[textOffset(data, count, unit, true):])
		}
	}
	return status
}

func printTextHeader(out io.Writer, file string, afterHeader bool) {
	if afterHeader {
		fmt.Fprintln(out)
	}
	if file == "-" {
		file = "standard input"
	}
	fmt.Fprintf(out, "==> %s <==\n", file)
}

func textCount(arg string) (uint64, byte, bool) {
	var sign byte
	if len(arg) > 0 && (arg[0] == '+' || arg[0] == '-') {
		sign, arg = arg[0], arg[1:]
	}
	digits := len(arg) - len(strings.TrimLeft(arg, "0123456789"))
	if digits == 0 {
		return 0, 0, false
	}
	count, err := strconv.ParseUint(arg[:digits], 10, 64)
	if err != nil {
		count = ^uint64(0)
	}
	suffix := arg[digits:]
	var base, power uint64
	switch suffix {
	case "":
		return count, sign, true
	case "b":
		base, power = 512, 1
	default:
		if suffix[0] == 'k' {
			suffix = "K" + suffix[1:]
		}
		index := strings.IndexByte("KMGTPEZYRQ", suffix[0])
		if index < 0 {
			return 0, 0, false
		}
		power = uint64(index + 1)
		switch suffix[1:] {
		case "", "iB":
			base = 1024
		case "B":
			base = 1000
		default:
			return 0, 0, false
		}
	}
	for range power {
		if count > ^uint64(0)/base {
			return ^uint64(0), sign, true
		}
		count *= base
	}
	return count, sign, true
}

// textOffset finds the boundary before or after count bytes or lines.
func textOffset(data string, count uint64, unit byte, fromEnd bool) int {
	if unit == 'c' {
		n := int(min(count, uint64(len(data))))
		if fromEnd {
			return len(data) - n
		}
		return n
	}
	if fromEnd {
		end := len(data)
		for count > 0 && end > 0 {
			end = strings.LastIndexByte(data[:end-1], '\n') + 1
			count--
		}
		return end
	}
	start := 0
	for count > 0 && start < len(data) {
		i := strings.IndexByte(data[start:], '\n')
		if i < 0 {
			return len(data)
		}
		start += i + 1
		count--
	}
	return start
}

func headStream(in io.Reader, out io.Writer, unit byte, count uint64, fail func(error) int) int {
	if unit == 'c' {
		if _, err := io.CopyN(out, in, int64(count)); err != nil && !errors.Is(err, io.EOF) {
			return fail(err)
		}
		return 0
	}
	reader := bufio.NewReader(in)
	for count > 0 {
		part, err := reader.ReadSlice('\n')
		if _, err := out.Write(part); err != nil {
			return fail(err)
		}
		switch {
		case err == nil:
			count--
		case errors.Is(err, io.EOF):
			return 0
		case !errors.Is(err, bufio.ErrBufferFull):
			return fail(err)
		}
	}
	return 0
}

func (s *Shell) countFiles(files []string, implicit bool, options []commandOption, in io.Reader, out io.Writer, fail func(error) int, dir string) int {
	type counts [4]int
	type row struct {
		label string
		counts
	}
	keys := []string{"l", "w", "m", "c"}
	var selected [4]bool
	for i, key := range keys {
		selected[i] = len(options) == 0 && key != "m" || hasOption(options, key)
	}
	var rows []row
	var total counts
	status, totalSize, width := 0, 0, 1
	for _, file := range files {
		data, err := s.readTextInput(dir, file, in)
		if err != nil {
			status = fail(fmt.Errorf("%s: %w", file, err))
			continue
		}
		totalSize += len(data)
		if file == "-" {
			if _, regular := in.(*virtualFile); !regular {
				width = 7
			}
		}
		label := file
		if implicit {
			label = ""
		}
		var c counts
		if selected[0] {
			c[0] = strings.Count(data, "\n")
		}
		if selected[1] {
			part := false
			for _, r := range data {
				if (unicode.IsSpace(r) && r != '\u0085') || r == '\u2060' {
					part = false
				} else if !part {
					part = true
					c[1]++
				}
			}
		}
		if selected[2] {
			for rest := data; rest != ""; {
				r, n := utf8.DecodeRuneInString(rest)
				if r != utf8.RuneError || n != 1 {
					c[2]++
				}
				rest = rest[n:]
			}
		}
		c[3] = len(data)
		for i := range total {
			total[i] += c[i]
		}
		rows = append(rows, row{label, c})
	}
	if len(files) > 1 {
		rows = append(rows, row{"total", total})
	}
	fields := 0
	for _, show := range selected {
		if show {
			fields++
		}
	}
	width = max(width, len(strconv.Itoa(totalSize)))
	if len(files) == 1 && fields == 1 {
		width = 1
	}
	for _, r := range rows {
		var parts []string
		for i, show := range selected {
			if show {
				parts = append(parts, fmt.Sprintf("%*d", width, r.counts[i]))
			}
		}
		if r.label != "" {
			parts = append(parts, r.label)
		}
		fmt.Fprintln(out, strings.Join(parts, " "))
	}
	return status
}

var (
	errTextIsDirectory  = errors.New("Is a directory")
	errTextNotDirectory = errors.New("Not a directory")
	errTextMissing      = errors.New("No such file or directory")
)

func (s *Shell) readTextInput(dir, file string, in io.Reader) (string, error) {
	if file == "-" {
		data, err := io.ReadAll(io.LimitReader(in, overlayCap+1))
		if len(data) > overlayCap {
			return "", unsupportedf("input beyond the buffer limit")
		}
		return string(data), err
	}
	if file != "" {
		p := resolve(dir, file)
		if data, ok := s.fs.Read(p); ok {
			if strings.HasSuffix(file, "/") {
				return "", errTextNotDirectory
			}
			return data, nil
		}
		if s.fs.IsDir(p) {
			return "", errTextIsDirectory
		}
	}
	return "", errTextMissing
}

// quoteTextName matches the shell-style quoting GNU uses in file diagnostics.
func quoteTextName(name string) string {
	escape := strings.NewReplacer("\\", "\\\\", "'", "\\'", "\a", "\\a", "\b", "\\b", "\f", "\\f", "\n", "\\n", "\r", "\\r", "\t", "\\t", "\v", "\\v")
	if strings.ContainsAny(name, "\a\b\f\n\r\t\v") {
		var quoted strings.Builder
		for len(name) > 0 {
			i := strings.IndexAny(name, "\a\b\f\n\r\t\v")
			if i < 0 {
				quoted.WriteString(quoteTextName(name))
				break
			}
			if i > 0 {
				quoted.WriteString(quoteTextName(name[:i]))
			}
			j := i + 1
			for j < len(name) && strings.ContainsRune("\a\b\f\n\r\t\v", rune(name[j])) {
				j++
			}
			quoted.WriteString("$'" + escape.Replace(name[i:j]) + "'")
			name = name[j:]
		}
		return quoted.String()
	}
	if !strings.Contains(name, "'") {
		return "'" + name + "'"
	}
	if !strings.ContainsAny(name, "\"`$\\") {
		return "\"" + name + "\""
	}
	return "'" + strings.ReplaceAll(name, "'", "'\\''") + "'"
}
