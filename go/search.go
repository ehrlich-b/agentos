package main

import (
	"context"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const scanFileCap = 4096
const scanByteCap = 64 << 20

const scanWait = time.Second

var scanSlots = make(chan struct{}, 4)

type scanSlot struct{ sync.Mutex }
type scanSlotKey struct{}

func acquireScan(ctx context.Context) func() {
	if ctx.Err() != nil {
		return nil
	}
	// A paused find can lend its reserved slot to one scan at a time. Other
	// scans in a child pipeline still need their own slot.
	if slot, ok := ctx.Value(scanSlotKey{}).(*scanSlot); ok && slot.TryLock() {
		return slot.Unlock
	}
	select {
	case scanSlots <- struct{}{}:
		return func() { <-scanSlots }
	default:
	}
	timer := time.NewTimer(scanWait)
	defer timer.Stop()
	select {
	case scanSlots <- struct{}{}:
		return func() { <-scanSlots }
	case <-ctx.Done():
		return nil
	case <-timer.C:
		return nil
	}
}

const trigramHashBits = 14

type trigramSet [1 << (trigramHashBits - 6)]uint64

type searchDocument struct {
	path  string
	grams trigramSet
}

// The fixed-size, per-file signatures bound index memory independently of the
// image's byte size. Hash collisions can only add candidates.
type searchIndex []searchDocument

func trigram(s string, i int) uint16 {
	value := uint32(s[i])<<16 | uint32(s[i+1])<<8 | uint32(s[i+2])
	return uint16(value * 0x9e3779b1 >> (32 - trigramHashBits))
}

func (set *trigramSet) add(gram uint16) {
	set[gram/64] |= 1 << (gram % 64)
}

func (set *trigramSet) contains(gram uint16) bool {
	return set[gram/64]&(1<<(gram%64)) != 0
}

func buildSearchIndex(files map[string]string) searchIndex {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	// Compare path components to match Walk's traversal order.
	slices.SortFunc(paths, func(a, b string) int {
		for {
			aName, aRest, _ := strings.Cut(a, "/")
			bName, bRest, _ := strings.Cut(b, "/")
			if aName != bName {
				return strings.Compare(aName, bName)
			}
			if aRest == "" || bRest == "" {
				return strings.Compare(aRest, bRest)
			}
			a, b = aRest, bRest
		}
	})
	idx := make(searchIndex, len(paths))
	for i, p := range paths {
		doc := &idx[i]
		doc.path = p
		data := files[p]
		for j := 0; j+2 < len(data); j++ {
			doc.grams.add(trigram(data, j))
		}
	}
	return idx
}

func (idx searchIndex) candidates(pattern string) []string {
	var seen trigramSet
	var query []uint16
	for i := 0; i+2 < len(pattern); i++ {
		gram := trigram(pattern, i)
		if !seen.contains(gram) {
			seen.add(gram)
			query = append(query, gram)
		}
	}
	var paths []string
files:
	for i := range idx {
		doc := &idx[i]
		for _, gram := range query {
			if !doc.grams.contains(gram) {
				continue files
			}
		}
		paths = append(paths, doc.path)
	}
	return paths
}

func (s *Shell) rgCommand(ctx context.Context, args []string, in io.Reader, out, errout io.Writer, dir string) int {
	const name = "rg"
	definition := searchCommandDefinitions[name]
	opts, operands, err := definition.parse(args, s.commandOptions[name])
	if err != nil {
		return definition.argumentError(errout, err)
	}
	var flags, outputMode, filename string
	var patterns []string
	type filter struct {
		glob    string
		include bool
	}
	var filters []filter
	hasInclude, fold := false, false
	filesOnly, hidden, quietErrors := false, false, false
	max := -1
	for _, opt := range opts {
		switch opt.name {
		case "e":
			patterns = append(patterns, opt.value)
		case "g", "--include", "--exclude":
			include := opt.name != "--exclude"
			glob := opt.value
			if opt.name == "g" && strings.HasPrefix(glob, "!") {
				include, glob = false, glob[1:]
			}
			glob = strings.ReplaceAll(glob, "[!", "[^")
			if _, err := path.Match(glob, ""); err != nil || glob == "" || strings.ContainsAny(glob, "{}") || strings.Contains(glob, "**") || strings.HasSuffix(glob, "/") {
				return commandError(errout, definition.file, unsupportedf("glob %q", opt.value), 2)
			}
			filters = append(filters, filter{glob, include})
			hasInclude = hasInclude || include
		case "m":
			max, _ = strconv.Atoi(opt.value)
		case "--files":
			filesOnly = true
		case "--hidden":
			hidden = true
		case "--no-messages":
			quietErrors = true
		case "E", "r", "--no-heading":
			// rg already uses extended regular expressions, searches
			// recursively, and prints results without headings.
		case "i", "s":
			fold = opt.name == "i"
		case "h", "H":
			filename = opt.name
		case "l", "L", "c":
			if outputMode != "" && outputMode != opt.name {
				return commandError(errout, name, unsupportedf("combination of -%s and -%s", outputMode, opt.name), 2)
			}
			outputMode = opt.name
			flags += opt.name
		default:
			flags += opt.name
		}
	}

	paths := operands["paths"]
	if refused := checkShellPaths(dir, paths); refused != nil {
		return commandError(errout, name, refused, refused.status)
	}
	literal := strings.Contains(flags, "F")
	word := strings.Contains(flags, "w")
	invert := strings.Contains(flags, "v")
	var re *regexp.Regexp
	var pattern string
	if !filesOnly {
		if len(patterns) == 0 {
			patterns = operands["pattern"]
		}
		pattern = patterns[0]
		var expressions []string
		for _, pattern := range patterns {
			if literal {
				pattern = regexp.QuoteMeta(pattern)
			}
			expressions = append(expressions, "(?:"+pattern+")")
		}
		expr := strings.Join(expressions, "|")
		if word {
			expr = `\b(?:` + expr + `)\b`
		}
		if fold {
			expr = "(?i)" + expr
		}
		var err error
		re, err = regexp.Compile(expr)
		if err != nil {
			return commandError(errout, definition.file, fmt.Errorf("invalid pattern: %w", err), 2)
		}
		if max == 0 {
			return 1
		}
	}
	if len(paths) == 0 {
		paths = []string{"."}
	}
	// Read pipeline input before taking a slot. Its producer may itself be
	// waiting to run a multi-file search.
	var stdin string
	multiple := len(paths) > 1
	var hasDirectory bool
	for _, arg := range paths {
		if arg == "-" && !filesOnly {
			b, err := io.ReadAll(io.LimitReader(in, scanByteCap+1))
			if err != nil {
				return 2
			}
			if len(b) > scanByteCap {
				return commandError(errout, name, unsupportedf("input beyond the scan limit"), 2)
			}
			stdin = string(b)
			break
		}
	}
	for _, arg := range paths {
		if arg == "-" && !filesOnly {
			continue
		}
		root := resolve(dir, arg)
		if _, isFile := s.fs.Read(root); !isFile && s.fs.IsDir(root) {
			hasDirectory = true
			break
		}
	}
	if multiple || hasDirectory {
		release := acquireScan(ctx)
		if release == nil {
			fmt.Fprintln(errout, name+": search busy or cancelled; narrow your search")
			return 2
		}
		defer release()
	}
	// RE2 treats invalid UTF-8 bytes as U+FFFD. The byte index cannot filter
	// that rune or case-folded and inverted matches without missing results.
	byteLiteral := !filesOnly && len(patterns) == 1 && literal && !fold && !strings.ContainsRune(pattern, '\uFFFD')
	idx := s.fs.w.search
	fullLiteral := hasDirectory && idx != nil && byteLiteral && !invert
	indexed := fullLiteral && len(pattern) >= 3
	var candidatePaths []string
	var candidates map[string]bool
	// Count and -L report on nonmatching files. grep also needs the full file
	// count for its automatic filename prefixes.
	candidatesOnly := indexed && name == "rg" && !strings.ContainsAny(flags, "Lc") && !s.fs.hasOverlay()
	if indexed {
		candidatePaths = idx.candidates(pattern)
		if !candidatesOnly {
			candidates = make(map[string]bool, len(candidatePaths))
			for _, p := range candidatePaths {
				candidates[p] = true
			}
		}
	}
	type item struct {
		display, data string
		skip          bool
	}
	var files []item
	fileCap, byteCap := scanFileCap, int64(scanByteCap)
	if fullLiteral {
		fileCap = len(s.fs.w.files) + overlayEntryCap
		byteCap += s.fs.w.bytes + overlayCap
	}
	var byteCount int64
	visited := 0
	budgetHit := false
	addFile := func(display, data string, skip bool) bool {
		if !skip {
			byteCount += int64(len(data))
		}
		if len(files) >= fileCap || byteCount > byteCap {
			budgetHit = true
			return false
		}
		files = append(files, item{display, data, skip})
		return true
	}
	allowed := func(file string) bool {
		included := !hasInclude
		for _, f := range filters {
			if matchesSearchGlob(f.glob, file, dir) {
				if !f.include {
					return false
				}
				included = true
			}
		}
		return included
	}

	status := 0
	for _, a := range paths {
		if ctx.Err() != nil {
			return 2
		}
		if budgetHit {
			break
		}
		if a == "-" && !filesOnly {
			addFile("", stdin, false)
			stdin = ""
			continue
		}
		root := resolve(dir, a)
		if data, ok := s.fs.Read(root); ok {
			if allowed(root) {
				if filesOnly {
					data = ""
				}
				addFile(a, data, false)
			}
			continue
		}
		if !s.fs.IsDir(root) {
			if !quietErrors {
				fmt.Fprintf(errout, "%s: %s: No such file or directory\n", name, a)
			}
			status = 2
			continue
		}
		prefix := strings.TrimSuffix(root, "/") + "/"
		addPath := func(p, data string, skip bool) bool {
			display := path.Join(a, strings.TrimPrefix(p, prefix))
			return !allowed(p) || addFile(display, data, skip)
		}
		if candidatesOnly {
			for _, p := range candidatePaths {
				if ctx.Err() != nil {
					return 2
				}
				if strings.HasPrefix(p, prefix) && s.fs.w.visibleBelow(p, root) && !addPath(p, s.fs.w.files[p], false) {
					break
				}
			}
			continue
		}
		_ = s.fs.Walk(root, -1, func(p string, isDir bool, _ int) bool {
			if ctx.Err() != nil {
				return false
			}
			visited++
			if !fullLiteral && visited > scanFileCap {
				budgetHit = true
				return false
			}
			if isDir {
				return true
			}
			if filesOnly {
				rel := strings.TrimPrefix(p, prefix)
				if !hidden && (strings.HasPrefix(rel, ".") || strings.Contains(rel, "/.")) {
					return true
				}
				return addPath(p, "", false)
			}
			data, check := s.fs.searchFile(p, !indexed || candidates[p])
			return addPath(p, data, !check)
		})
	}
	if budgetHit {
		fmt.Fprintln(errout, name+": scan limit exceeded; results are incomplete; narrow your search")
	}
	if ctx.Err() != nil {
		return 2
	}
	if filesOnly {
		for _, f := range files {
			fmt.Fprintln(out, f.display)
		}
		if budgetHit || status != 0 {
			return 2
		}
		if len(files) == 0 {
			return 1
		}
		return 0
	}
	matchLine := re.MatchString
	if byteLiteral && !word {
		matchLine = func(line string) bool { return strings.Contains(line, pattern) }
	}
	matched := false
	for _, f := range files {
		if ctx.Err() != nil {
			return 2
		}
		count := 0
		remaining := f.data
		if f.skip || byteLiteral && !invert && !strings.Contains(remaining, pattern) {
			remaining = ""
		}
		for i := 1; remaining != ""; i++ {
			if ctx.Err() != nil {
				return 2
			}
			var line string
			line, remaining, _ = strings.Cut(remaining, "\n")
			if matchLine(line) == invert {
				continue
			}
			matched = true
			count++
			if strings.Contains(flags, "q") {
				if budgetHit {
					return 2
				}
				return 0
			}
			if strings.ContainsAny(flags, "lLc") {
				if !strings.Contains(flags, "c") || max >= 0 && count >= max {
					break
				}
				continue
			}
			prefix := ""
			if filename != "h" && f.display != "" {
				prefix = f.display + ":"
			}
			if f.display != "" || strings.Contains(flags, "n") {
				prefix += strconv.Itoa(i) + ":"
			}
			if strings.Contains(flags, "o") {
				if !invert {
					for _, part := range re.FindAllString(line, -1) {
						if part != "" {
							fmt.Fprintln(out, prefix+part)
						}
					}
				}
			} else {
				fmt.Fprintln(out, prefix+line)
			}
			if max >= 0 && count >= max {
				break
			}
		}
		if strings.Contains(flags, "l") && count > 0 {
			fmt.Fprintln(out, f.display)
		}
		if strings.Contains(flags, "L") && count == 0 {
			fmt.Fprintln(out, f.display)
			matched = true
		}
		if strings.Contains(flags, "c") {
			if f.display != "" && (filename == "H" || filename != "h" && len(files) > 1) {
				fmt.Fprintf(out, "%s:", f.display)
			}
			fmt.Fprintln(out, count)
		}
	}
	if budgetHit {
		return 2
	}
	if status != 0 {
		return status
	}
	if !matched {
		return 1
	}
	return 0
}

func matchesSearchGlob(glob, file, dir string) bool {
	candidate := path.Base(file)
	switch {
	case strings.HasPrefix(glob, "/"):
		candidate = file
	case strings.ContainsRune(glob, '/'):
		candidate = relativeSearchPath(file, dir)
		glob = strings.TrimPrefix(glob, "./")
	}
	ok, _ := path.Match(strings.ReplaceAll(glob, "[!", "[^"), candidate)
	return ok
}

func relativeSearchPath(file, dir string) string {
	var parents string
	for dir != "/" {
		if rel, ok := strings.CutPrefix(file, dir+"/"); ok {
			return parents + rel
		}
		dir = path.Dir(dir)
		parents += "../"
	}
	return parents + strings.TrimPrefix(file, "/")
}

// childDisplay preserves the spelling of a command-line traversal root.
func childDisplay(root, child string) string {
	if strings.HasSuffix(root, "/") {
		return root + child
	}
	return root + "/" + child
}

// GNU find and grep match slashes as ordinary characters in these globs.
func searchGlobMatch(pattern, name string) bool {
	pattern = strings.ReplaceAll(strings.ReplaceAll(pattern, "[!", "[^"), "/", "\x00")
	ok, _ := path.Match(pattern, strings.ReplaceAll(name, "/", "\x00"))
	return ok
}
