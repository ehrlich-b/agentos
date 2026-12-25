package main

import (
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
)

var textOptions = map[string]commandOptions{
	"cut": {
		flags: "s", values: "dfcb",
		long: map[string]string{
			"--delimiter": "d", "--fields": "f", "--characters": "c", "--bytes": "b", "--only-delimited": "s",
		},
	},
	"nl":   {values: "b", long: map[string]string{"--body-numbering": "b"}},
	"uniq": {flags: "cdiu", long: map[string]string{"--count": "c", "--repeated": "d", "--ignore-case": "i", "--unique": "u"}},
	"tr":   {flags: "d", long: map[string]string{"--delete": "d"}},
}

func (s *Shell) textCommand(name string, args []string, in io.Reader, out, errout io.Writer, dir string) int {
	fail := func(err error) int { return commandError(errout, name, err, 1) }
	options, operands, err := textOptions[name].parse(args)
	if err != nil {
		return fail(err)
	}
	delimiter, selection, mode := "\t", "", ""
	var selects func(int) bool
	if name == "tr" {
		return translate(operands, hasOption(options, "d"), in, out, fail)
	}
	if refused := checkShellPaths(dir, operands); refused != nil {
		return fail(refused)
	}
	if len(operands) > 1 && name == "uniq" {
		return fail(unsupportedf("extra file operands"))
	}
	if name == "nl" {
		mode = "t"
		for _, opt := range options {
			mode = opt.value
			if len(mode) != 1 || !strings.Contains("ant", mode) {
				return fail(unsupportedf("numbering style %q", mode))
			}
		}
	}
	if name == "cut" {
		for _, opt := range options {
			switch opt.name {
			case "d":
				delimiter = opt.value
			case "f", "c", "b":
				if mode != "" {
					return fail(unsupportedf("multiple selection lists"))
				}
				mode, selection = opt.name, opt.value
			}
		}
		if mode == "" {
			return fail(fmt.Errorf("missing field, character or byte list"))
		}
		if delimiter == "" {
			delimiter = "\x00"
		}
		if len(delimiter) != 1 || (hasOption(options, "d") || hasOption(options, "s")) && mode != "f" {
			return fail(unsupportedf("delimiter or delimiter option"))
		}
		var err error
		selects, err = parseSelection(selection)
		if err != nil {
			return fail(err)
		}
	}
	if len(operands) == 0 {
		operands = []string{"-"}
	}
	status := 0
	numbering := lineNumbering{number: 1, body: true}
	for _, operand := range operands {
		data, err := s.readTextInput(dir, operand, in)
		if err != nil {
			status = fail(fmt.Errorf("%s: %w", operand, err))
			continue
		}
		switch name {
		case "nl":
			numbering.write(data, mode, out)
		case "uniq":
			uniqueLines(data, options, out)
		case "cut":
			cutLines(data, mode, delimiter, hasOption(options, "s"), selects, out)
		}
	}
	return status
}

type lineNumbering struct {
	number int
	body   bool
}

func (n *lineNumbering) write(data, mode string, out io.Writer) {
	for data != "" {
		line, rest, _ := strings.Cut(data, "\n")
		data = rest
		switch line {
		case `\:`, `\:\:`, `\:\:\:`:
			n.number, n.body = 1, line == `\:\:`
			fmt.Fprintln(out)
		default:
			if n.body && (mode == "a" || mode == "t" && line != "") {
				fmt.Fprintf(out, "%6d\t%s\n", n.number, line)
				n.number++
			} else {
				fmt.Fprintln(out, "       "+line)
			}
		}
	}
}

func uniqueLines(data string, options []commandOption, out io.Writer) {
	count, ignoreCase := hasOption(options, "c"), hasOption(options, "i")
	repeated, unique := hasOption(options, "d"), hasOption(options, "u")
	if repeated && unique {
		return
	}
	for data != "" {
		line, rest, _ := strings.Cut(data, "\n")
		key := line
		if ignoreCase {
			key = foldASCII(line)
		}
		n := 1
		for rest != "" {
			next, after, _ := strings.Cut(rest, "\n")
			if ignoreCase {
				next = foldASCII(next)
			}
			if next != key {
				break
			}
			n++
			rest = after
		}
		if (!repeated || n > 1) && (!unique || n == 1) {
			if count {
				fmt.Fprintf(out, "%7d ", n)
			}
			fmt.Fprintln(out, line)
		}
		data = rest
	}
}

