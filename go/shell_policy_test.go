package main

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestShellPolicyBypass(t *testing.T) {
	for _, tc := range []struct {
		name, command, rule, source string
	}{
		{"quoted-command", `'eval' 'touch denied'`, "shell-reentry", ""},
		{"split-command", `e"v"'al' 'touch denied'`, "shell-reentry", ""},
		{"variable-command", `c=rm; "$c" file`, "tainted-effect", "variable"},
		{"computed-check", `c=lean_check; "$c" file`, "tainted-effect", "variable"},
		{"variable-copy", `x=$(cat action); y=$x; sh -c "$y"`, "tainted-shell-code", "variable"},
		{"substitution-as-command", `$(printf rm) file`, "tainted-effect", "substitution"},
		{"substitution-as-code", `sh -c "$(cat action)"`, "tainted-shell-code", "substitution"},
		{"substitution-body", `echo "$(gi't' -c core.hooksPath=hooks status)"`, "git-configuration", ""},
		{"input-variable", `read -r x < action; sh -c "$x"`, "tainted-shell-code", "variable"},
		{"pipeline", `cat action | sh`, "script-source", ""},
		{"pipeline-builtin", `cat action | { read -r x; sh -c "$x"; }`, "tainted-shell-code", "variable"},
		{"xargs-stdin", `cat action | xargs -I{} sh -c '{}'`, "tainted-shell-code", "input stream"},
		{"xargs-append", `printf "'rm file'\n" | xargs sh -c`, "tainted-shell-code", "input stream"},
		{"nested-xargs", `cat action | xargs -I{} xargs sh -c '{}'`, "tainted-shell-code", "input stream"},
		{"xargs-git", `printf 'core.hooksPath=hooks status' | xargs /usr/bin/git -c`, "git-configuration", ""},
		{"find-shell", `find file -exec sh -c 'rm {}' \;`, "tainted-shell-code", "find result"},
		{"find-batch-code", `find file -exec sh -c {} +`, "tainted-shell-code", "find result"},
		{"find-executable", `find /bin/true -exec '{}' \;`, "tainted-executable", "find result"},
		{"find-git", `find file -exec git -c alias.list=fixture list \;`, "git-configuration", ""},
		{"builtin-wrapper", `command git -c core.hooksPath=hooks status`, "command-wrapper", ""},
		{"git-hooks", `"g"it -'c' core.hooksPath=hooks status`, "git-configuration", ""},
		{"git-alias", `git -calias.list=fixture list`, "git-configuration", ""},
		{"git-config-env", `key=core.hooksPath=HOOKS; /bin/git --config-env="$key" status`, "git-configuration", ""},
		{"shell-alias", "shopt -s expand_aliases\nali'as' invoke='touch denied'\ninvoke", "shell-alias", ""},
		{"trap", `trap 'touch denied' EXIT`, "shell-reentry", ""},
		{"negation", `! git -c core.hooksPath=hooks status`, "git-configuration", ""},
		{"conditional-recovery", `git -c core.hooksPath=hooks status || touch recovered`, "git-configuration", ""},
		{"pipeline-status", `git -c core.hooksPath=hooks status | true`, "git-configuration", ""},
		{"xargs-executable-outside-bin", `printf x | xargs ./file`, "executable-path", ""},
		{"find-executable-outside-bin", `find file -exec ./file \;`, "executable-path", ""},
		{"executable-outside-bin", `./file`, "executable-path", ""},
		{"executable-missing-component", `/missing/../bin/true`, "executable-path", ""},
		{"executable-above-root", `/../usr/bin/true`, "world-path", ""},
		{"xargs-above-root", `printf x | xargs /../../../usr/bin/true`, "world-path", ""},
		{"find-above-root", `find file -exec /../bin/true \;`, "world-path", ""},
		{"variable-path", `p=/../../../tmp/denied; touch "$p"`, "world-path", ""},
		{"redirect-path", `echo x > /../../../tmp/denied`, "world-path", ""},
		{"search-path", `rg keep ../../../bin/true`, "world-path", ""},
		{"cwd-rollback", `cd sub; git -c core.hooksPath=hooks status`, "git-configuration", ""},
		{"cd-path", `cd ../../../tmp`, "world-path", ""},
		{"cd-oldpwd-path", `OLDPWD=/../tmp; cd -`, "world-path", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sh := shellFixture(map[string]string{"file": "keep\n", "action": "rm file\n"}, "policy")
			dispatchedChecks := 0
			sh.leanCheck = func(context.Context, string, string) (string, bool) {
				dispatchedChecks++
				return "", true
			}
			if _, _, err := sh.Run(t.Context(), "mkdir sub; echo original > overlay"); err != nil {
				t.Fatal(err)
			}
			before := sh.fs.Delta()
			overlay, entries := sh.fs.overlay, sh.fs.overEntries
			size, clock, seed, cwd := sh.fs.overSize, sh.fs.clock, sh.randomSeed, sh.cwd

			command := "echo changed > overlay; touch prior; " + tc.command
			stdout, stderr, err := sh.Run(t.Context(), command)
			reason := "policy [" + tc.rule + "]"
			if shellExitStatus(err) == 0 || stdout != "" || !strings.Contains(stderr, reason) ||
				!strings.Contains(stderr, tc.source) || strings.Count(stderr, "\n") != 1 {
				t.Fatalf("wanted %s (%s), got exit %d, stdout %q, stderr %q", reason, tc.source, shellExitStatus(err), stdout, stderr)
			}
			if !reflect.DeepEqual(before, sh.fs.Delta()) || sh.fs.overlay != overlay || sh.fs.overEntries != entries || sh.fs.overSize != size || sh.fs.clock != clock ||
				sh.cwd != cwd || sh.randomSeed != seed || dispatchedChecks != 0 {
				t.Fatal("refusal changed the virtual world or dispatched a proof check")
			}
			t.Logf("exit %d %s", shellExitStatus(err), strings.TrimSpace(stderr))
		})
	}
	if t.Failed() {
		return
	}
	t.Log("0 bypasses")
}

