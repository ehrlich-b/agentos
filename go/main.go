package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"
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
	case "image":
		f := flag.NewFlagSet("image", flag.ContinueOnError)
		out := f.String("out", "", "output tar.gz")
		var adds stringList
		f.Var(&adds, "add", "NAME=DIR[:GLOB,...]")
		if err = f.Parse(os.Args[2:]); err == nil {
			if *out == "" || len(adds) == 0 {
				err = fmt.Errorf("image requires --out and --add")
			} else {
				err = buildImage(*out, adds)
			}
		}
	case "shell":
		f := flag.NewFlagSet("shell", flag.ContinueOnError)
		image := f.String("image", "", "image tar.gz")
		if err = f.Parse(os.Args[2:]); err == nil {
			if *image == "" || f.NArg() != 1 {
				err = fmt.Errorf("shell requires --image and one command")
			} else {
				var w *World
				w, err = LoadWorld(*image)
				if err == nil {
					var output string
					output, err = NewShell(NewFS(w)).Run(context.Background(), f.Arg(0))
					fmt.Print(output)
				}
			}
		}
	case "fakeapi":
		err = parseFakeAPI(os.Args[2:])
	case "fakevllm":
		err = parseFakeVLLM(os.Args[2:])
	case "run":
		err = parseRun(os.Args[2:])
	case "canary", "resume":
		err = parseSpecCommand(os.Args[1], os.Args[2:])
	case "check-candidates":
		err = checkCandidatesCommand(os.Args[2:], os.Stdout)
	case "generate":
		err = parseGenerate(os.Args[2:])
	case "report":
		err = reportCommand(os.Args[2:], os.Stdout)
	case "node":
		f := flag.NewFlagSet("node", flag.ContinueOnError)
		base := f.String("base", "", "Lean project")
		env := f.String("env", "", "environment script")
		listen := f.String("listen", "127.0.0.1:18471", "listen address")
		work := f.String("work", "", "work directory")
		slots := f.Int("slots", 1, "parallel checks")
		logPath := f.String("log", "", "JSONL check log (default WORK/node.jsonl)")
		secretFile := f.String("secret-file", "", "file containing the node shared secret")
		metricsAddr := f.String("metrics-addr", "", "loopback metrics HOST:PORT (default off)")
		if err = f.Parse(os.Args[2:]); err == nil {
			if *base == "" || *env == "" || *work == "" || *secretFile == "" {
				err = fmt.Errorf("node requires --base, --env, --work and --secret-file")
			} else {
				err = serveNode(*base, *env, *listen, *work, *logPath, *secretFile, *slots, *metricsAddr)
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
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func usage() {
	fmt.Fprintln(os.Stderr, "usage: agentos {login|logout|models|run|canary|resume|generate|report|check-candidates|image|shell|node|peak|fakeapi|fakevllm}")
}
