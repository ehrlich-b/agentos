package main

import (
	"context"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
)

var diffOptions = commandOptions{
	flags: "uq",
	long:  map[string]string{"--unified": "u", "--brief": "q", "--normal": "N"},
}

type diffInput struct {
	data     string
	modified time.Time
}

func (s *Shell) diffCommand(ctx context.Context, args []string, in io.Reader, out, errout io.Writer, dir string) int {
	fail := func(err error) int { return commandError(errout, "diff", err, 2) }
	style := ""
	quiet, options := false, true
	var files []string
	for len(args) > 0 {
		a := args[0]
		if options && a == "--" {
			options = false
		} else if options && optionToken(a) {
			opts, _, err := diffOptions.take(args)
			if err != nil {
				return fail(err)
			}
			for _, opt := range opts {
				switch opt.name {
				case "u", "N":
					if style != "" && style != opt.name {
						fmt.Fprintln(errout, "diff: conflicting output style options")
						fmt.Fprintln(errout, "diff: Try 'diff --help' for more information.")
						return 2
					}
					style = opt.name
				case "q":
					quiet = true
				}
			}
		} else {
			files = append(files, a)
		}
		args = args[1:]
	}
	if len(files) != 2 {
		return fail(fmt.Errorf("expected two files"))
	}
	if refused := checkShellPaths(dir, files); refused != nil {
		return fail(refused)
	}
	if files[0] == "-" && files[1] == "-" {
		return 0
	}
	var directories [2]bool
	for i, label := range files {
		directories[i] = label != "-" && label != "" && s.fs.IsDir(resolve(dir, label))
	}
	if directories[0] && directories[1] {
		return fail(unsupportedf("comparison of two directories"))
	}
	for i, directory := range directories {
		if directory {
			if files[1-i] == "-" {
				return fail(fmt.Errorf("cannot compare %q to a directory", "-"))
			}
			files[i] = childDisplay(files[i], path.Base(files[1-i]))
		}
	}
	var input [2]diffInput
	status := 0
	for i, label := range files {
		if label == "-" {
			b, err := io.ReadAll(io.LimitReader(in, int64(scanByteCap)+1))
			if err != nil {
				return fail(err)
			}
			input[i] = diffInput{data: string(b), modified: epoch}
			if v, ok := in.(*virtualFile); ok {
				if info, err := s.fs.Stat(v.p); err == nil {
					input[i].modified = info.ModTime()
				}
			}
			continue
		}
		var haveFile bool
		input[i], haveFile = s.fs.diffInput(resolve(dir, label))
		switch {
		case label == "" || !haveFile:
			status = fail(fmt.Errorf("%s: No such file or directory", label))
		case strings.HasSuffix(label, "/"):
			status = fail(fmt.Errorf("%s: Not a directory", label))
		}
	}
	if status != 0 {
		return status
	}
	a, b := input[0], input[1]
	if len(a.data) > scanByteCap || len(b.data) > scanByteCap {
		return fail(fmt.Errorf("input limit exceeded"))
	}
	if a.data == b.data {
		return 0
	}
	if quiet {
		fmt.Fprintf(out, "Files %s and %s differ\n", files[0], files[1])
		return 1
	}
	if strings.ContainsRune(a.data, 0) || strings.ContainsRune(b.data, 0) {
		fmt.Fprintf(out, "Binary files %s and %s differ\n", files[0], files[1])
		return 1
	}
	const lineCap = 256 << 10
	if strings.Count(a.data, "\n") > lineCap || strings.Count(b.data, "\n") > lineCap {
		return fail(fmt.Errorf("input line limit exceeded"))
	}
	left, right := diffLines(a.data), diffLines(b.data)
	changes, err := diffChanges(ctx, left, right)
	if err != nil {
		return fail(err)
	}
	if style == "u" {
		const stamp = "2006-01-02 15:04:05.000000000 -0700"
		fmt.Fprintf(out, "--- %s\t%s\n+++ %s\t%s\n", diffLabel(files[0]), a.modified.UTC().Format(stamp), diffLabel(files[1]), b.modified.UTC().Format(stamp))
		writeUnifiedDiff(out, left, right, changes)
	} else {
		writeNormalDiff(out, left, right, changes)
	}
	return 1
}

func (f *FS) diffInput(p string) (diffInput, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.worldView.read(p)
	return diffInput{data, f.modifiedLocked(p)}, ok
}

