package main

import (
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// Only classify outputs attributable to one file or one Lean check. A shell
// script that also emits other results must keep its combined output.
func shellContextResult(dir, command string, succeeded, leanChecked bool) contextToolResult {
	if !succeeded && !leanChecked {
		return contextToolResult{}
	}
	tree, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil || len(tree.Stmts) != 1 {
		return contextToolResult{}
	}
	return statementContextResult(dir, tree.Stmts[0], succeeded, leanChecked)
}

func statementContextResult(dir string, stmt *syntax.Stmt, succeeded, leanChecked bool) contextToolResult {
	if !plainContextStmt(stmt) {
		return contextToolResult{}
	}
	if bin, ok := stmt.Cmd.(*syntax.BinaryCmd); ok {
		switch bin.Op {
		case syntax.AndStmt:
			args := contextCommandArgs(bin.X)
			if len(args) == 2 && args[0] == "cd" && args[1] != "" && !strings.HasPrefix(args[1], "-") {
				return statementContextResult(resolve(dir, args[1]), bin.Y, succeeded, leanChecked)
			}
		case syntax.Pipe:
			if succeeded && contextStdinFilter(contextCommandArgs(bin.Y)) {
				return statementContextResult(dir, bin.X, true, false)
			}
		}
		return contextToolResult{}
	}
	args := contextCommandArgs(stmt)
	if len(args) == 0 {
		return contextToolResult{}
	}
	if leanChecked && args[0] == "lean_check" && (len(args) == 1 || len(args) == 2 && !strings.HasPrefix(args[1], "-")) {
		return contextToolResult{lean: true}
	}
	file, _ := contextFileOperand(args)
	if !succeeded || file == "" || file == "-" || resolve(dir, file) == "/dev/null" {
		return contextToolResult{}
	}
	return contextToolResult{path: resolve(dir, file)}
}

func plainContextStmt(stmt *syntax.Stmt) bool {
	return !stmt.Negated && !stmt.Background && !stmt.Coprocess && !stmt.Disown && len(stmt.Redirs) == 0
}

func contextCommandArgs(stmt *syntax.Stmt) []string {
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || !plainContextStmt(stmt) || len(call.Assigns) > 0 {
		return nil
	}
	args := make([]string, 0, len(call.Args))
	for _, word := range call.Args {
		for _, part := range word.Parts {
			switch p := part.(type) {
			case *syntax.Lit:
				if strings.ContainsAny(p.Value, "*?[]{}~") {
					return nil
				}
			case *syntax.SglQuoted:
				if p.Dollar {
					return nil
				}
			case *syntax.DblQuoted:
				if p.Dollar {
					return nil
				}
				for _, part := range p.Parts {
					if _, ok := part.(*syntax.Lit); !ok {
						return nil
					}
				}
			default:
				return nil
			}
		}
		arg, err := expand.Literal(nil, word)
		if err != nil {
			return nil
		}
		args = append(args, arg)
	}
	return args
}

func contextStdinFilter(args []string) bool {
	file, ok := contextFileOperand(args)
	return ok && (file == "" || file == "-")
}

// The bool distinguishes supported commands with implicit stdin from unknown
// commands and invocations that can combine more than one input.
func contextFileOperand(args []string) (string, bool) {
	if len(args) == 0 {
		return "", false
	}
	name, args := args[0], args[1:]
	var opts []commandOption
	var files []string
	var err error
	switch name {
	case "cat":
		_, files, err = fileOptions[name].parse(args)
	case "head", "tail":
		_, files, err = lineOptions[name].parse(normalizeLineArgs(name, args))
	case "sed":
		opts, files, err = sedOptions.parse(args)
		if err == nil && !hasOption(opts, "e") && len(files) != 0 {
			files = files[1:]
		}
		if hasOption(opts, "i") && (len(files) != 1 || files[0] == "-") {
			return "", false
		}
	default:
		return "", false
	}
	if err != nil || len(files) > 1 {
		return "", false
	}
	if len(files) == 0 {
		return "", true
	}
	return files[0], true
}
