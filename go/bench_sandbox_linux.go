package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

type benchSandbox struct {
	Name    string
	Bwrap   string
	Bin     string
	Passwd  string
	World   string
	Docker  string
	Socket  string
	Image   string
	Runtime string
}

// The reference sees only the pinned commands and their host libraries, the
// input fixtures, and private scratch. It has no host home or network.
func newBenchSandbox(pins, scratch string) (benchSandbox, error) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return benchSandbox{}, fmt.Errorf("GNU reference needs Bubblewrap: %w", err)
	}
	info, err := os.Stat(bwrap)
	if err != nil {
		return benchSandbox{}, err
	}
	if info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return benchSandbox{}, fmt.Errorf("GNU reference requires a non-setuid Bubblewrap")
	}
	bin := filepath.Join(scratch, "bin")
	if err := os.Mkdir(bin, 0755); err != nil {
		return benchSandbox{}, err
	}
	manifest, err := os.Open(pins)
	if err != nil {
		return benchSandbox{}, err
	}
	defer manifest.Close()
	scanner := bufio.NewScanner(manifest)
	seen := make(map[string]bool)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 || !filepath.IsLocal(fields[1]) || filepath.Base(fields[1]) != fields[1] ||
			fields[1] == "." || seen[fields[1]] {
			return benchSandbox{}, fmt.Errorf("invalid tool pin %q", scanner.Text())
		}
		digest, name := fields[0], fields[1]
		if slices.Contains([]string{"sudo", "su", "doas", "apt", "apt-get", "curl", "wget"}, name) {
			return benchSandbox{}, fmt.Errorf("%s is outside the reference tool set", name)
		}
		seen[name] = true
		if err := copyBenchTool(filepath.Join("/usr/bin", name), filepath.Join(bin, name), digest); err != nil {
			return benchSandbox{}, err
		}
	}
	if err := scanner.Err(); err != nil {
		return benchSandbox{}, err
	}
	for _, name := range []string{"bash", "sort", "cp", "mkdir", "id", "echo"} {
		if !seen[name] {
			return benchSandbox{}, fmt.Errorf("tool pins must include %s", name)
		}
	}
	passwd := filepath.Join(scratch, "passwd")
	content := fmt.Sprintf("agent:x:%d:%d:Agent:/home/agent:/bin/bash\n", os.Getuid(), os.Getgid())
	if err := os.WriteFile(passwd, []byte(content), 0644); err != nil {
		return benchSandbox{}, err
	}
	return benchSandbox{Name: "bwrap", Bwrap: bwrap, Bin: bin, Passwd: passwd}, nil
}

func copyBenchTool(src, dst, expected string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0755)
	if err != nil {
		return err
	}
	digest := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(out, digest), in)
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return err
	}
	if got := fmt.Sprintf("%x", digest.Sum(nil)); got != expected {
		return fmt.Errorf("GNU reference tool %s SHA-256 is %s, expected %s", filepath.Base(dst), got, expected)
	}
	return nil
}

var benchEnv = []string{"PATH=/usr/bin:/bin", "HOME=/home/agent", "USER=agent", "LANG=C.UTF-8", "TERM=dumb", "TZ=UTC"}