func diffLines(data string) []string {
	if data == "" {
		return nil
	}
	lines := strings.SplitAfter(data, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

type diffChange struct {
	left, right    int
	deleted, added int
}

// diffChanges builds the edit script from a longest common subsequence. Trim
// common ends and bound the remaining matrix before allocating it.
func diffChanges(ctx context.Context, left, right []string) ([]diffChange, error) {
	start, n, m := 0, len(left), len(right)
	for start < n && start < m && left[start] == right[start] {
		start++
	}
	for n > start && m > start && left[n-1] == right[m-1] {
		n--
		m--
	}
	a, b := left[start:n], right[start:m]
	if len(a) == 0 && len(b) == 0 {
		return nil, nil
	}
	if len(a) == 0 || len(b) == 0 {
		return []diffChange{{start, start, len(a), len(b)}}, nil
	}
	const cellCap = 4 << 20
	stride := len(b) + 1
	if len(a)+1 > cellCap/stride {
		return nil, fmt.Errorf("comparison exceeds edit matrix limit")
	}
	lcs := make([]uint32, (len(a)+1)*stride)
	for i := len(a) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for j := len(b) - 1; j >= 0; j-- {
			k := i*stride + j
			if a[i] == b[j] {
				lcs[k] = lcs[k+stride+1] + 1
			} else {
				lcs[k] = max(lcs[k+1], lcs[k+stride])
			}
		}
	}
	var changes []diffChange
	for i, j := 0, 0; i < len(a) || j < len(b); {
		if i < len(a) && j < len(b) && a[i] == b[j] {
			i, j = i+1, j+1
			continue
		}
		change := diffChange{left: start + i, right: start + j}
		for i == len(a) || j == len(b) || a[i] != b[j] {
			if i == len(a) && j == len(b) {
				break
			}
			if j == len(b) || i < len(a) && lcs[(i+1)*stride+j] >= lcs[i*stride+j+1] {
				i++
				change.deleted++
			} else {
				j++
				change.added++
			}
		}
		changes = append(changes, change)
	}
	return changes, nil
}

func writeNormalDiff(out io.Writer, left, right []string, changes []diffChange) {
	rangeLabel := func(start, count int) string {
		switch count {
		case 0:
			return fmt.Sprint(start)
		case 1:
			return fmt.Sprint(start + 1)
		default:
			return fmt.Sprintf("%d,%d", start+1, start+count)
		}
	}
	for _, c := range changes {
		op := 'c'
		if c.deleted == 0 {
			op = 'a'
		} else if c.added == 0 {
			op = 'd'
		}
		fmt.Fprintf(out, "%s%c%s\n", rangeLabel(c.left, c.deleted), op, rangeLabel(c.right, c.added))
		writeDiffLines(out, "< ", left[c.left:c.left+c.deleted])
		if op == 'c' {
			fmt.Fprintln(out, "---")
		}
		writeDiffLines(out, "> ", right[c.right:c.right+c.added])
	}
}

func writeUnifiedDiff(out io.Writer, left, right []string, changes []diffChange) {
	const context = 3
	rangeLabel := func(start, end int) string {
		switch end - start {
		case 0:
			return fmt.Sprintf("%d,0", start)
		case 1:
			return fmt.Sprint(start + 1)
		default:
			return fmt.Sprintf("%d,%d", start+1, end-start)
		}
	}
	for len(changes) > 0 {
		n := 1
		for n < len(changes) && changes[n].left-(changes[n-1].left+changes[n-1].deleted) <= 2*context {
			n++
		}
		first, last := changes[0], changes[n-1]
		aStart, bStart := max(0, first.left-context), max(0, first.right-context)
		aEnd := min(len(left), last.left+last.deleted+context)
		bEnd := min(len(right), last.right+last.added+context)
		fmt.Fprintf(out, "@@ -%s +%s @@\n", rangeLabel(aStart, aEnd), rangeLabel(bStart, bEnd))
		for _, c := range changes[:n] {
			writeDiffLines(out, " ", left[aStart:c.left])
			writeDiffLines(out, "-", left[c.left:c.left+c.deleted])
			writeDiffLines(out, "+", right[c.right:c.right+c.added])
			aStart = c.left + c.deleted
		}
		writeDiffLines(out, " ", left[aStart:aEnd])
		changes = changes[n:]
	}
}

func writeDiffLines(out io.Writer, prefix string, lines []string) {
	for _, line := range lines {
		fmt.Fprint(out, prefix, line)
		if !strings.HasSuffix(line, "\n") {
			fmt.Fprint(out, "\n\\ No newline at end of file\n")
		}
	}
}

func diffLabel(name string) string {
	if strings.ContainsAny(name, " \t\n\r\v\f\"\\") {
		return fmt.Sprintf("%q", name)
	}
	return name
}