func TestShellPolicyAllowsOrdinaryData(t *testing.T) {
	sh := shellFixture(map[string]string{"file": "keep\n", "action": "rm file\n"}, "policy")
	for _, tc := range []struct{ command, want string }{
		{`c=rg; "$c" -F keep file`, "file:1:keep\n"},
		{`c=grep; $c --line-number keep file`, "1:keep\n"},
		{`printf 'file\n' | xargs -I{} cat '{}'`, "keep\n"},
		{`find file -exec cat {} +`, "keep\n"},
		{`find file -exec sh -c 'cat file' \;`, "keep\n"},
		{`cmd=sh; "$cmd" -c 'echo ok'`, "ok\n"},
		{`printf '%s\n' "$(cat action)"`, "rm file\n"},
		{`printf beta | tee /dev/../dev/null`, "beta"},
		{`/usr/bin/fgrep keep file`, "keep\n"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			out, stderr, err := sh.Run(t.Context(), tc.command)
			if err != nil || stderr != "" || out != tc.want {
				t.Fatalf("got stdout %q, stderr %q, error %v, want %q", out, stderr, err, tc.want)
			}
		})
	}
}

func TestShellPolicyXargsChildStatus(t *testing.T) {
	sh := shellFixture(nil, "policy")
	for _, status := range []int{126, 127} {
		command := fmt.Sprintf(`printf 'a
b
' | xargs -I '{}' sh -c 'echo checked; exit %d'`, status)
		out, stderr, err := sh.Run(t.Context(), command)
		if shellExitStatus(err) != 123 || out != "checked\nchecked\n" || stderr != "" {
			t.Errorf("child exit %d: got exit %d, stdout %q, stderr %q", status, shellExitStatus(err), out, stderr)
		}
	}
}

func TestShellCommandDefinitions(t *testing.T) {
	grep, rg := searchCommandDefinitions["grep"], searchCommandDefinitions["rg"]
	if grep == nil || rg == nil || searchCommandDefinitions["egrep"] != grep || searchCommandDefinitions["fgrep"] != grep {
		t.Fatal("embedded search definitions did not register both commands and grep aliases")
	}
	for _, tc := range []struct {
		def  *commandDefinition
		flag string
		key  string
	}{
		{grep, "--silent", "q"}, {grep, "--dereference-recursive", "r"},
		{grep, "--context", "C"}, {rg, "--include", "--include"},
	} {
		if got := tc.def.options.long[tc.flag]; got != tc.key {
			t.Errorf("%s %s compiled to %q, want %q", tc.def.Command, tc.flag, got, tc.key)
		}
	}
	if rg.flags["--hidden"] != "hidden" {
		t.Fatal("rg definition does not register --hidden")
	}
}