func (s benchSandbox) command(ctx context.Context, cwd, fixture, label string, script ...string) *exec.Cmd {
	dir := cwd
	if fixture != "" {
		dir = "/work"
	}
	data := s.World
	mount, destination := "/work", "/work"
	if fixture != "" {
		data, destination = fixture, "/fixture"
	}
	bash := append([]string{"/usr/bin/bash", "--noprofile", "--norc"}, script...)
	if s.Docker != "" {
		args := []string{"--host", s.Socket, "run", "--rm", "-i", "--pull=never",
			"--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
			"--hostname", "agentos", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
			"--workdir", dir, "--tmpfs", "/tmp:rw,nosuid,nodev,mode=1777",
			"--label", "agentos.bench=" + label, "--entrypoint", bash[0]}
		if s.Runtime != "" {
			args = append(args, "--runtime", s.Runtime)
		}
		for _, env := range benchEnv {
			args = append(args, "--env", env)
		}
		if fixture != "" {
			args = append(args, "--tmpfs", mount+":rw,nosuid,nodev,mode=1777")
		}
		for _, pair := range [][2]string{{s.Bin, "/usr/bin"}, {"/usr/lib", "/usr/lib"}, {"/usr/lib64", "/usr/lib64"},
			{s.Passwd, "/etc/passwd"}, {data, destination}} {
			args = append(args, "--mount", fmt.Sprintf("type=bind,source=%s,target=%s,readonly", pair[0], pair[1]))
		}
		args = append(args, s.Image)
		return exec.CommandContext(ctx, s.Docker, append(args, bash[1:]...)...)
	}
	args := []string{
		"--unshare-all", "--unshare-user", "--disable-userns", "--die-with-parent",
		"--uid", fmt.Sprint(os.Getuid()), "--gid", fmt.Sprint(os.Getgid()), "--hostname", "agentos",
		"--clearenv", "--dev", "/dev", "--tmpfs", "/tmp", "--dir", "/home/agent",
		"--ro-bind", "/usr/lib", "/usr/lib", "--ro-bind", "/usr/lib64", "/usr/lib64",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--ro-bind", s.Bin, "/usr/bin", "--symlink", "usr/bin", "/bin",
		"--ro-bind", "/usr/share/file", "/usr/share/file", "--ro-bind", "/usr/share/misc", "/usr/share/misc",
		"--ro-bind", s.Passwd, "/etc/passwd",
		"--ro-bind", data, destination,
	}
	for _, env := range benchEnv {
		key, value, _ := strings.Cut(env, "=")
		args = append(args, "--setenv", key, value)
	}
	if fixture != "" {
		args = append(args, "--tmpfs", mount)
	}
	args = append(args, "--chdir", dir, "--")
	return exec.CommandContext(ctx, s.Bwrap, append(args, bash...)...)
}

func probeBenchBackends(ctx context.Context, sandbox benchSandbox, image string) (map[string]string, []benchSandbox, error) {
	result, err := sandbox.command(ctx, benchWorldCWD, "", "", "-c",
		`set -o pipefail
test "$(id -u)" -ne 0 && bash --version | head -1 && sort --version | head -1`).CombinedOutput()
	if err != nil {
		return nil, nil, fmt.Errorf("Bubblewrap GNU reference unavailable: %w: %s", err, result)
	}
	availability := map[string]string{"bwrap": "Available with read-only world and private tmpfs. " + strings.TrimSpace(string(result))}
	backends := []benchSandbox{sandbox}
	docker, socket, runtimes, reason := probeBenchRootlessDocker(ctx)
	availability["Docker"], availability["gVisor"] = reason, reason
	if reason != "" {
		if _, err := exec.LookPath("runsc"); err != nil {
			availability["gVisor"] = "Unavailable: " + err.Error() + ". " + strings.TrimPrefix(reason, "Unavailable: ")
		} else {
			availability["gVisor"] = "Unavailable through rootless Docker: " + strings.TrimPrefix(reason, "Unavailable: ")
		}
	}
	if reason == "" {
		availability["Docker"] = "Unavailable: no preloaded image ID supplied with --docker-image."
		availability["gVisor"] = "Unavailable: rootless Docker does not advertise the runsc runtime."
		if slices.Contains(runtimes, "runsc") {
			availability["gVisor"] = availability["Docker"]
		}
		if image != "" {
			info, err := dockerBenchOutput(ctx, docker, socket, "image", "inspect", "--format", "{{.Id}}", image)
			if err != nil || info != image || !strings.HasPrefix(image, "sha256:") {
				return nil, nil, fmt.Errorf("Docker baseline requires an exact local image ID: %s: %v", info, err)
			}
			for _, name := range []string{"Docker", "gVisor"} {
				backend := sandbox
				backend.Name, backend.Docker, backend.Socket, backend.Image = name, docker, socket, image
				if name == "gVisor" {
					if !slices.Contains(runtimes, "runsc") {
						continue
					}
					backend.Runtime = "runsc"
				}
				probe, cancel := context.WithTimeout(ctx, 15*time.Second)
				out, err := backend.command(probe, benchWorldCWD, "", "preflight", "-c", `test "$(id -u)" -ne 0`).CombinedOutput()
				cancel()
				if err != nil {
					availability[name] = fmt.Sprintf("Unavailable: non-root launch failed (%v): %s", err, strings.TrimSpace(string(out)))
					continue
				}
				availability[name] = "Available through rootless Docker with local image " + image + "."
				backends = append(backends, backend)
			}
		}
	}
	if _, err := exec.LookPath("firecracker"); err != nil {
		availability["Firecracker"] = "Unavailable: " + err.Error() + "."
	} else {
		availability["Firecracker"] = "Unavailable: no provisioned guest kernel, read-only GNU world disk and non-root guest runner."
	}
	return availability, backends, nil
}

