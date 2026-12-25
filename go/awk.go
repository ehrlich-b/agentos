package main

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
)

var awkField = regexp.MustCompile(`\$([0-9]+)`)
var awkRule = regexp.MustCompile(`(?s)^\s*(.*?)\s*\{\s*print(?:\s+(.*?))?\s*\}\s*$`)

func awkValue(expr string, fields []string, line string, nr int) (string, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" || expr == "$0" {
		return line, nil
	}
	expr = awkField.ReplaceAllString(expr, "field$1")
	tree, e := parser.ParseExpr(expr)
	if e != nil {
		return "", e
	}
	var eval func(ast.Expr) (any, error)
	eval = func(x ast.Expr) (any, error) {
		switch v := x.(type) {
		case *ast.ParenExpr:
			return eval(v.X)
		case *ast.BasicLit:
			if v.Kind == token.STRING {
				return strconv.Unquote(v.Value)
			}
			if v.Kind == token.INT || v.Kind == token.FLOAT {
				return strconv.ParseFloat(v.Value, 64)
			}
		case *ast.Ident:
			if v.Name == "NR" {
				return float64(nr), nil
			}
			if v.Name == "NF" {
				return float64(len(fields)), nil
			}
			if strings.HasPrefix(v.Name, "field") {
				n, e := strconv.Atoi(strings.TrimPrefix(v.Name, "field"))
				if e == nil {
					if n == 0 {
						return line, nil
					}
					if n > 0 && n <= len(fields) {
						return fields[n-1], nil
					}
					return "", nil
				}
			}
		case *ast.BinaryExpr:
			a, e := eval(v.X)
			if e != nil {
				return nil, e
			}
			b, e := eval(v.Y)
			if e != nil {
				return nil, e
			}
			af, _ := strconv.ParseFloat(fmt.Sprint(a), 64)
			bf, _ := strconv.ParseFloat(fmt.Sprint(b), 64)
			switch v.Op {
			case token.ADD:
				return af + bf, nil
			case token.SUB:
				return af - bf, nil
			case token.MUL:
				return af * bf, nil
			case token.QUO:
				if bf == 0 {
					return nil, fmt.Errorf("division by zero")
				}
				return af / bf, nil
			case token.EQL:
				return fmt.Sprint(a) == fmt.Sprint(b), nil
			case token.NEQ:
				return fmt.Sprint(a) != fmt.Sprint(b), nil
			case token.LSS:
				return af < bf, nil
			case token.GTR:
				return af > bf, nil
			case token.LEQ:
				return af <= bf, nil
			case token.GEQ:
				return af >= bf, nil
			}
		case *ast.UnaryExpr:
			a, e := eval(v.X)
			if e != nil {
				return nil, e
			}
			f, _ := strconv.ParseFloat(fmt.Sprint(a), 64)
			if v.Op == token.SUB {
				return -f, nil
			}
			if v.Op == token.ADD {
				return f, nil
			}
		}
		return nil, fmt.Errorf("unsupported expression")
	}
	v, e := eval(tree)
	if e != nil {
		return "", e
	}
	return fmt.Sprint(v), nil
}

var awkOptions = commandOptions{values: "F", long: map[string]string{"--field-separator": "F"}}

func (s *Shell) awkCommand(args []string, in io.Reader, out, errout io.Writer, dir string) int {
	fail := func(e any) int { return commandError(errout, "awk", unsupportedf("or invalid program: %v", e), 1) }
	options, args, err := awkOptions.parse(args)
	if err != nil {
		return commandError(errout, "awk", err, 1)
	}
	sep := ""
	for _, option := range options {
		sep = option.value
		if len(sep) != 1 || strings.ContainsAny(sep, "\\") {
			return commandError(errout, "awk", unsupportedf("field separator %q", sep), 1)
		}
		if sep == " " {
			sep = ""
		}
	}
	if len(args) == 0 {
		return fail("missing program")
	}
	program := strings.TrimSpace(args[0])
	args = args[1:]
	if refused := checkShellPaths(dir, args); refused != nil {
		return commandError(errout, "awk", refused, refused.status)
	}
	match := awkRule.FindStringSubmatch(program)
	if match == nil {
		return fail(program)
	}
	pattern, printExpr := strings.TrimSpace(match[1]), strings.TrimSpace(match[2])
	isEnd := pattern == "END"
	if isEnd {
		pattern = ""
	}
	var pat *regexp.Regexp
	if strings.HasPrefix(pattern, "/") && strings.HasSuffix(pattern, "/") && len(pattern) >= 2 {
		var e error
		pat, e = regexp.Compile(pattern[1 : len(pattern)-1])
		if e != nil {
			return fail(e)
		}
		pattern = ""
	}
	nr := 0
	var fields []string
	var line string
	printLine := func() error {
		parts := []string{printExpr}
		if printExpr != "" {
			parts = strings.Split(printExpr, ",")
		}
		var vals []string
		for _, p := range parts {
			v, e := awkValue(p, fields, line, nr)
			if e != nil {
				return e
			}
			vals = append(vals, v)
		}
		fmt.Fprintln(out, strings.Join(vals, " "))
		return nil
	}
	if pattern == "BEGIN" {
		if e := printLine(); e != nil {
			return fail(e)
		}
		return 0
	}
	var readers []io.Reader
	if len(args) == 0 {
		readers = append(readers, in)
	} else {
		for _, p := range args {
			v, ok := s.fs.Read(resolve(dir, p))
			if !ok {
				fmt.Fprintf(errout, "awk: %s: No such file\n", path.Clean(p))
				return 1
			}
			readers = append(readers, strings.NewReader(v))
		}
	}
	for _, reader := range readers {
		sc := bufio.NewScanner(reader)
		sc.Buffer(make([]byte, 4096), 64<<20)
		for sc.Scan() {
			line = sc.Text()
			nr++
			if sep == "" {
				fields = strings.Fields(line)
			} else {
				fields = strings.Split(line, sep)
			}
			if isEnd {
				continue
			}
			if pat != nil && !pat.MatchString(line) {
				continue
			}
			if pattern != "" {
				v, e := awkValue(pattern, fields, line, nr)
				if e != nil {
					return fail(e)
				}
				if v == "false" || v == "0" || v == "" {
					continue
				}
			}
			if e := printLine(); e != nil {
				return fail(e)
			}
		}
		if e := sc.Err(); e != nil {
			return fail(e)
		}
	}
	if isEnd {
		if e := printLine(); e != nil {
			return fail(e)
		}
	}
	return 0
}