func cutLines(data, mode, delimiter string, onlyDelimited bool, selects func(int) bool, out io.Writer) {
	if mode == "f" && delimiter == "\n" {
		lines := strings.Split(strings.TrimSuffix(data, "\n"), "\n")
		if strings.Contains(data, "\n") {
			var selected []string
			for i, line := range lines {
				if selects(i + 1) {
					selected = append(selected, line)
				}
			}
			if len(selected) > 0 || !onlyDelimited {
				fmt.Fprintln(out, strings.Join(selected, delimiter))
			}
		} else if !onlyDelimited && data != "" {
			fmt.Fprintln(out, data)
		}
		return
	}
	for data != "" {
		line, rest, _ := strings.Cut(data, "\n")
		data = rest
		if mode != "f" {
			for i := 0; i < len(line); i++ {
				if selects(i + 1) {
					io.WriteString(out, line[i:i+1])
				}
			}
		} else if strings.Contains(line, delimiter) {
			first := true
			for i, value := range strings.Split(line, delimiter) {
				if selects(i + 1) {
					if !first {
						io.WriteString(out, delimiter)
					}
					io.WriteString(out, value)
					first = false
				}
			}
		} else if onlyDelimited {
			continue
		} else {
			io.WriteString(out, line)
		}
		fmt.Fprintln(out)
	}
}

func parseSelection(list string) (func(int) bool, error) {
	type pair struct{ lo, hi int }
	var ranges []pair
	for _, part := range strings.Split(list, ",") {
		a, b, rangeFound := strings.Cut(part, "-")
		if a == "" && b == "" {
			return nil, fmt.Errorf("invalid selection list")
		}
		lo, hi := 1, int(^uint(0)>>1)
		var err error
		if a != "" {
			lo, err = strconv.Atoi(a)
			if err != nil || lo < 1 {
				return nil, fmt.Errorf("invalid selection list")
			}
		}
		if !rangeFound {
			hi = lo
		} else if b != "" {
			hi, err = strconv.Atoi(b)
			if err != nil || hi < lo {
				return nil, fmt.Errorf("invalid selection list")
			}
		}
		ranges = append(ranges, pair{lo, hi})
	}
	return func(n int) bool {
		for _, p := range ranges {
			if n >= p.lo && n <= p.hi {
				return true
			}
		}
		return false
	}, nil
}

func translate(sets []string, deleteMode bool, in io.Reader, out io.Writer, fail func(error) int) int {
	want := 2
	if deleteMode {
		want = 1
	}
	if len(sets) != want {
		return fail(unsupportedf("invocation (expected %d character sets)", want))
	}
	source, sourceClasses, err := expandTrSet(sets[0], false)
	if err != nil {
		return fail(err)
	}
	var target []byte
	if !deleteMode {
		var targetClasses map[int]string
		target, targetClasses, err = expandTrSet(sets[1], true)
		if err != nil {
			return fail(err)
		}
		for offset, class := range targetClasses {
			if sourceClass := sourceClasses[offset]; sourceClass != "upper" && sourceClass != "lower" {
				return fail(unsupportedf("misaligned character class %s in second set", quoteTextName(class)))
			}
		}
		if len(target) == 0 && len(source) > 0 {
			return fail(fmt.Errorf("empty second set"))
		}
	}
	var present [256]bool
	var replacement [256]byte
	for i, c := range source {
		present[c] = true
		if !deleteMode {
			replacement[c] = target[min(i, len(target)-1)]
		}
	}
	data, err := io.ReadAll(io.LimitReader(in, overlayCap+1))
	if err != nil {
		return fail(err)
	}
	if len(data) > overlayCap {
		return fail(unsupportedf("input beyond the buffer limit"))
	}
	result := data[:0]
	for _, c := range data {
		if !present[c] {
			result = append(result, c)
		} else if !deleteMode {
			result = append(result, replacement[c])
		}
	}
	out.Write(result)
	return 0
}

