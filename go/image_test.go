package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestImageCLIHelper(t *testing.T) {
	if os.Getenv("AGENTOS_TEST_IMAGE_CLI") == "1" {
		os.Args = append([]string{os.Args[0], "image"}, os.Args[3:]...)
		main()
		os.Exit(0)
	}
}

func runImageCLI(t *testing.T, wantExit int, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	flags := []string{"-test.run=^TestImageCLIHelper$", "--", "--out", "image.tar.gz"}
	cmd := exec.CommandContext(ctx, os.Args[0], append(flags, args...)...)
	cmd.Env = append(os.Environ(), "AGENTOS_TEST_IMAGE_CLI=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != wantExit || len(out) != 0 {
		t.Fatalf("image %v: %v, stdout %q, stderr %q", args, err, out, stderr.String())
	}
	t.Logf("image %v: exit %d, stderr %q", args, cmd.ProcessState.ExitCode(), stderr.String())
	return stderr.String()
}

func writeImageFixture(t *testing.T, name, data string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func imageSource(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.Mkdir("src", 0700); err != nil {
		t.Fatal(err)
	}
	writeImageFixture(t, "src/ok.txt", "ok\n")
}

func mixedImageSource(t *testing.T) {
	t.Helper()
	imageSource(t)
	writeImageFixture(t, "src/latin1.txt", "caf\xe9\n")
	writeImageFixture(t, "src/nul.txt", "\x00")
	if err := os.Symlink("ok.txt", "src/link.txt"); err != nil {
		t.Fatal(err)
	}
}

func checkImageArchive(t *testing.T) {
	t.Helper()
	f, err := os.Open("image.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	found := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if found || h.Typeflag != tar.TypeReg || h.Name != "demo/ok.txt" {
			t.Fatalf("unexpected archive entry %q (type %c)", h.Name, h.Typeflag)
		}
		data, err := io.ReadAll(tr)
		if err != nil || string(data) != "ok\n" {
			t.Fatalf("demo/ok.txt did not round-trip: %v", err)
		}
		found = true
	}
	if !found {
		t.Fatal("missing demo/ok.txt")
	}
	t.Log("only regular file is demo/ok.txt, bytes match")
}

const mixedImageReport = "image: omitted 3\n" +
	"  \"demo/latin1.txt\": invalid UTF-8\n" +
	"  \"demo/link.txt\": symlink\n" +
	"  \"demo/nul.txt\": contains NUL\n"

func TestImageOmissions(t *testing.T) {
	mixedImageSource(t)
	if got := runImageCLI(t, 0, "--add", "demo=src"); got != mixedImageReport {
		t.Fatalf("unexpected omissions: %q", got)
	}
	checkImageArchive(t)
}

func TestImageStrict(t *testing.T) {
	mixedImageSource(t)
	reject := func() {
		t.Helper()
		got := runImageCLI(t, 1, "--strict", "--add", "demo=src")
		if !strings.HasPrefix(got, mixedImageReport) || !strings.Contains(got, "--strict") {
			t.Fatalf("unexpected strict failure: %q", got)
		}
	}
	reject()
	if _, err := os.Lstat("image.tar.gz"); !os.IsNotExist(err) {
		t.Fatalf("expected no output file: %v", err)
	}
	writeImageFixture(t, "image.tar.gz", "sentinel")
	reject()
	if data, err := os.ReadFile("image.tar.gz"); err != nil || string(data) != "sentinel" {
		t.Fatalf("existing archive not preserved: %v", err)
	}
	t.Log("absent target stayed absent and sentinel was unchanged")
	if got := runImageCLI(t, 0, "--strict", "--add", "demo=src:ok.txt"); got != "" {
		t.Fatalf("reported excluded paths: %q", got)
	}
	checkImageArchive(t)
}

func TestImageOmissionLimit(t *testing.T) {
	imageSource(t)
	want := "image: omitted 12\n"
	for i := 0; i < 12; i++ {
		name := fmt.Sprintf("n%02d.txt", i)
		writeImageFixture(t, "src/"+name, "\x00")
		if i < 10 {
			want += fmt.Sprintf("  \"demo/%s\": contains NUL\n", name)
		}
	}
	want += "  +2 more\n"
	for range 2 {
		if got := runImageCLI(t, 0, "--add", "demo=src"); got != want {
			t.Fatalf("unexpected omissions: %q", got)
		}
		checkImageArchive(t)
	}
}

func TestImageOmissionSelection(t *testing.T) {
	imageSource(t)
	if err := syscall.Mkfifo("src/pipe", 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".", "src/loop"); err != nil {
		t.Fatal(err)
	}
	writeImageFixture(t, "src/line\nbreak", "private\x00data")
	got := runImageCLI(t, 0, "--add", "z=src:pipe,loop", "--add", "demo=src:line*,ok.txt", "--add", "alias=src/loop/")
	want := "image: omitted 4\n" +
		"  \"alias\": symlink\n" +
		"  \"demo/line\\nbreak\": contains NUL\n" +
		"  \"z/loop\": symlink\n" +
		"  \"z/pipe\": non-regular file\n"
	if got != want {
		t.Fatalf("unexpected omissions: %q", got)
	}
	checkImageArchive(t)
}
