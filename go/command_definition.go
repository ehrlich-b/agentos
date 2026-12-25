package main

import (
	"embed"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

//go:embed commands/*.json
var commandDefinitionFiles embed.FS

type commandDefinition struct {
	Version     int                          `json:"version"`
	Command     string                       `json:"command"`
	Adapter     string                       `json:"adapter"`
	Aliases     []string                     `json:"aliases"`
	Positionals []commandOperandDefinition   `json:"positionals"`
	Options     map[string]commandOptionSpec `json:"options"`
	file        string
	flags       map[string]string
	options     commandOptions
}

type commandOperandDefinition struct {
	Name          string   `json:"name"`
	Type          string   `json:"type"`
	Required      bool     `json:"required"`
	Repeat        bool     `json:"repeat"`
	UnlessOptions []string `json:"unless_options"`
}

type commandOptionSpec struct {
	Flags         []string `json:"flags"`
	Type          string   `json:"type"`
	AllowedValues []string `json:"allowed_values,omitempty"`
}

var (
	commandNameSyntax        = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	optionFlagSyntax         = regexp.MustCompile(`^(?:-[A-Za-z0-9]|--[a-z][a-z0-9-]*)$`)
	searchCommandDefinitions = mustLoadCommandDefinitions()
)

func mustLoadCommandDefinitions() map[string]*commandDefinition {
	definitions, err := loadCommandDefinitions(commandDefinitionFiles)
	if err != nil {
		panic(err)
	}
	return definitions
}

func loadCommandDefinitions(files fs.FS) (map[string]*commandDefinition, error) {
	names, err := fs.Glob(files, "commands/*.json")
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no embedded command definitions")
	}
	definitions := make(map[string]*commandDefinition)
	for _, name := range names {
		raw, err := fs.ReadFile(files, name)
		if err != nil {
			return nil, err
		}
		d := commandDefinition{file: path.Base(name)}
		if err := strictJSON(raw, &d); err != nil {
			return nil, fmt.Errorf("%s: %w", d.file, err)
		}
		if d.Version != 1 || d.file != d.Command+".v1.json" || d.Adapter != "native_search" {
			return nil, fmt.Errorf("%s: invalid command definition version, filename or adapter", d.file)
		}
		if err := d.compileOptions(); err != nil {
			return nil, fmt.Errorf("%s: %w", d.file, err)
		}
		if err := d.validateOperands(); err != nil {
			return nil, fmt.Errorf("%s: %w", d.file, err)
		}
		for _, program := range append([]string{d.Command}, d.Aliases...) {
			if !commandNameSyntax.MatchString(program) || definitions[program] != nil {
				return nil, fmt.Errorf("%s: invalid or duplicate program %q", d.file, program)
			}
			definitions[program] = &d
		}
	}
	return definitions, nil
}

// The native search adapters use the first short spelling, or the first long
// spelling for long-only options. Each spelling also maps to a definition key.
func (d *commandDefinition) compileOptions() error {
	if d.Options == nil {
		return fmt.Errorf("definition requires options")
	}
	d.flags = make(map[string]string)
	d.options = commandOptions{
		long: make(map[string]string), longFlags: make(map[string]bool), shortAliases: make(map[byte]string),
	}
	for _, name := range slices.Sorted(maps.Keys(d.Options)) {
		spec := d.Options[name]
		if !commandNameSyntax.MatchString(name) || len(spec.Flags) == 0 {
			return fmt.Errorf("invalid option %q", name)
		}
		switch spec.Type {
		case "boolean", "string", "glob", "nonnegative-integer":
		default:
			return fmt.Errorf("invalid type for option %q", name)
		}
		for _, value := range spec.AllowedValues {
			if err := spec.validateType(value); err != nil {
				return fmt.Errorf("option %q declares invalid allowed value %q: %w", name, value, err)
			}
		}
		key := spec.Flags[0]
		if i := slices.IndexFunc(spec.Flags, func(flag string) bool { return len(flag) == 2 }); i >= 0 {
			key = spec.Flags[i][1:]
		} else if spec.Type == "boolean" {
			d.options.longFlags[key] = true
		}
		for _, flag := range spec.Flags {
			if !optionFlagSyntax.MatchString(flag) || d.flags[flag] != "" {
				return fmt.Errorf("invalid or duplicate flag %q", flag)
			}
			d.flags[flag] = name
			if len(flag) != 2 {
				d.options.long[flag] = key
			} else {
				if flag[1:] != key {
					d.options.shortAliases[flag[1]] = key
				}
				if spec.Type == "boolean" {
					d.options.flags += flag[1:]
				} else {
					d.options.values += flag[1:]
				}
			}
		}
	}
	d.options.flags = string(slices.Sorted(slices.Values([]rune(d.options.flags))))
	d.options.values = string(slices.Sorted(slices.Values([]rune(d.options.values))))
	return nil
}

