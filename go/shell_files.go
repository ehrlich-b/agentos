package main

import (
	"bufio"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
)

var fileOptions = map[string]commandOptions{
	"cat": {
		flags: "AbeEnstTv", long: map[string]string{
			"--show-all": "A", "--number-nonblank": "b", "--show-ends": "E", "--number": "n",
			"--squeeze-blank": "s", "--show-tabs": "T", "--show-nonprinting": "v",
		},
	},
	"mkdir": {flags: "p", long: map[string]string{"--parents": "p"}},
	"rm":    {flags: "rRf", long: map[string]string{"--recursive": "r", "--force": "f"}},
	"tee":   {flags: "a", long: map[string]string{"--append": "a"}},
	"ls": {
		flags: "1aAdlRr", long: map[string]string{
			"--all": "a", "--almost-all": "A", "--directory": "d", "--recursive": "R", "--reverse": "r",
		},
	},
}

func (s *Shell) catFiles(files []string, options []commandOption, in io.Reader, out, errout io.Writer, dir string) int {
	numberNonblank := hasOption(options, "b")
	number := numberNonblank || hasOption(options, "n")
	squeeze := hasOption(options, "s")
	showAll, showE, showT := hasOption(options, "A"), hasOption(options, "e"), hasOption(options, "t")
	showEnds := showAll || showE || hasOption(options, "E")
	showTabs := showAll || showT || hasOption(options, "T")
	showNonprinting := showAll || showE || showT || hasOption(options, "v")
	writer := bufio.NewWriter(out)
	status, line := 0, 1
	start, blank, carriageReturn := true, false, false
	for _, file := range files {
		data, err := s.readTextInput(dir, file, in)
		if err != nil {
			status = commandError(errout, "cat", fmt.Errorf("%s: %w", file, err), 1)
			continue
		}
		if len(options) == 0 {
			writer.WriteString(data)
			continue
		}
		for i := 0; i < len(data); i++ {
			b := data[i]
			if carriageReturn {
				// With -E alone a carriage return is visible only before a newline.
				if b == '\n' {
					writer.WriteString("^M")
				} else {
					writer.WriteByte('\r')
				}
				carriageReturn = false
			}
			if start {
				if b == '\n' && squeeze && blank {
					continue
				}
				blank = b == '\n'
				if number && (!numberNonblank || !blank) {
					fmt.Fprintf(writer, "%6d\t", line)
					line++
				}
			}
			start = b == '\n'
			switch {
			case b == '\n':
				if showEnds {
					writer.WriteByte('$')
				}
				writer.WriteByte(b)
			case b == '\t' && showTabs:
				writer.WriteString("^I")
			case b == '\t':
				writer.WriteByte(b)
			case showNonprinting:
				if b >= 128 {
					writer.WriteString("M-")
					b -= 128
				}
				switch {
				case b < 32:
					writer.WriteByte('^')
					writer.WriteByte(b + '@')
				case b == 127:
					writer.WriteString("^?")
				default:
					writer.WriteByte(b)
				}
			case b == '\r' && showEnds:
				carriageReturn = true
			default:
				writer.WriteByte(b)
			}
		}
	}
	if carriageReturn {
		writer.WriteByte('\r')
	}
	if err := writer.Flush(); err != nil {
		return commandError(errout, "cat", err, 1)
	}
	return status
}

func (s *Shell) fileCommand(name string, args []string, in io.Reader, out, errout io.Writer, dir string) int {
	options, paths, err := fileOptions[name].parse(args)
	fail := func(err error) int { return commandError(errout, name, err, 1) }
	if err != nil {
		return fail(err)
	}
	if refused := checkShellPaths(dir, paths); refused != nil {
		return fail(refused)
	}
	if name == "tee" {
		return s.tee(paths, hasOption(options, "a"), in, out, fail, dir)
	}
	if len(paths) == 0 {
		if name == "rm" && hasOption(options, "f") {
			return 0
		}
		return fail(fmt.Errorf("missing operand"))
	}
	for _, operand := range paths {
		if name == "touch" && operand == "-" {
			return fail(unsupportedf("touching standard output"))
		}
		if operand == "" {
			return fail(fmt.Errorf("empty path"))
		}
	}
	if name == "cp" || name == "mv" {
		if len(paths) != 2 {
			return fail(unsupportedf("invocation (expected two paths)"))
		}
		return s.copyOrMove(name, paths, fail, dir)
	}
	status := 0
	for _, operand := range paths {
		p := resolve(dir, operand)
		switch name {
		case "mkdir":
			parents := hasOption(options, "p")
			if s.fs.IsDir(p) && parents {
				continue
			}
			if s.fs.Exists(p) {
				status = fail(fmt.Errorf("%s: File exists", operand))
				continue
			}
			if !parents && !s.fs.IsDir(path.Dir(p)) {
				status = fail(fmt.Errorf("%s: No such file or directory", operand))
				continue
			}
			if err := s.fs.Mkdir(p); err != nil {
				status = fail(err)
			}
		case "touch":
			if err := s.fs.touch(p); err != nil {
				status = fail(err)
			}
		case "rm":
			switch {
			case s.fs.IsDir(p):
				switch {
				case !hasOption(options, "r") && !hasOption(options, "R"):
					status = fail(fmt.Errorf("%s: Is a directory", operand))
				case p == "/" || path.Base(operand) == "." || path.Base(operand) == "..":
					status = fail(fmt.Errorf("refusing to remove %s", operand))
				default:
					var entries []string
					_ = s.fs.Walk(p, -1, func(p string, _ bool, _ int) bool {
						entries = append(entries, p)
						return true
					})
					for i := len(entries) - 1; i >= 0; i-- {
						s.fs.RemoveTreeEntry(entries[i])
						if s.fs.Exists(entries[i]) {
							status = fail(fmt.Errorf("%s: cannot remove", entries[i]))
							break
						}
					}
				}
			case !s.fs.Remove(p) && (s.fs.Exists(p) || !hasOption(options, "f")):
				status = fail(fmt.Errorf("%s: cannot remove", operand))
			}
		}
	}
	return status
}

