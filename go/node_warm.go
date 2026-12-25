package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type warmLeanProcess interface {
	check(context.Context, string, bool) (warmLeanReply, error)
	stop()
}

type warmLeanReply struct {
	ID     string `json:"id"`
	Output string `json:"output"`
	Code   int    `json:"code"`
	RSSKiB int64  `json:"rssKiB"`
}

type warmLeanSlot struct {
	start     func() (warmLeanProcess, error)
	process   warmLeanProcess
	key       string
	rssKiB    int64
	maxRSSKiB int64
}

// Commands that can install elaborators or run arbitrary code use fresh CLI
// invocations. Plain axiom declarations can be checked in the warm environment.
var coldLeanPrefix = regexp.MustCompile(`#|\b(?:prelude|initialize|builtin_initialize|unsafe|implemented_by|extern|macro|macro_rules|elab|elab_rules|syntax|notation|run_cmd|run_tac|run_elab|run_meta|cmdlineSnapshots|eval_pp)\b|\b(?:IO|System)\s*\.`)

var warmLeanModule = regexp.MustCompile(`^\s*module(?:\s+|$)`)

const warmLeanNamePart = `(?:«[^»]*»|[\pL\x{2100}-\x{214f}_][\pL\pM\pN\x{2100}-\x{214f}_'!?]*)`

var warmLeanImport = regexp.MustCompile(`^\s*(?:(public)\s+)?(?:(meta)\s+)?(import)\s+(?:(all)\s+)?(` +
	warmLeanNamePart + `(?:\.` + warmLeanNamePart + `)*)`)

// warmLeanHeader uses the masked prefix so comments do not affect the key.
// Preserve the module mode, import modifiers and order. Lean still parses the
// full source and decides which snapshots it can reuse.
func warmLeanHeader(prefix string) (string, bool) {
	code, err := maskLean(prefix)
	if err != nil || coldLeanPrefix.MatchString(code) {
		return "", false
	}
	var header strings.Builder
	if module := warmLeanModule.FindString(code); module != "" {
		header.WriteString("module\n")
		code = code[len(module):]
	}
	for {
		match := warmLeanImport.FindStringSubmatch(code)
		if match == nil {
			break
		}
		for _, field := range match[1:] {
			if field != "" {
				header.WriteString(field)
				header.WriteByte(0)
			}
		}
		code = code[len(match[0]):]
	}
	return header.String(), true
}

func (s *warmLeanSlot) use(key string) {
	if key != s.key {
		s.stop()
		s.key = key
	}
}

func (s *warmLeanSlot) stop() {
	if s.process != nil {
		s.process.stop()
		s.process = nil
	}
}

func (s *warmLeanSlot) run(ctx context.Context, _, file string) (string, string, int, error) {
	if err := ctx.Err(); err != nil {
		return "", "", -1, err
	}
	text, err := os.ReadFile(file)
	if err != nil {
		return "", "", -1, err
	}
	if s.process == nil {
		process, err := s.start()
		if err != nil {
			return "", "", -1, err
		}
		s.process = process
	}
	reply, err := s.process.check(ctx, string(text), filepath.Base(file) == "Axioms.lean")
	if err != nil {
		return "", "", -1, err
	}
	s.rssKiB = max(s.rssKiB, reply.RSSKiB)
	return reply.Output, "", reply.Code, nil
}
