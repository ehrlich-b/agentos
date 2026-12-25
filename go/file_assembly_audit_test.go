package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestFileAssemblyAudit(t *testing.T) {
	for _, mode := range []string{"success", "suffix", "missing", "sorry", "pins"} {
		t.Run(mode, func(t *testing.T) {
			suffix := "end Fixture"
			if mode == "suffix" {
				suffix = "end Wrong"
			}
			f := newAssemblyFixture(t, suffix)
			if mode == "pins" {
				p := filepath.Join(f.packets, "a", "check.json")
				b, _ := os.ReadFile(p)
				var m map[string]any
				json.Unmarshal(b, &m)
				m["lean_toolchain"] = "wrong"
				b, _ = json.Marshal(m)
				os.WriteFile(p, b, 0600)
			}
			before := map[string]string{}
			paths := []string{f.tasks, f.env, filepath.Join(f.base, "BASE_SHA")}
			for _, id := range []string{"a", "b"} {
				for _, name := range []string{"meta.json", "check.json", "decl.lean", "file.lean"} {
					paths = append(paths, filepath.Join(f.packets, id, name))
				}
			}
			for _, p := range paths {
				b, _ := os.ReadFile(p)
				before[p] = string(b)
			}
			parts, e := readAssembly(f.tasks, f.packets)
			if e != nil {
				t.Fatal(e)
			}
			calls := 0
			run := func(_ context.Context, _, file string) (string, string, int, error) {
				calls++
				if file == "" {
					return "Lean (version test)\n", "", 0, nil
				}
				b, e := os.ReadFile(file)
				if e != nil {
					t.Fatal(e)
				}
				text := string(b)
				want := strings.ReplaceAll(strings.ReplaceAll(strings.Replace(assemblySkeleton, "end Fixture", suffix, 1), "theorem a : True := by sorry", "theorem a : True := by exact True.intro"), "theorem b : True := by sorry", "theorem b : True := by trivial")
				if !strings.HasPrefix(text, want+"\n") || !strings.Contains(text, "#print axioms Fixture.a") || !strings.Contains(text, "#print axioms Fixture.b") {
					t.Fatalf("wrong full file or queries: %s", text)
				}
				if mode == "suffix" {
					return "", "Assembly.lean:5:1: error: invalid end", 1, nil
				}
				marker := regexp.MustCompile(`agentos-axioms-[0-9a-f]+`).FindString(text)
				a := "'Fixture.a' does not depend on any axioms\n"
				bReport := "'Fixture.b' does not depend on any axioms\n"
				if mode == "missing" {
					bReport = ""
				}
				if mode == "sorry" {
					a = "'Fixture.a' depends on axioms: [sorryAx]\n"
				}
				return fmt.Sprintf("%s-begin\n%s%s%s-end\n", marker, a, bReport, marker), "", 0, nil
			}
			result, e := checkAssembly(parts, f.base, f.work, run)
			if mode == "success" {
				if e != nil {
					t.Fatal(e)
				}
				want := strings.ReplaceAll(strings.ReplaceAll(assemblySkeleton, "theorem a : True := by sorry", "theorem a : True := by exact True.intro"), "theorem b : True := by sorry", "theorem b : True := by trivial")
				sum := sha256.Sum256([]byte(want))
				if result.Source != want || result.SHA != hex.EncodeToString(sum[:]) || !reflect.DeepEqual(result.IDs, []string{"a", "b"}) || result.BaseSHA != testBaseSHA || result.LeanToolchain != "Lean (version test)" || len(result.Audit) != 2 || result.Audit["Fixture.a"] == nil || result.Audit["Fixture.b"] == nil || calls != 2 {
					t.Fatalf("bad result %+v calls %d", result, calls)
				}
				raw, _ := json.Marshal(result)
				if !strings.Contains(string(raw), `"Fixture.a":[]`) || !strings.Contains(string(raw), `"Fixture.b":[]`) {
					t.Fatal(string(raw))
				}
			} else if e == nil || result.Source != "" {
				t.Fatalf("expected failure without completion: %+v %v", result, e)
			}
			for p, want := range before {
				b, _ := os.ReadFile(p)
				if string(b) != want {
					t.Fatalf("input changed: %s", p)
				}
			}
		})
	}
}

func TestFileAssemblyRejectsSkippedInventory(t *testing.T) {
	f := newAssemblyFixture(t, "end Fixture")
	file, err := os.OpenFile(f.tasks, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString("\n{\"id\":\"np1123-missing\",\"corpus\":\"other\",\"decl\":\"Fixture.missing\"}\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	parts, err := readAssembly(f.tasks, f.packets)
	if err == nil || !strings.Contains(err.Error(), "np1123-missing") || len(parts) != 0 {
		t.Fatalf("expected skipped inventory rejection, got %d parts and %v", len(parts), err)
	}
}
