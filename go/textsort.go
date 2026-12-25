package main

import (
	"fmt"
	"io"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type sortOrder struct {
	fold, numeric, reverse bool
}

type sortPosition struct {
	field, column int
	skipBlanks    bool
}

type sortKey struct {
	start, end sortPosition
	order      sortOrder
}

var numericPrefix = regexp.MustCompile(`^[ \t]*-?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)`)

func (s *Shell) sortFiles(files []string, options []commandOption, in io.Reader, out, errout io.Writer, dir string) int {
	global := sortOrder{hasOption(options, "f"), hasOption(options, "n"), hasOption(options, "r")}
	blank := hasOption(options, "b")
	fail := func(err error) int { return commandError(errout, "sort", err, 1) }
	var separator string
	var keys []sortKey
	for _, opt := range options {
		switch opt.name {
		case "t":
			value := opt.value
			if value == `\0` {
				value = "\x00"
			}
			if len(value) != 1 {
				return fail(fmt.Errorf("field separator must be one byte"))
			}
			if separator != "" && separator != value {
				return fail(fmt.Errorf("incompatible field separators"))
			}
			separator = value
		case "k":
			key, err := parseSortKey(opt.value, global, blank)
			if err != nil {
				return fail(err)
			}
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		keys = append(keys, sortKey{start: sortPosition{skipBlanks: blank}, order: global})
	}
	type keyValue struct {
		text   string
		number *big.Rat
	}
	valueFor := func(line string, key sortKey) keyValue {
		start := sortKeyOffset(line, separator, key.start, false)
		end := len(line)
		if key.end.field != 0 {
			end = sortKeyOffset(line, separator, key.end, true)
		}
		value := line[start:max(start, end)]
		if key.order.numeric {
			n := new(big.Rat)
			if prefix := strings.TrimLeft(numericPrefix.FindString(value), " \t"); prefix != "" {
				n.SetString(prefix)
			}
			return keyValue{number: n}
		}
		if key.order.fold {
			value = foldASCII(value)
		}
		return keyValue{text: value}
	}
	type row struct {
		line  string
		first keyValue
	}
	var rows []row
	for _, file := range files {
		data, err := s.readTextInput(dir, file, in)
		if err != nil {
			return commandError(errout, "sort", fmt.Errorf("cannot read: %s: %w", file, err), 2)
		}
		for data != "" {
			line, rest, _ := strings.Cut(data, "\n")
			data = rest
			rows = append(rows, row{line: line, first: valueFor(line, keys[0])})
		}
	}
	compareKeys := func(a, b row) int {
		for i, key := range keys {
			left, right := a.first, b.first
			if i != 0 {
				// Resolve secondary keys only for ties to keep storage linear in the input.
				left, right = valueFor(a.line, key), valueFor(b.line, key)
			}
			var cmp int
			if key.order.numeric {
				cmp = left.number.Cmp(right.number)
			} else {
				cmp = strings.Compare(left.text, right.text)
			}
			if cmp != 0 {
				if key.order.reverse {
					return -cmp
				}
				return cmp
			}
		}
		return 0
	}
	unique, stable := hasOption(options, "u"), hasOption(options, "s")
	slices.SortStableFunc(rows, func(a, b row) int {
		cmp := compareKeys(a, b)
		if cmp == 0 && !unique && !stable {
			cmp = strings.Compare(a.line, b.line)
			if global.reverse {
				cmp = -cmp
			}
		}
		return cmp
	})
	for i, r := range rows {
		if !unique || i == 0 || compareKeys(rows[i-1], r) != 0 {
			fmt.Fprintln(out, r.line)
		}
	}
	return 0
}

func parseSortKey(value string, global sortOrder, blank bool) (sortKey, error) {
	var key sortKey
	first, last, hasEnd := strings.Cut(value, ",")
	start, startMods, err := parseSortPosition(first, false)
	if err != nil {
		return key, err
	}
	key.start = start
	var endMods string
	if hasEnd {
		key.end, endMods, err = parseSortPosition(last, true)
		if err != nil {
			return key, err
		}
	}
	mods := startMods + endMods
	if mods == "" {
		key.order = global
		key.start.skipBlanks, key.end.skipBlanks = blank, blank
	} else {
		key.order = sortOrder{strings.Contains(mods, "f"), strings.Contains(mods, "n"), strings.Contains(mods, "r")}
		key.start.skipBlanks = strings.Contains(startMods, "b")
		key.end.skipBlanks = strings.Contains(endMods, "b")
	}
	return key, nil
}

func parseSortPosition(s string, end bool) (sortPosition, string, error) {
	var pos sortPosition
	number := func() (int, error) {
		size := len(s) - len(strings.TrimLeft(s, "0123456789"))
		n, err := strconv.Atoi(s[:size])
		s = s[size:]
		return n, err
	}
	field, err := number()
	if err != nil || field == 0 {
		return pos, "", fmt.Errorf("invalid key position")
	}
	pos.field = field
	if strings.HasPrefix(s, ".") {
		s = s[1:]
		pos.column, err = number()
		if err != nil || pos.column == 0 && !end {
			return pos, "", fmt.Errorf("invalid key character position")
		}
	}
	if strings.Trim(s, "bfnr") != "" {
		return pos, "", unsupportedf("key modifiers %s", quoteTextName(s))
	}
	return pos, s, nil
}

func sortKeyOffset(line, separator string, pos sortPosition, end bool) int {
	start := 0
	for field := 1; field < pos.field; field++ {
		if start == len(line) {
			return start
		}
		if separator != "" {
			i := strings.IndexByte(line[start:], separator[0])
			if i < 0 {
				return len(line)
			}
			start += i + 1
		} else {
			start = sortFieldEnd(line, start)
		}
	}
	if end && pos.column == 0 {
		if separator == "" {
			return sortFieldEnd(line, start)
		}
		if i := strings.IndexByte(line[start:], separator[0]); i >= 0 {
			return start + i
		}
		return len(line)
	}
	if pos.skipBlanks {
		start += len(line[start:]) - len(strings.TrimLeft(line[start:], " \t"))
	}
	offset := pos.column
	if !end && offset > 0 {
		offset--
	}
	return start + min(len(line)-start, offset)
}

func sortFieldEnd(line string, start int) int {
	for start < len(line) && (line[start] == ' ' || line[start] == '\t') {
		start++
	}
	for start < len(line) && line[start] != ' ' && line[start] != '\t' {
		start++
	}
	return start
}

func foldASCII(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'a' && s[i] <= 'z' {
			folded := []byte(s)
			for j := i; j < len(folded); j++ {
				if folded[j] >= 'a' && folded[j] <= 'z' {
					folded[j] -= 'a' - 'A'
				}
			}
			return string(folded)
		}
	}
	return s
}