func probeBenchRootlessDocker(ctx context.Context) (docker, socket string, runtimes []string, reason string) {
	docker, err := exec.LookPath("docker")
	if err != nil {
		return "", "", nil, "Unavailable: " + err.Error() + "."
	}
	socketPath := fmt.Sprintf("/run/user/%d/docker.sock", os.Getuid())
	info, err := os.Lstat(socketPath)
	if err != nil {
		reason := "Unavailable: " + err.Error() + "."
		if system, err := os.Stat("/var/run/docker.sock"); err == nil && system.Sys().(*syscall.Stat_t).Uid == 0 {
			reason += " /var/run/docker.sock is root-owned and was not contacted."
		}
		return "", "", nil, reason
	}
	if info.Mode()&os.ModeSocket == 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return "", "", nil, "Unavailable: " + socketPath + " is not a user-owned socket."
	}
	socket = "unix://" + socketPath
	data, err := dockerBenchOutput(ctx, docker, socket, "info", "--format", "{{json .}}")
	if err != nil {
		return "", "", nil, fmt.Sprintf("Unavailable: rootless Docker info failed (%v): %s", err, data)
	}
	var server struct {
		SecurityOptions []string
		Runtimes        map[string]json.RawMessage
	}
	if json.Unmarshal([]byte(data), &server) != nil || !slices.Contains(server.SecurityOptions, "name=rootless") {
		return "", "", nil, "Unavailable: Docker did not report rootless server mode."
	}
	for runtime := range server.Runtimes {
		runtimes = append(runtimes, runtime)
	}
	return docker, socket, runtimes, ""
}

func dockerBenchOutput(ctx context.Context, docker, socket string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, docker, append([]string{"--host", socket}, args...)...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

type benchCapture struct {
	hash hash.Hash
	size int
	head []byte
}

func (c *benchCapture) Write(data []byte) (int, error) {
	c.head = append(c.head, data[:min(160-len(c.head), len(data))]...)
	c.size += len(data)
	return c.hash.Write(data)
}

func (c *benchCapture) summary() benchStream {
	return benchStream{SHA256: fmt.Sprintf("%x", c.hash.Sum(nil)), Bytes: c.size, Head: string(c.head)}
}

func (s benchSandbox) conformance(ctx context.Context, cwd, fixture, command string) (benchResult, error) {
	args := []string{"-c", command}
	if fixture != "" {
		args = []string{"-c", `mkdir -p -- "$1" && cp -a /fixture/. "$1" && cd -- "$1" || exit 125
exec /usr/bin/bash --noprofile --norc -c "$2"`, "probe", cwd, command}
	}
	cmd := s.command(ctx, cwd, fixture, "conformance", args...)
	cmd.Stdin = strings.NewReader("")
	stdout, stderr := &benchCapture{hash: sha256.New()}, &benchCapture{hash: sha256.New()}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return benchResult{}, ctx.Err()
	}
	status, err := benchExecStatus(err)
	if err != nil {
		return benchResult{}, err
	}
	if status == 125 || strings.HasPrefix(string(stderr.head), "bwrap:") {
		return benchResult{}, fmt.Errorf("sandbox setup failed (status %d): %s", status, stderr.head)
	}
	return benchResult{status, stdout.summary(), stderr.summary()}, nil
}