func expandTrSet(set string, destination bool) ([]byte, map[int]string, error) {
	classes := make(map[int]string)
	var expanded []byte
	for len(set) > 0 {
		if rest, ok := strings.CutPrefix(set, "[:"); ok {
			if class, remaining, ok := strings.Cut(rest, ":]"); ok {
				values, err := trClass(class)
				if err != nil {
					return nil, nil, err
				}
				if destination && class != "upper" && class != "lower" {
					return nil, nil, unsupportedf("character class %s in the second set", quoteTextName(class))
				}
				classes[len(expanded)] = class
				expanded = append(expanded, values...)
				set = remaining
				continue
			}
		}
		if rest, ok := strings.CutPrefix(set, "[="); ok {
			if char, remaining, ok := strings.Cut(rest, "=]"); ok && char != "" {
				if destination {
					return nil, nil, unsupportedf("equivalence class in second set")
				}
				b, trailing := trByte(char)
				if trailing != "" {
					return nil, nil, fmt.Errorf("invalid equivalence class")
				}
				expanded = append(expanded, b)
				set = remaining
				continue
			}
		}
		if set[0] == '[' && len(set) > 1 {
			_, rest := trByte(set[1:])
			if strings.HasPrefix(rest, "*") && strings.Contains(rest, "]") {
				return nil, nil, unsupportedf("set repetition")
			}
		}
		first, remaining := trByte(set)
		if strings.HasPrefix(remaining, "-") && len(remaining) > 1 {
			last, trailing := trByte(remaining[1:])
			if last < first {
				return nil, nil, fmt.Errorf("range endpoints are in reverse order")
			}
			for b := int(first); b <= int(last); b++ {
				expanded = append(expanded, byte(b))
			}
			set = trailing
		} else {
			expanded = append(expanded, first)
			set = remaining
		}
	}
	return expanded, classes, nil
}

func trByte(s string) (byte, string) {
	if len(s) < 2 || s[0] != '\\' {
		return s[0], s[1:]
	}
	s = s[1:]
	if i := strings.IndexByte("abfnrtv", s[0]); i >= 0 {
		return "\a\b\f\n\r\t\v"[i], s[1:]
	}
	if s[0] >= '0' && s[0] <= '7' {
		n, value := 0, 0
		for n < len(s) && n < 3 && s[n] >= '0' && s[n] <= '7' {
			next := value*8 + int(s[n]-'0')
			if next > 255 {
				break
			}
			value = next
			n++
		}
		return byte(value), s[n:]
	}
	return s[0], s[1:]
}

func trClass(class string) ([]byte, error) {
	var values []byte
	for b := byte(0); b < 128; b++ {
		upper, lower, digit := b >= 'A' && b <= 'Z', b >= 'a' && b <= 'z', b >= '0' && b <= '9'
		alnum := upper || lower || digit
		graphic := b >= '!' && b <= '~'
		var match bool
		switch class {
		case "alnum":
			match = alnum
		case "alpha":
			match = upper || lower
		case "blank":
			match = b == ' ' || b == '\t'
		case "cntrl":
			match = b < ' ' || b == 127
		case "digit":
			match = digit
		case "graph":
			match = graphic
		case "lower":
			match = lower
		case "print":
			match = graphic || b == ' '
		case "punct":
			match = graphic && !alnum
		case "space":
			match = b == ' ' || b >= '\t' && b <= '\r'
		case "upper":
			match = upper
		case "xdigit":
			match = digit || b >= 'A' && b <= 'F' || b >= 'a' && b <= 'f'
		default:
			return nil, unsupportedf("character class %s", quoteTextName(class))
		}
		if match {
			values = append(values, b)
		}
	}
	return values, nil
}

func (s *Shell) gitCommand(args []string, errout io.Writer, dir string) int {
	if len(args) != 0 && (args[0] == "status" || args[0] == "diff") {
		_, operands, err := (commandOptions{}).parse(args[1:])
		if err != nil {
			return commandError(errout, "git "+args[0], err, 129)
		}
		if len(operands) != 0 {
			return commandError(errout, "git "+args[0], unsupportedf("operands"), 129)
		}
	}
	for parent := dir; ; parent = path.Dir(parent) {
		if s.fs.Exists(path.Join(parent, ".git")) {
			return commandError(errout, "git", unsupportedf("repository operations in a virtual world"), 128)
		}
		if parent == "/" {
			break
		}
	}
	if len(args) != 0 && (args[0] == "status" || args[0] == "log") {
		fmt.Fprintln(errout, "fatal: not a git repository (or any of the parent directories): .git")
		return 128
	}
	return commandError(errout, "git", unsupportedf("invocation without a virtual repository"), 129)
}
