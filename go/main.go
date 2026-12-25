package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"mvdan.cc/sh/v3/interp"
)

type stringList []string

func (s *stringList) String() string     { return fmt.Sprint([]string(*s)) }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }
func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "models":
		err = parsePlanModels(os.Args[2:])
	case "login":
		err = parsePlanLogin(os.Args[2:])
	case "logout":
		err = parsePlanLogout(os.Args[2:])
	case "commands":
		if len(os.Args) != 2 {
			err = fmt.Errorf("usage: agentos commands")
		} else {
			err = listCommands(os.Stdout)
		}
	case "image":
		f := flag.NewFlagSet("image", flag.ContinueOnError)
		out := f.String("out", "", "output tar.gz")
		strict := f.Bool("strict", false, "fail before writing the archive if any selected entry is omitted")
		var adds stringList
		f.Var(&adds, "add", "NAME=DIR[:GLOB,...]")
		if err = f.Parse(os.Args[2:]); err == nil {
			if *out == "" || len(adds) == 0 {
				err = fmt.Errorf("image requires --out and --add")
			} else {
				err = buildImageWithOptions(*out, adds, *strict, os.Stderr)
			}
		}
	case "shell":
		err = parseShell(os.Args[2:])
	case "bench-simulacrum":
		err = benchSimulacrum(os.Args[2:])
	case "fakeapi":
		err = parseFakeAPI(os.Args[2:])
	case "fakevllm":
		err = parseFakeVLLM(os.Args[2:])
	case "run":
		err = parseRun(os.Args[2:])
	case "canary", "resume":
		err = parseSpecCommand(os.Args[1], os.Args[2:])
	case "assemble-file":
		err = assembleFileCommand(os.Args[2:], os.Stdout)
	case "check-candidates":
		err = checkCandidatesCommand(os.Args[2:], os.Stdout)
	case "generate":
		err = parseGenerate(os.Args[2:])
	case "report":
		err = reportCommand(os.Args[2:], os.Stdout)
	case "approve", "deny":
		err = sudoAnswerCommand(os.Args[1], os.Args[2:], os.Stdout)
	case "node":
		f := flag.NewFlagSet("node", flag.ContinueOnError)
		base := f.String("base", "", "Lean project")
		env := f.String("env", "", "environment script")
		listen := f.String("listen", "127.0.0.1:18471", "listen address")
		work := f.String("work", "", "work directory")
		cacheMaxBytes := f.Int64("cache-max-bytes", defaultNodeCacheMaxBytes, "maximum bytes for check and elab verdicts (0 for unlimited)")
		slots := f.Int("slots", 1, "parallel checks")
		warm := f.Bool("warm-lean", false, "reuse Lean workers for proof checks")
		warmMaxRSSMiB := f.Int64("warm-max-rss-mib", 4096, "recycle warm Lean workers at this anonymous RSS (MiB)")
		logPath := f.String("log", "", "JSONL check log (default WORK/node.jsonl)")
		secretFile := f.String("secret-file", "", "file containing the node shared secret")
		metricsAddr := f.String("metrics-addr", "", "loopback metrics HOST:PORT (default off)")
		if err = f.Parse(os.Args[2:]); err == nil {
			if *base == "" || *env == "" || *work == "" || *secretFile == "" {
				err = fmt.Errorf("node requires --base, --env, --work and --secret-file")
			} else {
				err = serveNode(*base, *env, *listen, *work, *logPath, *secretFile, *slots, *cacheMaxBytes, *metricsAddr, *warm, *warmMaxRSSMiB)
			}
		}
	case "peak":
		now := time.Now().UTC()
		fmt.Printf("peak=%t; changes %s\n", isPeak(now), nextPeakChange(now).Format(time.RFC3339))
	default:
		usage()
		err = fmt.Errorf("unknown subcommand %q", os.Args[1])
	}
	if err != nil {
		var status interp.ExitStatus
		if errors.As(err, &status) {
			os.Exit(int(status))
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func parseShell(args []string) error {
	f := flag.NewFlagSet("shell", flag.ContinueOnError)
	var o runOptions
	f.StringVar(&o.image, "image", "", "image tar.gz")
	f.StringVar(&o.worldSpecFile, "spec", "", "run spec supplying the world image and cwd")
	if err := f.Parse(args); err != nil {
		return err
	}
	if err := o.configureWorldProject(); err != nil {
		return err
	}
	if o.image == "" || f.NArg() != 1 {
		return fmt.Errorf("shell requires --image or --spec, and one command")
	}
	w, err := (worldSpec{Image: o.image, CWD: o.worldCWD}).load()
	if err != nil {
		return err
	}
	stdout, stderr, err := NewShell(NewFS(w)).Run(context.Background(), f.Arg(0))
	fmt.Fprint(os.Stdout, stdout)
	fmt.Fprint(os.Stderr, stderr)
	if err != nil {
		return interp.NewExitStatus(uint8(shellExitStatus(err)))
	}
	return nil
}
func usage() {
	fmt.Fprintln(os.Stderr, "usage: agentos {login|logout|models|run|canary|resume|generate|report|approve|deny|check-candidates|image|shell|commands|bench-simulacrum|node|peak|fakeapi|fakevllm}")
}