func (s *Shell) copyOrMove(name string, paths []string, fail func(error) int, dir string) int {
	source, dest := resolve(dir, paths[0]), resolve(dir, paths[1])
	if s.fs.IsDir(source) {
		return fail(unsupportedf("directory source"))
	}
	value, exists := s.fs.Read(source)
	if !exists {
		return fail(fmt.Errorf("%s: No such file or directory", paths[0]))
	}
	if s.fs.IsDir(dest) {
		dest = path.Join(dest, shellBasename(paths[0]))
	}
	if source == dest {
		return fail(fmt.Errorf("%s and %s are the same file", paths[0], paths[1]))
	}
	if strings.HasSuffix(paths[0], "/") || strings.HasSuffix(paths[1], "/") && !s.fs.IsDir(resolve(dir, paths[1])) {
		return fail(fmt.Errorf("Not a directory"))
	}
	if name == "mv" && source == "/dev/null" {
		return fail(unsupportedf("moving a virtual device"))
	}
	if err := s.fs.Write(dest, value); err != nil {
		return fail(err)
	}
	if name == "mv" && !s.fs.Remove(source) {
		return fail(fmt.Errorf("%s: cannot remove", paths[0]))
	}
	return 0
}

func (s *Shell) tee(files []string, appendMode bool, in io.Reader, out io.Writer, fail func(error) int, dir string) int {
	data, err := io.ReadAll(io.LimitReader(in, overlayCap+1))
	if err != nil {
		return fail(err)
	}
	if len(data) > overlayCap {
		return fail(unsupportedf("input beyond the buffer limit"))
	}
	status := 0
	for _, file := range files {
		if file == "" {
			status = fail(fmt.Errorf("empty path"))
			continue
		}
		p := resolve(dir, file)
		value := string(data)
		if appendMode {
			previous, _ := s.fs.Read(p)
			value = previous + value
		}
		if err := s.fs.Write(p, value); err != nil {
			status = fail(err)
		}
	}
	out.Write(data)
	return status
}

func (s *Shell) listCommand(args []string, out, errout io.Writer, dir string) int {
	options, paths, err := fileOptions["ls"].parse(args)
	if err != nil {
		return commandError(errout, "ls", err, 2)
	}
	if refused := checkShellPaths(dir, paths); refused != nil {
		return commandError(errout, "ls", refused, refused.status)
	}
	if len(paths) == 0 {
		paths = []string{"."}
	}
	var hidden string
	for _, opt := range options {
		if opt.name == "a" || opt.name == "A" {
			hidden = opt.name
		}
	}
	all := hidden == "a"
	long, recursive := hasOption(options, "l"), hasOption(options, "R")
	reverse, dirsAsFiles := hasOption(options, "r"), hasOption(options, "d")
	slices.Sort(paths)
	if reverse {
		slices.Reverse(paths)
	}
	status, printed := 0, false
	var directories []string
	show := func(label, name string) {
		if long {
			info, err := s.fs.Stat(name)
			if err != nil {
				fmt.Fprintln(errout, "ls:", err)
				status = 2
				return
			}
			fmt.Fprintf(out, "%s 1 agent agent %d %s ", info.Mode(), info.Size(), info.ModTime().Format("Jan _2 15:04"))
		}
		fmt.Fprintln(out, label)
		printed = true
	}
	for _, operand := range paths {
		name := resolve(dir, operand)
		isDir := s.fs.IsDir(name)
		switch {
		case operand == "" || !s.fs.Exists(name):
			fmt.Fprintf(errout, "ls: cannot access %s: %v\n", quoteTextName(operand), errTextMissing)
			status = 2
		case strings.HasSuffix(operand, "/") && !isDir:
			fmt.Fprintf(errout, "ls: cannot access %s: %v\n", quoteTextName(operand), errTextNotDirectory)
			status = 2
		case !dirsAsFiles && isDir:
			directories = append(directories, operand)
		default:
			show(operand, name)
		}
	}
	var list func(label, name string)
	list = func(label, name string) {
		entries, err := s.fs.List(name)
		if err != nil {
			fmt.Fprintln(errout, "ls:", err)
			status = 2
			return
		}
		if all {
			entries = append(entries, entry{name: ".", isDir: true}, entry{name: "..", isDir: true})
			slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.name, b.name) })
		}
		if reverse {
			slices.Reverse(entries)
		}
		if len(paths) > 1 || recursive {
			if printed {
				fmt.Fprintln(out)
			}
			fmt.Fprintln(out, label+":")
			printed = true
		}
		if long {
			var blocks int64
			for _, item := range entries {
				if hidden != "" || !strings.HasPrefix(item.name, ".") {
					if info, err := s.fs.Stat(path.Join(name, item.name)); err == nil {
						blocks += (info.Size() + 4095) / 4096 * 4
					}
				}
			}
			fmt.Fprintln(out, "total", blocks)
		}
		for _, item := range entries {
			if hidden != "" || !strings.HasPrefix(item.name, ".") {
				show(item.name, path.Join(name, item.name))
			}
		}
		if recursive {
			for _, item := range entries {
				if item.isDir && item.name != "." && item.name != ".." && (hidden != "" || !strings.HasPrefix(item.name, ".")) {
					list(childDisplay(label, item.name), path.Join(name, item.name))
				}
			}
		}
	}
	for _, operand := range directories {
		list(operand, resolve(dir, operand))
	}
	return status
}
