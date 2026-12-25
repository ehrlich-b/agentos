package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"mvdan.cc/sh/v3/syntax"
)

type shellProbe struct {
	Files map[string]string
	Cases []struct {
		Command   string
		Directory string
		Output    string
		Status    int
	}
}

func readShellFixture(t *testing.T, filename string, target any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata/shell-gnu", filename))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatal(err)
	}
}

func shellFixture(files map[string]string, directory string) *Shell {
	cwd := "/work/" + directory
	w := &World{cwd: cwd, files: make(map[string]string), modTimes: make(map[string]time.Time)}
	for name, text := range files {
		p := path.Join(cwd, name)
		w.files[p], w.modTimes[p] = text, epoch
	}
	w.addSystemFiles()
	w.index()
	return NewShell(NewFS(w))
}

func TestShellGNUConformance(t *testing.T) {
	var probe shellProbe
	readShellFixture(t, "probe.json", &probe)
	if len(probe.Cases) != 94 {
		t.Fatalf("got %d probe commands, want 94", len(probe.Cases))
	}
	var exact, whitespaceOnly, honestRefusal, silentWrong int
	for i, entry := range probe.Cases {
		t.Run(fmt.Sprintf("%02d", i), func(t *testing.T) {
			directory := entry.Directory
			if directory == "" {
				directory = "fx"
			}
			sh := shellFixture(probe.Files, directory)
			stdout, stderr, err := sh.Run(t.Context(), entry.Command)
			output, status := stdout+stderr, shellExitStatus(err)
			switch {
			case status == entry.Status && output == entry.Output:
				exact++
				t.Logf("exact: %s", entry.Command)
			case status == entry.Status && slices.Equal(strings.Fields(output), strings.Fields(entry.Output)):
				whitespaceOnly++
				t.Logf("whitespace-only: %s", entry.Command)
			case status != 0:
				honestRefusal++
				t.Logf("honest-refusal: %s: exit %d, stderr %q", entry.Command, status, stderr)
			default:
				silentWrong++
				t.Errorf("%s: got exit %d stdout %q stderr %q, GNU exit %d output %q",
					entry.Command, status, stdout, stderr, entry.Status, entry.Output)
			}
		})
	}
	t.Logf("exact=%d whitespace-only=%d honest-refusal=%d silent-wrong=%d", exact, whitespaceOnly, honestRefusal, silentWrong)
}

