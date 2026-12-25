package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

// Short options are grouped by whether they take a value. Long options map to
// their short equivalent or, for long-only options, to their own name.
type commandOptions struct {
	flags, values, attachedValues string
	long                          map[string]string
	longFlags                     map[string]bool
	shortAliases                  map[byte]string
}

type commandOption struct{ name, value, spelling string }

func (t commandOptions) take(args []string) ([]commandOption, int, error) {
	token := args[0]
	label := token
	if strings.ContainsAny(label, "\r\n") {
		label = fmt.Sprintf("%q", label)
	}
	unsupported := unsupportedf("option %s", label)
	spelling := token
	takeValue := func(name, value string, attached bool) ([]commandOption, int, error) {
		if attached {
			return []commandOption{{name, value, spelling}}, 1, nil
		}
		if len(args) < 2 {
			return nil, 0, fmt.Errorf("%s requires an argument", token)
		}
		return []commandOption{{name, args[1], spelling}}, 2, nil
	}
	if strings.HasPrefix(token, "--") {
		key, value, attached := strings.Cut(token, "=")
		spelling = key
		name, ok := t.long[key]
		if !ok {
			return nil, 0, unsupported
		}
		if strings.HasPrefix(name, "--") && !t.longFlags[name] || strings.Contains(t.values, name) {
			return takeValue(name, value, attached)
		}
		if strings.Contains(t.attachedValues, name) {
			return []commandOption{{name, value, spelling}}, 1, nil
		}
		if attached {
			return nil, 0, unsupported
		}
		return []commandOption{{name: name, spelling: spelling}}, 1, nil
	}
	var options []commandOption
	for i := 1; i < len(token); i++ {
		c := token[i]
		spelling = "-" + string(c)
		name := t.shortAliases[c]
		if name == "" {
			name = string(c)
		}
		if strings.IndexByte(t.values, c) >= 0 {
			value, n, err := takeValue(name, token[i+1:], i+1 < len(token))
			return append(options, value...), n, err
		}
		if strings.IndexByte(t.attachedValues, c) >= 0 {
			return append(options, commandOption{name, token[i+1:], spelling}), 1, nil
		}
		if strings.IndexByte(t.flags, c) < 0 {
			return nil, 0, unsupported
		}
		options = append(options, commandOption{name: name, spelling: spelling})
	}
	return options, 1, nil
}

func optionToken(s string) bool {
	return len(s) > 1 && s[0] == '-'
}

// parse validates the entire argument list before a utility reads or writes.
func (t commandOptions) parse(args []string) (options []commandOption, operands []string, err error) {
	for len(args) > 0 {
		if args[0] == "--" {
			return options, append(operands, args[1:]...), nil
		}
		if !optionToken(args[0]) {
			operands = append(operands, args[0])
			args = args[1:]
			continue
		}
		opts, n, err := t.take(args)
		if err != nil {
			return nil, nil, err
		}
		options = append(options, opts...)
		args = args[n:]
	}
	return options, operands, nil
}

func hasOption(options []commandOption, name string) bool {
	for _, opt := range options {
		if opt.name == name {
			return true
		}
	}
	return false
}

type unsupportedCommand string

func (e unsupportedCommand) Error() string { return string(e) }

func unsupportedf(format string, args ...any) error {
	return unsupportedCommand("unsupported " + fmt.Sprintf(format, args...))
}

type shellRefusal struct {
	message string
	status  int
}

func (e *shellRefusal) Error() string { return e.message }

// A refusal bypasses pipelines and redirections. The outer shell emits one
// diagnostic after discarding the virtual filesystem changes from the script.
type refusalOutput struct {
	io.Writer
	refusal *shellRefusal
}

func commandError(out io.Writer, name string, err error, status int) int {
	var refusal *shellRefusal
	if errors.As(err, &refusal) {
		if output, ok := out.(*refusalOutput); ok {
			output.refusal = refusal
		} else {
			fmt.Fprintln(out, refusal)
		}
		return refusal.status
	}
	var unsupported unsupportedCommand
	if errors.As(err, &unsupported) {
		message := name + ": " + strings.NewReplacer("\n", "\\n", "\r", "\\r").Replace(err.Error())
		if output, ok := out.(*refusalOutput); ok {
			output.refusal = &shellRefusal{message, status}
			return status
		}
		fmt.Fprintln(out, message)
		return status
	}
	fmt.Fprintln(out, name+":", err)
	return status
}
