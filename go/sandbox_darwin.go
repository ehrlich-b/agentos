//go:build darwin

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type sandboxPlan struct {
	executable string
	inputs     []string
	out        string
	nodePort   string
	modelHost  string
	modelPort  string
	modelIPs   []string
}

func canonicalExisting(p string) (string, error) {
	a, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(a)
}
func endpointURL(raw string) (*url.URL, string, error) {
	u, err := url.Parse(raw)
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return nil, "", fmt.Errorf("invalid sandbox URL %q", raw)
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return nil, "", fmt.Errorf("invalid URL port")
	}
	return u, port, nil
}
func prepareSandbox(o runOptions, ips []string) (sandboxPlan, error) {
	var p sandboxPlan
	if o.metricsAddr != "" {
		return p, fmt.Errorf("--metrics-addr is unavailable inside the macOS sandbox; use --no-sandbox only in a separately isolated trusted environment")
	}
	if o.ssh != "" {
		return p, fmt.Errorf("sandbox does not support --lean-ssh: ssh requires additional remote network access and credential/configuration files; create the tunnel separately or use --no-sandbox")
	}
	if o.tasks == "" || o.image == "" || (o.keyFile == "" && isDeepSeek(o.baseURL)) || (o.nodeSecretFile == "" && o.checkMode != "review") || o.out == "" {
		return p, fmt.Errorf("sandbox requires tasks, image, node secret and output paths, and a key for DeepSeek")
	}
	model, port, err := endpointURL(o.baseURL)
	if err != nil {
		return p, err
	}
	p.modelHost, p.modelPort = model.Hostname(), port
	node, nodePort, err := endpointURL(o.leanURL)
	if err != nil {
		return p, err
	}
	p.nodePort = nodePort
	if node.Scheme != "http" || node.Hostname() != "127.0.0.1" {
		return p, fmt.Errorf("sandbox requires an http Lean node at 127.0.0.1")
	}
	for _, ip := range ips {
		parsed := net.ParseIP(ip)
		if parsed == nil || parsed.To4() == nil {
			return p, fmt.Errorf("sandbox requires IPv4 model addresses")
		}
		p.modelIPs = append(p.modelIPs, parsed.To4().String())
	}
	if len(p.modelIPs) == 0 {
		return p, fmt.Errorf("sandbox: model host has no IPv4 address")
	}
	names := []string{o.tasks, o.image}
	if o.nodeSecretFile != "" {
		names = append(names, o.nodeSecretFile)
	}
	if o.keyFile != "" {
		names = append(names, o.keyFile)
	}
	if o.dedupeFile != "" {
		names = append(names, o.dedupeFile)
	}
	for _, name := range names {
		f, err := canonicalExisting(name)
		if err != nil {
			return p, fmt.Errorf("sandbox input %q: %w", name, err)
		}
		info, err := os.Stat(f)
		if err != nil || !info.Mode().IsRegular() {
			return p, fmt.Errorf("sandbox input %q must be a regular file", name)
		}
		p.inputs = append(p.inputs, f)
	}
	exe, err := os.Executable()
	if err != nil {
		return p, err
	}
	p.executable, err = canonicalExisting(exe)
	if err != nil {
		return p, err
	}
	if err = os.MkdirAll(o.out, 0700); err != nil {
		return p, fmt.Errorf("sandbox output: %w", err)
	}
	p.out, err = canonicalExisting(o.out)
	if err != nil {
		return p, err
	}
	runtime, err := sandboxRuntimePaths()
	if err != nil {
		return p, err
	}
	for _, f := range append(append(append([]string{}, p.inputs...), p.executable), runtime...) {
		rel, e := filepath.Rel(p.out, f)
		if e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return p, fmt.Errorf("sandbox output directory contains a protected input or runtime path")
		}
	}
	return p, nil
}

// Resolve the runtime directories that exist on this macOS version. In particular,
// modern systems keep the dyld shared cache in the OS cryptex, while older
// releases may use /private/var/db/dyld. Do not grant the rest of Preboot or var.
func sandboxRuntimePaths() ([]string, error) {
	var paths []string
	for _, name := range []string{
		"/System/Library", "/usr/lib",
		"/System/Library/dyld",
		"/System/Volumes/Preboot/Cryptexes/OS/System/Library/dyld",
		"/private/var/db/dyld",
	} {
		path, err := canonicalExisting(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("sandbox runtime %q: %w", name, err)
		}
		paths = append(paths, path)
	}
	return paths, nil
}

