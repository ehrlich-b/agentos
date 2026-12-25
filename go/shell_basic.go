package main

import (
	"context"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/interp"
)

var nestedShellOptions = commandOptions{values: "c"}

var basicOptions = map[string]commandOptions{
	"uname": {
		flags: "asnrvm", long: map[string]string{
			"--all": "a", "--kernel-name": "s", "--nodename": "n", "--kernel-release": "r",
			"--kernel-version": "v", "--machine": "m",
		},
	},
	"date": {flags: "u", long: map[string]string{"--utc": "u", "--universal": "u"}},
	"pwd":  {flags: "LP"},
	"basename": {
		flags: "az", values: "s", long: map[string]string{"--multiple": "a", "--suffix": "s", "--zero": "z"},
	},
}

func (s *Shell) basicCommand(ctx context.Context, name string, args []string, out, errout io.Writer, dir string) int {
	parseArgs := args
	// A leading minus on a seq operand denotes a negative number.
	if name == "seq" {
		parseArgs = append([]string(nil), args...)
		for i, arg := range parseArgs {
			if arg == "--" {
				break
			}
			if _, err := strconv.Atoi(arg); err == nil && strings.HasPrefix(arg, "-") {
				parseArgs[i] = " " + arg
			}
		}
	}
	options, operands, err := basicOptions[name].parse(parseArgs)
	fail := func(err error) int { return commandError(errout, name, err, 2) }
	if err != nil {
		return fail(err)
	}
	switch name {
	case "true", "false":
		if name == "false" {
			return 1
		}
	case "env", "id", "uname", "pwd":
		if len(operands) != 0 {
			return fail(unsupportedf("operands"))
		}
		switch name {
		case "env":
			fmt.Fprintf(out, "HOME=/home/agent\nUSER=agent\nPATH=/usr/bin:/bin\nPWD=%s\nLANG=C.UTF-8\nTERM=dumb\nSHELL=/bin/bash\n", dir)
		case "id":
			fmt.Fprintln(out, "uid=1000(agent) gid=1000(agent) groups=1000(agent)")
		case "pwd":
			fmt.Fprintln(out, dir)
		case "uname":
			if hasOption(options, "a") {
				fmt.Fprintln(out, "Linux agentos 0.0.0 #1 x86_64 GNU/Linux")
				break
			}
			if len(options) == 0 {
				options = []commandOption{{name: "s"}}
			}
			var fields []string
			for i, key := range "snrvm" {
				if hasOption(options, string(key)) {
					fields = append(fields, []string{"Linux", "agentos", "0.0.0", "#1", "x86_64"}[i])
				}
			}
			fmt.Fprintln(out, strings.Join(fields, " "))
		}
	case "seq":
		return seqIntegers(ctx, operands, out, fail)
	case "date":
		if len(operands) == 0 {
			fmt.Fprintln(out, epoch.Format("Mon Jan _2 15:04:05 MST 2006"))
		} else if len(operands) == 1 && operands[0] == "+%Y" {
			fmt.Fprintln(out, epoch.Year())
		} else {
			return fail(unsupportedf("date format or operand"))
		}
	case "basename":
		if len(operands) == 0 {
			return fail(fmt.Errorf("missing operand"))
		}
		suffix := ""
		for _, opt := range options {
			if opt.name == "s" {
				suffix = opt.value
			}
		}
		if !hasOption(options, "a") && !hasOption(options, "s") {
			if len(operands) > 2 {
				return fail(fmt.Errorf("extra operand %s", quoteTextName(operands[2])))
			}
			if len(operands) == 2 {
				suffix, operands = operands[1], operands[:1]
			}
		}
		ending := "\n"
		if hasOption(options, "z") {
			ending = "\x00"
		}
		for _, operand := range operands {
			base := shellBasename(operand)
			if base != suffix && base != "/" {
				base = strings.TrimSuffix(base, suffix)
			}
			fmt.Fprint(out, base, ending)
		}
	case "dirname":
		if len(operands) == 0 {
			return fail(fmt.Errorf("missing operand"))
		}
		for _, operand := range operands {
			trimmed := strings.TrimRight(operand, "/")
			dirname := "."
			if trimmed == "" && operand != "" {
				dirname = "/"
			} else if i := strings.LastIndexByte(trimmed, '/'); i >= 0 {
				dirname = strings.TrimRight(trimmed[:i], "/")
				if dirname == "" {
					dirname = "/"
				}
			}
			fmt.Fprintln(out, dirname)
		}
	case "which", "command-v", "type", "hash":
		status := 0
		if len(operands) == 0 {
			if name == "hash" {
				fmt.Fprintln(out, "hash: hash table empty")
				return 0
			}
			return 1
		}
		for _, operand := range operands {
			if name != "which" && name != "hash" && interp.IsBuiltin(operand) {
				if name == "type" {
					fmt.Fprintf(out, "%s is a shell builtin\n", operand)
				} else {
					fmt.Fprintln(out, operand)
				}
				continue
			}
			executable := "/usr/bin/" + operand
			if strings.ContainsRune(operand, '/') {
				executable = operand
			}
			canonical := resolve(dir, executable)
			base := path.Base(canonical)
			if !contains(commandNames, base) || canonical != "/usr/bin/"+base && canonical != "/bin/"+base || !s.fs.Exists(canonical) {
				status = 1
				if name == "type" {
					fmt.Fprintf(errout, "bash: type: %s: not found\n", operand)
				}
				continue
			}
			if name == "type" {
				fmt.Fprintf(out, "%s is %s\n", operand, executable)
			} else if name != "hash" {
				fmt.Fprintln(out, executable)
			}
		}
		return status
	}
	return 0
}

func shellBasename(name string) string {
	if name == "" {
		return ""
	}
	name = strings.TrimRight(name, "/")
	if name == "" {
		return "/"
	}
	return name[strings.LastIndexByte(name, '/')+1:]
}

func seqIntegers(ctx context.Context, args []string, out io.Writer, fail func(error) int) int {
	if len(args) < 1 || len(args) > 3 {
		return fail(fmt.Errorf("expected LAST, FIRST LAST, or FIRST STEP LAST"))
	}
	var numbers []int
	for _, a := range args {
		n, err := strconv.Atoi(strings.TrimPrefix(a, " "))
		if err != nil {
			return fail(unsupportedf("number %q (expected an integer)", a))
		}
		numbers = append(numbers, n)
	}
	first, step, last := 1, 1, numbers[0]
	if len(numbers) > 1 {
		first, last = numbers[0], numbers[len(numbers)-1]
	}
	if len(numbers) == 3 {
		step = numbers[1]
	}
	if step == 0 {
		return fail(fmt.Errorf("zero increment"))
	}
	for i, n := first, 0; step > 0 && i <= last || step < 0 && i >= last; n++ {
		if n >= 100000 {
			return fail(unsupportedf("output beyond the 100000-line limit"))
		}
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if _, err := fmt.Fprintln(out, i); err != nil {
			return 1
		}
		next := i + step
		if step > 0 && next < i || step < 0 && next > i {
			break
		}
		i = next
	}
	return 0
}
