package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"net/http"
	"os"
	"time"
)

// fakevllm is a local load fixture, not a model or a production service.
func parseFakeVLLM(args []string) error {
	f := flag.NewFlagSet("fakevllm", flag.ContinueOnError)
	listen := f.String("listen", "127.0.0.1:18480", "HTTP/1.1 listen address")
	metricsAddr := f.String("metrics-addr", "", "loopback metrics HOST:PORT (default off)")
	script := f.String("script", "", "JSON rules for tool calls and responses")
	first := f.Duration("first-token", 0, "base first-token latency")
	jitter := f.Duration("jitter", 0, "maximum added first-token latency")
	tps := f.Float64("tokens-per-second", 0, "simulated output tokens per second; zero disables")
	rate500 := f.Float64("rate-5xx", 0, "probability of HTTP 500")
	cut := f.Float64("disconnect-rate", 0, "probability of truncated stream")
	stall := f.Float64("stall-rate", 0, "probability of a stream stall")
	stallDuration := f.Duration("stall-duration", time.Minute, "stream stall duration")
	slow := f.Float64("slow-first-token-rate", 0, "probability of extra first-token delay")
	slowDuration := f.Duration("slow-first-token-duration", time.Minute, "extra first-token delay")
	refuse := f.Duration("refuse-for", 0, "delay listening to simulate a restart")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return fmt.Errorf("unexpected fakevllm arguments")
	}
	for _, p := range []float64{*rate500, *cut, *stall, *slow} {
		if math.IsNaN(p) || p < 0 || p > 1 {
			return fmt.Errorf("fault probabilities must be between 0 and 1")
		}
	}
	if math.IsNaN(*tps) || math.IsInf(*tps, 0) || *tps < 0 || *first < 0 || *jitter < 0 || *stallDuration < 0 || *slowDuration < 0 || *refuse < 0 {
		return fmt.Errorf("latencies and token rate must be nonnegative and finite")
	}
	var rules []fakeRule
	if *script != "" {
		data, err := os.ReadFile(*script)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(data, &rules); err != nil {
			return err
		}
		for _, rule := range rules {
			if rule.Turn < 0 || (rule.Tool != "" && len(rule.ToolCalls) > 0) {
				return fmt.Errorf("invalid script rule")
			}
			for _, call := range rule.ToolCalls {
				if call.Name == "" || (len(call.Arguments) > 0 && !json.Valid(call.Arguments)) {
					return fmt.Errorf("invalid scripted tool call")
				}
			}
		}
	}
	metrics := initMetrics()
	metrics.collect = metrics.process
	closeMetrics, err := startMetrics(*metricsAddr, metrics)
	if err != nil {
		return err
	}
	defer closeMetrics()
	api := newFakeAPI(rules, fakeChaos{Rate500: *rate500, Cut: *cut, Slow: *slow, TokensPerSecond: *tps})
	api.vllm, api.firstToken, api.jitter = true, *first, *jitter
	api.stallRate, api.stallDuration, api.slowDuration = *stall, *stallDuration, *slowDuration
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	server := &http.Server{Addr: *listen, Handler: api, ConnState: api.connState, Protocols: protocols, ReadHeaderTimeout: 10 * time.Second}
	if *refuse > 0 {
		time.Sleep(*refuse)
	}
	return server.ListenAndServe()
}