func sbQuote(s string) string { return strconv.Quote(s) }
func sandboxProfile(executable string, inputs []string, out, temp, modelPort, nodePort string) (string, error) {
	// SBPL compares resolved filesystem paths. Resolve here, including callers
	// that do not go through prepareSandbox, and fail closed on missing paths.
	var err error
	if executable, err = canonicalExisting(executable); err != nil {
		return "", fmt.Errorf("sandbox executable: %w", err)
	}
	resolvedInputs := make([]string, 0, len(inputs))
	for _, input := range inputs {
		p, err := canonicalExisting(input)
		if err != nil {
			return "", fmt.Errorf("sandbox input %q: %w", input, err)
		}
		resolvedInputs = append(resolvedInputs, p)
	}
	if out, err = canonicalExisting(out); err != nil {
		return "", fmt.Errorf("sandbox output: %w", err)
	}
	if temp, err = canonicalExisting(temp); err != nil {
		return "", fmt.Errorf("sandbox temp: %w", err)
	}
	runtime, err := sandboxRuntimePaths()
	if err != nil {
		return "", err
	}
	devices := make([]string, 0, 3)
	for _, name := range []string{"/dev/null", "/dev/random", "/dev/urandom"} {
		path, err := canonicalExisting(name)
		if err != nil {
			return "", fmt.Errorf("sandbox device %q: %w", name, err)
		}
		devices = append(devices, path)
	}
	for _, f := range append(append(append([]string{}, resolvedInputs...), executable), runtime...) {
		rel, e := filepath.Rel(out, f)
		if e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("sandbox output directory contains a protected input or runtime path")
		}
	}
	var b strings.Builder
	b.WriteString("(version 1)\n")
	if os.Getenv("AGENTOS_SANDBOX_DEBUG") == "1" {
		b.WriteString("(debug deny)\n")
	}
	b.WriteString("(deny default)\n(allow process-exec (literal " + sbQuote(executable) + "))\n(allow sysctl-read)\n")
	// dyld's shared-cache discovery reads the root directory itself before main.
	b.WriteString("(allow file-read-data (literal \"/\"))\n")
	// Path lookup may inspect these macOS aliases even when grants use the
	// canonical /private paths. Grant metadata only on the links themselves.
	for _, p := range []string{"/var", "/tmp", "/etc"} {
		b.WriteString("(allow file-read-metadata (literal " + sbQuote(p) + "))\n")
	}
	paths := append(append(append(append([]string{executable}, resolvedInputs...), out, temp), runtime...), devices...)
	seen := map[string]bool{}
	for _, p := range paths {
		for d := filepath.Dir(p); !seen[d]; d = filepath.Dir(d) {
			seen[d] = true
			b.WriteString("(allow file-read-metadata (literal " + sbQuote(d) + "))\n")
			if d == "/" {
				break
			}
		}
	}
	for _, p := range append([]string{executable}, resolvedInputs...) {
		b.WriteString("(allow file-read* (literal " + sbQuote(p) + "))\n")
	}
	b.WriteString("(allow file-map-executable (literal " + sbQuote(executable) + "))\n")
	for _, p := range runtime {
		b.WriteString("(allow file-read* file-map-executable (subpath " + sbQuote(p) + "))\n")
	}
	for _, p := range devices {
		b.WriteString("(allow file-read* (literal " + sbQuote(p) + "))\n")
	}
	for _, p := range []string{out, temp} {
		b.WriteString("(allow file-read* file-write* (subpath " + sbQuote(p) + "))\n")
	}
	// SBPL only accepts * and localhost as hosts in network address filters.
	b.WriteString("(allow network-outbound (remote ip " + sbQuote(net.JoinHostPort("*", modelPort)) + "))\n")
	b.WriteString("(allow network-outbound (remote ip " + sbQuote(net.JoinHostPort("localhost", nodePort)) + "))\n")
	return b.String(), nil
}

type sandboxNetwork struct {
	Host     string
	Port     string
	IPs      []string
	Roots    []byte
	AuthIPs  []string
	PlanHome string
}

