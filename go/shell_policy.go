package main

import (
	"context"
	_ "embed"
	"fmt"
	"slices"
	"strings"
	"sync"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

//go:embed shell-policy.v1.json
var shellPolicyJSON []byte

type shellRule struct {
	ID       string   `json:"id"`
	Commands []string `json:"commands"`
	When     string   `json:"when"`
	Prefixes []string `json:"prefixes"`
	Message  string   `json:"message"`
}

type shellPolicySpec struct {
	Version int         `json:"version"`
	Rules   []shellRule `json:"rules"`
}

func (policy shellPolicySpec) validate() error {
	if policy.Version != 1 || policy.Rules == nil {
		return fmt.Errorf("command policy requires version 1 and a rules array")
	}
	seen := make(map[string]bool)
	for _, rule := range policy.Rules {
		if !commandNameSyntax.MatchString(rule.ID) || seen[rule.ID] || rule.Message == "" {
			return fmt.Errorf("invalid or duplicate shell policy rule %q", rule.ID)
		}
		seen[rule.ID] = true
		switch rule.When {
		case "always", "generated_command", "expanded_command", "expanded_arguments":
			if len(rule.Prefixes) == 0 {
				continue
			}
		case "argument_prefix":
			if len(rule.Prefixes) != 0 && !slices.Contains(rule.Prefixes, "") {
				continue
			}
		}
		return fmt.Errorf("invalid condition on shell policy rule %q", rule.ID)
	}
	return nil
}

var shellRules = func() []shellRule {
	var policy shellPolicySpec
	if err := strictJSON(shellPolicyJSON, &policy); err != nil {
		panic(err)
	}
	if err := policy.validate(); err != nil {
		panic(err)
	}
	return policy.Rules
}()

type shellTaint uint8

const (
	variableTaint shellTaint = 1 << iota
	substitutionTaint
	expansionTaint
	streamTaint
	traversalTaint
)

func (t shellTaint) String() string {
	var sources []string
	for _, source := range []struct {
		flag shellTaint
		name string
	}{
		{variableTaint, "variable"}, {substitutionTaint, "substitution"},
		{expansionTaint, "expansion"}, {streamTaint, "input stream"},
		{traversalTaint, "find result"},
	} {
		if t&source.flag != 0 {
			sources = append(sources, source.name)
		}
	}
	return strings.Join(sources, ", ")
}

type shellWord struct {
	literal string
	taint   shellTaint
}

func analyzeShellWord(word *syntax.Word) shellWord {
	var result shellWord
	var inspect func(syntax.WordPart, bool)
	inspect = func(part syntax.WordPart, quoted bool) {
		switch p := part.(type) {
		case *syntax.SglQuoted:
		case *syntax.DblQuoted:
			for _, child := range p.Parts {
				inspect(child, true)
			}
		case *syntax.Lit:
			if !quoted && strings.ContainsAny(p.Value, "~*?[{") {
				result.taint |= expansionTaint
			}
		case *syntax.ParamExp:
			result.taint |= variableTaint
		case *syntax.CmdSubst:
			result.taint |= substitutionTaint
		default:
			result.taint |= expansionTaint
		}
	}
	for _, part := range word.Parts {
		inspect(part, false)
	}
	if result.taint == 0 {
		value, err := expand.Literal(nil, word)
		if err != nil {
			result.taint = expansionTaint
		} else {
			result.literal = value
		}
	}
	return result
}

type shellProgram map[uint][]shellWord

func analyzeShell(tree *syntax.File) (shellProgram, *shellRefusal) {
	program := make(shellProgram)
	var refused *shellRefusal
	syntax.Walk(tree, func(node syntax.Node) bool {
		var construct string
		switch n := node.(type) {
		case *syntax.ProcSubst:
			construct = "process substitution"
		case *syntax.TimeClause:
			construct = "time"
		case *syntax.WhileClause, *syntax.ForClause, *syntax.FuncDecl:
			construct = "loops and functions"
		case *syntax.Stmt:
			if n.Background || n.Coprocess || n.Disown {
				construct = "background jobs"
			}
		case *syntax.CallExpr:
			if len(n.Args) != 0 {
				words := make([]shellWord, len(n.Args))
				for i, word := range n.Args {
					words[i] = analyzeShellWord(word)
				}
				program[n.Args[0].Pos().Offset()] = words
			}
		}
		if construct != "" && refused == nil {
			refused = policyRefusal("shell-construct", 1, "unsupported construct: "+construct+" unavailable")
		}
		return refused == nil
	})
	return program, refused
}

// Expanded words can disappear or yield multiple argv elements. Only literal
// fields provably anchored to either end keep their literal provenance.
func (p shellProgram) origins(pos syntax.Pos, argv []string) []shellTaint {
	words := p[pos.Offset()]
	origins := make([]shellTaint, len(argv))
	first, last := 0, len(argv)
	for first < last && len(words) != 0 && words[0].taint == 0 && words[0].literal == argv[first] {
		first++
		words = words[1:]
	}
	for first < last && len(words) != 0 && words[len(words)-1].taint == 0 && words[len(words)-1].literal == argv[last-1] {
		last--
		words = words[:len(words)-1]
	}
	var taint shellTaint
	for _, word := range words {
		taint |= word.taint
	}
	if taint == 0 {
		taint = expansionTaint // No literal AST word can vouch for this field.
	}
	for i := first; i < last; i++ {
		origins[i] = taint
	}
	return origins
}

func policyRefusal(id string, status int, message string) *shellRefusal {
	return &shellRefusal{fmt.Sprintf("policy [%s]: %s", id, message), status}
}

type sudoRulesKey struct{}

func checkShellPolicy(ctx context.Context, name string, args []string, origins []shellTaint) *shellRefusal {
	var command, arguments shellTaint
	if len(origins) != 0 {
		command = origins[0]
		for _, label := range origins[1:] {
			arguments |= label
		}
	}
	sudoRules, _ := ctx.Value(sudoRulesKey{}).([]shellRule)
	rules := shellRules
	if len(sudoRules) > 0 {
		rules = slices.Concat(shellRules, sudoRules)
	}
	for _, rule := range rules {
		if len(rule.Commands) != 0 && !slices.Contains(rule.Commands, name) {
			continue
		}
		var matches bool
		var source shellTaint
		switch rule.When {
		case "always":
			matches = true
		case "argument_prefix":
			matches = slices.ContainsFunc(args, func(arg string) bool {
				return slices.ContainsFunc(rule.Prefixes, func(prefix string) bool { return strings.HasPrefix(arg, prefix) })
			})
		case "generated_command":
			source = command & traversalTaint
		case "expanded_command":
			source = command
		case "expanded_arguments":
			source = arguments
		}
		if source != 0 {
			return policyRefusal(rule.ID, 2, fmt.Sprintf("%s: %s (%s)", name, rule.Message, source))
		}
		if matches {
			return policyRefusal(rule.ID, 2, name+": "+rule.Message)
		}
	}
	return nil
}

type shellPolicyRunKey struct{}
type shellOriginsKey struct{}

// A single first refusal survives pipeline status, negation, and utility
// exit-code translation. Every nested interpreter shares the same decision.
type shellPolicyRun struct {
	mu      sync.Mutex
	refusal *shellRefusal
}

func (p *shellPolicyRun) result(refusal *shellRefusal) *shellRefusal {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.refusal == nil {
		p.refusal = refusal
	}
	return p.refusal
}

func shellOrigins(ctx context.Context, length int) []shellTaint {
	if origins, _ := ctx.Value(shellOriginsKey{}).([]shellTaint); len(origins) == length {
		return origins
	}
	return make([]shellTaint, length)
}

func appendShellOrigins(origins []shellTaint, count int, source shellTaint) []shellTaint {
	labels := make([]shellTaint, len(origins)+count)
	copy(labels, origins)
	for i := len(origins); i < len(labels); i++ {
		labels[i] = source
	}
	return labels
}

func shellPathEscape(dir, operand string) *shellRefusal {
	depth := 0
	if !strings.HasPrefix(operand, "/") && dir != "/" {
		depth = strings.Count(dir, "/")
	}
	for part := range strings.SplitSeq(operand, "/") {
		switch part {
		case "", ".":
		case "..":
			if depth == 0 {
				return policyRefusal("world-path", 2, fmt.Sprintf("unsupported path above virtual root: %q", operand))
			}
			depth--
		default:
			depth++
		}
	}
	return nil
}

func checkShellPaths(dir string, paths []string) *shellRefusal {
	for _, operand := range paths {
		if refused := shellPathEscape(dir, operand); refused != nil {
			return refused
		}
	}
	return nil
}