func (d *commandDefinition) validateOperands() error {
	if d.Positionals == nil {
		return fmt.Errorf("definition requires positionals")
	}
	seen := make(map[string]bool)
	for i, operand := range d.Positionals {
		if !commandNameSyntax.MatchString(operand.Name) || seen[operand.Name] ||
			!oneOf(operand.Type, "value", "world_path") || operand.Repeat && i != len(d.Positionals)-1 {
			return fmt.Errorf("invalid operand declaration %q", operand.Name)
		}
		seen[operand.Name] = true
		for _, option := range operand.UnlessOptions {
			if _, ok := d.Options[option]; !ok {
				return fmt.Errorf("operand %q refers to unknown option %q", operand.Name, option)
			}
		}
	}
	return nil
}

func (o commandOptionSpec) validateType(value string) error {
	switch o.Type {
	case "boolean":
		if value != "true" {
			return fmt.Errorf("boolean switches accept no argument")
		}
	case "glob":
		if _, err := path.Match(strings.ReplaceAll(value, "[!", "[^"), ""); err != nil {
			return err
		}
	case "nonnegative-integer":
		if n, err := strconv.Atoi(value); err != nil || n < 0 {
			return fmt.Errorf("expected a nonnegative integer in range")
		}
	}
	return nil
}

func (d *commandDefinition) parse(args []string, allowed map[string]bool) ([]commandOption, map[string][]string, error) {
	opts, args, err := d.options.parse(args)
	if err != nil {
		return nil, nil, err
	}
	seen := make(map[string]bool)
	for _, opt := range opts {
		name := d.flags[opt.spelling]
		if allowed != nil && !allowed[name] {
			return nil, nil, fmt.Errorf("option %q is disabled by this run spec", opt.spelling)
		}
		spec := d.Options[name]
		value := opt.value
		if spec.Type == "boolean" {
			value = "true"
		}
		if err := spec.validateType(value); err != nil {
			return nil, nil, fmt.Errorf("invalid value %q for option %q: %w", value, opt.spelling, err)
		}
		if spec.AllowedValues != nil && !slices.Contains(spec.AllowedValues, value) {
			return nil, nil, fmt.Errorf("invalid value %q for option %q: allowed values are %q", value, opt.spelling, spec.AllowedValues)
		}
		seen[name] = true
	}
	operands := make(map[string][]string)
	for _, operand := range d.Positionals {
		if slices.ContainsFunc(operand.UnlessOptions, func(name string) bool { return seen[name] }) {
			continue
		}
		if len(args) == 0 {
			if operand.Required {
				return nil, nil, fmt.Errorf("missing %s operand", operand.Name)
			}
			continue
		}
		n := 1
		if operand.Repeat {
			n = len(args)
		}
		for _, value := range args[:n] {
			if operand.Type == "world_path" && (value == "" || strings.ContainsRune(value, 0)) {
				return nil, nil, fmt.Errorf("invalid world path %q", value)
			}
		}
		operands[operand.Name], args = args[:n], args[n:]
	}
	if len(args) != 0 {
		return nil, nil, fmt.Errorf("unexpected operand %q", args[0])
	}
	return opts, operands, nil
}

func (d *commandDefinition) argumentError(out io.Writer, err error) int {
	message := d.file + ": " + strings.NewReplacer("\n", "\\n", "\r", "\\r").Replace(err.Error())
	return commandError(out, d.file, &shellRefusal{message, 2}, 2)
}

// An absent command uses its full definition. A present empty set permits
// only operands. All spellings of an option share its definition key.
type commandOptionLimits map[string]map[string]bool

func compileCommandOptionLimits(options map[string][]string) (commandOptionLimits, error) {
	if len(options) == 0 {
		return nil, nil
	}
	limits := make(commandOptionLimits, len(options))
	for _, name := range slices.Sorted(maps.Keys(options)) {
		flags := options[name]
		d := searchCommandDefinitions[name]
		if d == nil || name != d.Command {
			return nil, fmt.Errorf("command_options: %q is not a command definition name", name)
		}
		if flags == nil {
			return nil, fmt.Errorf("command_options: %s must have an array of allowed flags", name)
		}
		allowed := make(map[string]bool, len(flags))
		for _, flag := range flags {
			key, ok := d.flags[flag]
			if !ok {
				return nil, fmt.Errorf("command_options: %s does not declare option %q", d.file, flag)
			}
			allowed[key] = true
		}
		limits[name] = allowed
	}
	return limits, nil
}

func listCommands(w io.Writer) error {
	for _, name := range slices.Sorted(slices.Values(commandNames)) {
		file := "-"
		if d := searchCommandDefinitions[name]; d != nil {
			file = d.file
		}
		if _, err := fmt.Fprintf(w, "%s\t%s\n", name, file); err != nil {
			return err
		}
	}
	return nil
}