func sandboxRun(ctx context.Context, o runOptions, args []string) error {
	if o.tasks == "" || o.image == "" || (o.keyFile == "" && isDeepSeek(o.baseURL)) || (o.nodeSecretFile == "" && o.checkMode != "review") || o.out == "" {
		return fmt.Errorf("sandbox requires tasks, image, node secret and output paths, and a key for DeepSeek")
	}
	if o.ssh != "" {
		return fmt.Errorf("sandbox does not support --lean-ssh: ssh needs remote network access and credential/configuration files; create the tunnel separately or use --no-sandbox")
	}
	u, _, err := endpointURL(o.baseURL)
	if err != nil {
		return err
	}
	var ips []string
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		if v := ip.To4(); v != nil {
			ips = append(ips, v.String())
		}
	} else {
		found, e := net.DefaultResolver.LookupIP(ctx, "ip4", u.Hostname())
		if e != nil {
			return fmt.Errorf("resolve sandbox model host: %w", e)
		}
		for _, ip := range found {
			ips = append(ips, ip.String())
		}
	}
	plan, err := prepareSandbox(o, ips)
	if err != nil {
		return err
	}
	roots, err := os.ReadFile("/etc/ssl/cert.pem")
	if err != nil {
		return fmt.Errorf("read system CA certificates: %w", err)
	}
	// The child gets a private temporary directory and a minimal environment.
	temp, err := os.MkdirTemp("", "agentos-sandbox-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	temp, err = canonicalExisting(temp)
	if err != nil {
		return err
	}
	cfg := sandboxNetwork{Host: plan.modelHost, Port: plan.modelPort, IPs: plan.modelIPs, Roots: roots}
	if o.provider == "openai-plan" {
		if o.baseURL != planResource {
			return fmt.Errorf("sandboxed openai-plan requires the official API endpoint")
		}
		home, e := os.UserHomeDir()
		if e != nil {
			return e
		}
		home, e = canonicalExisting(home)
		if e != nil {
			return e
		}
		cfg.PlanHome = home
		authIPs, e := net.DefaultResolver.LookupIP(ctx, "ip4", "auth.openai.com")
		if e != nil {
			return fmt.Errorf("resolve sandbox auth host: %w", e)
		}
		for _, ip := range authIPs {
			cfg.AuthIPs = append(cfg.AuthIPs, ip.String())
		}
		if len(cfg.AuthIPs) == 0 {
			return fmt.Errorf("sandbox: auth host has no IPv4 address")
		}
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	// Pass CA roots on a pipe: they can exceed the per-variable exec size limit.
	rd, wr, err := os.Pipe()
	if err != nil {
		return err
	}
	defer rd.Close()
	go func() { _, _ = wr.Write(data); _ = wr.Close() }()
	profile, err := sandboxProfile(plan.executable, plan.inputs, plan.out, temp, plan.modelPort, plan.nodePort)
	if err != nil {
		return err
	}
	if o.provider == "openai-plan" {
		profile, err = planSandboxProfile(profile, cfg.PlanHome, plan.out)
		if err != nil {
			return err
		}
	}
	if path := os.Getenv("AGENTOS_SANDBOX_DEBUG_PROFILE"); path != "" {
		if err := os.WriteFile(path, []byte(profile), 0600); err != nil {
			return fmt.Errorf("write sandbox debug profile: %w", err)
		}
	}
	command, inputFlag := "run", "--tasks"
	if o.command == "generate" {
		command, inputFlag = "generate", "--items"
	}
	cmdArgs := append([]string{"-p", profile, plan.executable, command}, args...)
	cmdArgs = append(cmdArgs, inputFlag, plan.inputs[0], "--image", plan.inputs[1], "--out", plan.out, "--no-sandbox")
	idx := 2
	if o.nodeSecretFile != "" {
		cmdArgs = append(cmdArgs, "--node-secret-file", plan.inputs[idx])
		idx++
	}
	if o.keyFile != "" {
		cmdArgs = append(cmdArgs, "--key-file", plan.inputs[idx])
		idx++
	}
	if o.dedupeFile != "" {
		cmdArgs = append(cmdArgs, "--dedupe-file", plan.inputs[idx])
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", cmdArgs...)
	// The caller's cwd need not be readable under the profile.
	cmd.Dir = plan.out
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{rd}
	cmd.Env = []string{"TMPDIR=" + temp, "AGENTOS_SANDBOX_NETWORK_FD=3"}
	if cfg.PlanHome != "" {
		cmd.Env = append(cmd.Env, "HOME="+cfg.PlanHome)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("sandboxed run: %w", err)
	}
	forwardDone := make(chan struct{})
	go func() {
		select {
		case <-o.drainSignal:
			_ = cmd.Process.Signal(syscall.SIGUSR1)
		case <-forwardDone:
		}
	}()
	err = cmd.Wait()
	close(forwardDone)
	if err != nil {
		return fmt.Errorf("sandboxed run: %w", err)
	}
	return nil
}

func sandboxClients(o *runOptions) error {
	if os.Getenv("AGENTOS_SANDBOX_NETWORK_FD") != "3" {
		return nil
	}
	f := os.NewFile(3, "sandbox-network")
	if f == nil {
		return fmt.Errorf("missing sandbox network configuration")
	}
	defer f.Close()
	var cfg sandboxNetwork
	if err := json.NewDecoder(f).Decode(&cfg); err != nil {
		return fmt.Errorf("sandbox network configuration: %w", err)
	}
	return configureSandboxClients(o, cfg)
}

func configureSandboxClients(o *runOptions, cfg sandboxNetwork) error {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cfg.Roots) {
		return fmt.Errorf("sandbox: no system CA certificates")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	tr.ForceAttemptHTTP2 = true
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		ips := cfg.IPs
		allowed := strings.EqualFold(host, cfg.Host) && port == cfg.Port
		if cfg.PlanHome != "" && strings.EqualFold(host, "auth.openai.com") && port == "443" {
			allowed = true
			ips = cfg.AuthIPs
		}
		if err != nil || !allowed {
			return nil, fmt.Errorf("sandbox: model endpoint denied")
		}
		var last error
		for _, ip := range ips {
			var d net.Dialer
			d.Timeout = 30 * time.Second
			c, e := d.DialContext(ctx, "tcp4", net.JoinHostPort(ip, port))
			if e == nil {
				return c, nil
			}
			last = e
		}
		return nil, fmt.Errorf("sandbox: model connection: %w", last)
	}
	limit := o.maxInflight
	if limit <= 0 {
		limit = o.lanes
	}
	if limit <= 0 {
		limit = 1
	}
	tr.MaxConnsPerHost = limit
	tr.MaxIdleConnsPerHost = limit
	tr.MaxIdleConns = limit
	// The model client applies separate first-token and stream-idle timers.
	tr.ResponseHeaderTimeout = 0
	if strings.HasPrefix(o.baseURL, "http://") && isDeepSeek(o.baseURL) {
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetUnencryptedHTTP2(true)
		tr.MaxConnsPerHost = 1
	}
	noRedirect := func(*http.Request, []*http.Request) error { return fmt.Errorf("sandbox: redirects disabled") }
	o.modelHTTP = &http.Client{Transport: tr, CheckRedirect: noRedirect}
	nodeTr := http.DefaultTransport.(*http.Transport).Clone()
	nodeTr.Proxy = nil
	o.nodeHTTP = &http.Client{Transport: nodeTr, CheckRedirect: noRedirect}
	return nil
}

// planSandboxProfile extends the unchanged general profile with literal credential paths.
func planSandboxProfile(profile, home, out string) (string, error) {
	dir, err := canonicalExisting(filepath.Join(home, ".config", "agentos"))
	if err != nil {
		return "", fmt.Errorf("sandbox credential directory: %w", err)
	}
	out, err = canonicalExisting(out)
	if err != nil {
		return "", fmt.Errorf("sandbox output: %w", err)
	}
	rel, err := filepath.Rel(out, dir)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("sandbox output directory contains plan credentials")
	}
	var b strings.Builder
	b.WriteString(profile)
	for d := dir; ; d = filepath.Dir(d) {
		b.WriteString("(allow file-read-metadata (literal " + sbQuote(d) + "))\n")
		if d == "/" {
			break
		}
	}
	for _, name := range []string{"openai-plan.json", "openai-plan.json.lock", "openai-plan.json.tmp"} {
		b.WriteString("(allow file-read* file-write* (literal " + sbQuote(filepath.Join(dir, name)) + "))\n")
	}
	b.WriteString("(allow file-read* (literal " + sbQuote(filepath.Join(dir, "openai-host-id")) + "))\n")
	return b.String(), nil
}