func TestShellCLIStreamsAndExitStatus(t *testing.T) {
	if os.Getenv("AGENTOS_TEST_SHELL_CLI") == "1" {
		os.Args = append([]string{"agentos", "shell"}, os.Args[3:]...)
		main()
		os.Exit(0)
	}
	input := t.TempDir()
	// Images import UTF-8 text, so exercise high bytes through a multibyte rune.
	for name, data := range map[string]string{
		"control":   "col\tend\r\n\n\n\x01\x7fé\nlast",
		"table.csv": gnuTextFiles["table.csv"],
		"nums":      gnuTextFiles["nums"],
	} {
		if err := os.WriteFile(filepath.Join(input, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	image := filepath.Join(t.TempDir(), "fixture.tar.gz")
	if err := buildImage(image, []string{"fixture=" + input}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		command string
		stdout  string
		stderr  string
		status  int
	}{
		{"printf OUT; printf ERR >&2; exit 7", "OUT", "ERR", 7},
		{"sh -c 'printf nested >&2; exit 42'", "", "nested", 42},
		{"cat /dev/null", "", "", 0},
		{"cd fixture && cat -A control", "col^Iend^M$\n$\n$\n^A^?M-CM-)$\nlast", "", 0},
		{"cd fixture && sort -t, -k2 -n table.csv", "name,score\nbob,72\ncy,85\nada,90\n", "", 0},
		{"cd fixture && sort -n nums", "1\n1\n2\n3\n4\n5\n6\n9\n", "", 0},
		{"printf x | sort --parallel=2 | cat", "", "sort: unsupported option --parallel=2\n", 1},
		{"nonexistent", "", "bash: unsupported \"nonexistent\": command not found\n", 127},
		{"git status", "", "fatal: not a git repository (or any of the parent directories): .git\n", 128},
	} {
		t.Run(tc.command, func(t *testing.T) {
			program := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestShellCLIStreamsAndExitStatus$", "--",
				"--image", image, tc.command)
			program.Env = append(os.Environ(), "AGENTOS_TEST_SHELL_CLI=1")
			var stdout, stderr bytes.Buffer
			program.Stdout, program.Stderr = &stdout, &stderr
			err := program.Run()
			status := 0
			if err != nil {
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Fatal(err)
				}
				status = exit.ExitCode()
			}
			if stdout.String() != tc.stdout || stderr.String() != tc.stderr || status != tc.status {
				t.Errorf("stdout %q stderr %q exit %d, want %q %q %d",
					stdout.String(), stderr.String(), status, tc.stdout, tc.stderr, tc.status)
			}
		})
	}
}

func TestShellUnsupportedIsAtomic(t *testing.T) {
	sh := shellFixture(map[string]string{"file": "keep\n"}, "fixture")
	if _, _, err := sh.Run(t.Context(), "mkdir dir; echo overlay > overlay"); err != nil {
		t.Fatal(err)
	}
	before := sh.fs.Delta()
	beforeClock := sh.fs.clock
	beforeInfo, err := sh.fs.Stat("/work/fixture/overlay")
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{
		"rm file -v > overlay", "mkdir new -v", "touch new -t 20260101",
		"cp file copy -p", "mv file moved -v", "echo x | tee new --output-error",
		"sed -i.bak 's/keep/lose/' file", "sed -i -e 's/keep/lose/' -e w file",
		"printf y | sort --buffer-size=1 | cat > new",
		"echo changed > overlay; cd dir; bash -c 'printf y | sort --parallel=2 2>diagnostic | cat > new'",
		"echo changed > overlay; sort -k2M file > new",
		"echo changed > overlay; cd dir; bash -c 'echo changed > new; rm -v ../file'",
		"! rm --interactive=never file", "rm -v file || touch unexpected",
		"echo changed > overlay; printf '%05.1f' 1", "find . -delete | cat > new",
	} {
		t.Run(command, func(t *testing.T) {
			stdout, stderr, err := sh.Run(t.Context(), command)
			var refusal *shellRefusal
			if !errors.As(err, &refusal) || stdout != "" || !strings.Contains(stderr, "unsupported") || stderr != refusal.message+"\n" {
				t.Fatalf("expected one refusal, got stdout %q stderr %q exit %d", stdout, stderr, shellExitStatus(err))
			}
			if !reflect.DeepEqual(sh.fs.Delta(), before) || sh.cwd != "/work/fixture" || sh.fs.clock != beforeClock {
				t.Fatalf("refusal changed virtual state: cwd=%s clock=%v delta=%v", sh.cwd, sh.fs.clock, sh.fs.Changed())
			}
			info, err := sh.fs.Stat("/work/fixture/overlay")
			if err != nil || info.ModTime() != beforeInfo.ModTime() {
				t.Fatalf("refusal changed overlay metadata: %v, %v", info, err)
			}
		})
	}
}

func TestShellOptionSweep(t *testing.T) {
	var documented map[string][]string
	readShellFixture(t, "long-options.json", &documented)
	specs := map[string]commandOptions{}
	maps.Copy(specs, basicOptions)
	maps.Copy(specs, fileOptions)
	maps.Copy(specs, lineOptions)
	maps.Copy(specs, textOptions)
	maps.Copy(specs, map[string]commandOptions{
		"awk": awkOptions, "bash": nestedShellOptions, "sh": nestedShellOptions,
		"grep": grepOptions, "egrep": grepOptions, "fgrep": grepOptions,
		"rg": rgOptions, "sed": sedOptions, "xargs": xargsOptions, "diff": diffOptions,
	})
	sh := shellFixture(map[string]string{"file": "beta\nbeta\n"}, "fixture")
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	checked, supported := 0, 0
	names := append(slices.Clone(commandNames), "pwd", "type", "hash", "printf")
	for _, name := range names {
		spec := specs[name]
		flags := make(map[string]bool)
		for _, letter := range letters {
			flag := "-" + string(letter)
			_, findPredicate := findOptions[flag]
			flags[flag] = strings.ContainsRune(spec.flags+spec.values+spec.attachedValues, letter) ||
				name == "find" && findPredicate
		}
		for _, flag := range documented[name] {
			_, flags[flag] = spec.long[flag]
		}
		for flag := range spec.long {
			flags[flag] = true
		}
		for _, flag := range slices.Sorted(maps.Keys(flags)) {
			if flags[flag] {
				supported++
				args := supportedFlagCommand(name, flag, spec)
				sample := shellFixture(map[string]string{"file": "beta\nbeta\n"}, "fixture")
				stdout, stderr, err := sample.Run(t.Context(), args)
				if strings.Contains(stderr, "unsupported") || shellExitStatus(err) > 1 && !strings.Contains(stderr, "conflicting matchers specified") {
					t.Errorf("%s: documented as supported, got stdout %q stderr %q exit %d", args, stdout, stderr, shellExitStatus(err))
				}
				continue
			}
			quoted, err := syntax.Quote(flag, syntax.LangBash)
			if err != nil {
				t.Fatal(err)
			}
			command := name + " " + quoted + " file"
			if name == "git" {
				command = "git status " + quoted
			}
			redirect := fmt.Sprintf("newly-created-%d", checked)
			stdout, stderr, err := sh.Run(t.Context(), command+" > "+redirect)
			var refusal *shellRefusal
			if !errors.As(err, &refusal) || stdout != "" || !strings.Contains(stderr, "unsupported") ||
				stderr != refusal.message+"\n" || sh.fs.Exists(path.Join(sh.cwd, redirect)) {
				t.Errorf("%s: stdout %q stderr %q exit %d delta %v",
					command, stdout, stderr, shellExitStatus(err), sh.fs.Changed())
			}
			checked++
		}
	}
	t.Logf("checked %d rejected flags across %d commands and exercised %d accepted spellings", checked, len(names), supported)
}

// Supply valid operands for each accepted spelling. Effect tests use inputs
// chosen to distinguish an option from the command's default behavior.
func supportedFlagCommand(name, flag string, spec commandOptions) string {
	key := strings.TrimPrefix(flag, "-")
	if long, ok := spec.long[flag]; ok {
		key = long
	}
	value, tail := "", "file"
	switch name {
	case "bash", "sh":
		value, tail = "'printf ok'", ""
	case "awk":
		value, tail = ",", "'{print $1}' file"
	case "date":
		tail = "+%Y"
	case "uname", "pwd":
		tail = ""
	case "head", "tail":
		if strings.Contains(spec.values, key) {
			value = "1"
		}
	case "sort":
		switch key {
		case "k":
			value = "1"
		case "t":
			value = ","
		}
	case "basename":
		if key == "s" {
			value = ".txt"
		}
	case "cut":
		switch key {
		case "d":
			value, tail = ",", "-f1 file"
		case "s":
			tail = "-f1 file"
		default:
			value = "1"
		}
	case "find":
		return "find . -type f " + flag + " -print"
	case "grep", "egrep", "fgrep", "rg":
		tail = "beta file"
		switch key {
		case "e":
			value, tail = "beta", "file"
		case "m", "A", "B", "C":
			value = "1"
		case "g", "--include", "--exclude":
			value = "'file*'"
		case "--files":
			tail = "file"

		}
	case "diff":
		tail = "file file"
	case "nl":
		value = "a"
	case "sed":
		if key == "e" {
			value = "'p'"
		} else {
			tail = "'s/beta/alpha/' file"
		}
	case "tr":
		tail = "b < file"
	case "xargs":
		tail = "echo < file"
		if key == "n" {
			value = "1"
		} else if key == "I" {
			value, tail = "'{}'", "echo '{}' < file"
			if flag == "--replace" {
				return "xargs --replace={} echo '{}' < file"
			}
		}
	case "mkdir":
		tail = "dir/sub"
	}
	return strings.Join([]string{name, flag, value, tail}, " ")
}

func TestShellSupportedOptionEffects(t *testing.T) {
	files := map[string]string{
		"file": "10\n2\n2\n-1\n", "table": "name,score\nA,9\n", "blank": "é\n\nb\n",
		".hidden": "dotfile\n", "dir/z": "one\n", "match": "alpha\nbeta\nnone\n", "numbers": "10\n2\n",
		"keys": "a,x,10\nb,a,2\nc,x,2\n", "ties": "z,2\na,2\n", "control": "a\tb\r\n\x01\n",
	}
	for _, tc := range []struct{ command, output string }{
		{"sort -n numbers", "2\n10\n"},
		{"sort -t, -k2,2 -k3,3n keys", "b,a,2\nc,x,2\na,x,10\n"},
		{"sort --stable -t, -k2,2n ties", "z,2\na,2\n"},
		{"cat --show-all control", "a^Ib^M$\n^A$\n"},
		{"sort -rn file", "10\n2\n2\n-1\n"},
		{"sort --reverse --numeric-sort --unique file", "10\n2\n-1\n"},
		{"head --lines=-1 file; tail -n+3 file", "10\n2\n2\n2\n-1\n"},
		{"head --bytes 2 file; tail -c +8 file", "10-1\n"},
		{"wc -cm blank; wc --lines file", "5 6 blank\n4 file\n"},
		{"nl -ba blank", "     1\té\n     2\t\n     3\tb\n"},
		{"nl --body-numbering=n blank", "       é\n       \n       b\n"},
		{"cut -d, -f2 table; cut --bytes=1-2 file", "score\n9\n10\n2\n2\n-1\n"},
		{"printf 'unpaired\\nA,9\\n' | cut --only-delimited --delimiter=, --fields=1", "A\n"},
		{"uniq --count --repeated file; uniq -u file", "      2 2\n10\n-1\n"},
		{"tr --delete - < file", "10\n2\n2\n1\n"},
		{"sed --quiet --expression='2p' -e '4p' file", "2\n-1\n"},
		{"sed --in-place 's/,/\\t/' table; cat table", "name\tscore\nA\t9\n"},
		{"printf 'one\\n' | tee --append match; tail -n1 match", "one\none\n"},
		{"mkdir --parents tree/sub; rm --recursive --force tree missing; test ! -e tree", ""},
		{"basename dir/z z; dirname dir/z file", "z\ndir\n.\n"},
		{"date --utc +%Y; uname --machine --kernel-name", "2026\nLinux x86_64\n"},
		{"ls -1A -d --directory .hidden dir; ls --reverse -1 dir", ".hidden\ndir\nz\n"},
		{"ls --recursive dir", "dir:\nz\n"},
		{"rg -e alpha -e beta match", "match:1:alpha\nmatch:2:beta\n"},
		{"rg -m1 -e alpha -e beta match", "match:1:alpha\n"},
		{"rg -m0 -e alpha match; printf '%s' $?", "1"},
		{"awk --field-separator=, '{print $2}' table", "score\n9\n"},
		{"cat --number table", "     1\tname,score\n     2\tA,9\n"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			sh := shellFixture(files, "fixture")
			stdout, stderr, err := sh.Run(t.Context(), tc.command)
			if err != nil || stderr != "" || stdout != tc.output {
				t.Fatalf("got stdout %q stderr %q exit %d, want %q", stdout, stderr, shellExitStatus(err), tc.output)
			}
		})
	}
}
