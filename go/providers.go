package main

import (
	"flag"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type tokenPrices struct{ uncached, cached, output float64 }

func (p tokenPrices) cost(u Usage, peak bool) float64 {
	factor := 1.0
	if peak {
		factor = 2
	}
	return factor * (float64(u.PromptCacheHit)*p.cached + float64(u.PromptCacheMiss)*p.uncached + float64(u.Completion)*p.output) / 1e6
}
func (o runOptions) prices() tokenPrices {
	if o.priceSet {
		return o.priceTable
	}
	if o.provider == "openai-plan" {
		if o.model == "gpt-6-luna" {
			return tokenPrices{.10, .01, .50}
		}
		if o.model == "gpt-6.1-sol" || o.model == defaultFidelityModel {
			return tokenPrices{2, .10, 10}
		}
	}
	if o.provider == "sail" {
		if o.sailTier == "flex" {
			return tokenPrices{.05, .004, .15}
		}
		if o.sailTier == "asap" {
			return tokenPrices{.09, .006, .30}
		}
		return tokenPrices{.07, .005, .22}
	}
	if o.provider == "meta" {
		return tokenPrices{.07, .002, .35}
	}
	if o.provider == "subq" {
		return tokenPrices{.10, .01, .50}
	}
	return tokenPrices{.15, .003, .60}
}
func (o runOptions) peak() bool {
	return o.provider != "sail" && o.provider != "subq" && o.provider != "meta" && isDeepSeek(o.baseURL) && isPeak(time.Now())
}
func providerFlags(f *flag.FlagSet, o *runOptions) {
	providers := "provider: deepseek, sail or openai-plan"
	if f.Name() == "run" {
		providers = "provider: deepseek, sail, openai-plan, subq or meta"
	}
	f.StringVar(&o.provider, "provider", "deepseek", providers)
	f.StringVar(&o.planTransport, "plan-transport", "websocket", "plan transport: websocket or http")
	f.StringVar(&o.sailTier, "sail-tier", "balanced", "Sail completion window: asap, balanced or flex")
	f.StringVar(&o.price, "price", "", "USD per million tokens: uncached,cached,output")
	f.BoolVar(&o.longStart, "long-start", false, "protect the first-token window from lane stall timeout")
}
func configureProvider(f *flag.FlagSet, o *runOptions) error {
	explicit := map[string]bool{}
	f.Visit(func(v *flag.Flag) { explicit[v.Name] = true })
	if f.Lookup("effort") == nil {
		explicit["effort"] = true
	}
	return configureProviderDefaults(explicit, o)
}

func configureProviderDefaults(explicit map[string]bool, o *runOptions) error {
	if o.planTransport != "websocket" && o.planTransport != "http" {
		return fmt.Errorf("invalid --plan-transport %q", o.planTransport)
	}
	switch o.provider {
	case "deepseek":
	case "openai-plan":
		if !explicit["effort"] {
			o.effort = "max"
		}
		if !explicit["base-url"] {
			o.baseURL = planResource
		}
		if !explicit["model"] {
			o.model = "gpt-6-luna"
		}
		if !explicit["key-file"] {
			o.keyFile = ""
		}
	case "sail":
		if o.sailTier != "asap" && o.sailTier != "balanced" && o.sailTier != "flex" {
			return fmt.Errorf("invalid --sail-tier %q", o.sailTier)
		}
		home, _ := os.UserHomeDir()
		if !explicit["base-url"] {
			o.baseURL = "https://api.sailresearch.com/v1"
		}
		if !explicit["model"] {
			o.model = "deepseek-ai/DeepSeek-V4.1-Flash-1017"
		}
		if !explicit["key-file"] {
			o.keyFile = filepath.Join(home, ".config/agentos/sail.key")
		}
	case "meta":
		home, _ := os.UserHomeDir()
		if !explicit["base-url"] {
			o.baseURL = "https://api.meta.ai/v1"
		}
		if !explicit["model"] {
			o.model = "muse-ember-1.1"
		}
		if !explicit["key-file"] {
			o.keyFile = filepath.Join(home, ".config/agentos/meta.key")
		}
		if !explicit["effort"] {
			o.effort = "max"
		}
		if !explicit["review-effort"] {
			o.reviewEffort = o.effort
		}
		if !explicit["max-rpm"] {
			o.maxRPM = 140
		}
	case "subq":
		home, _ := os.UserHomeDir()
		if !explicit["base-url"] {
			o.baseURL = "https://api.subq.ai/v1"
		}
		if !explicit["model"] {
			o.model = "subq-savant-1.4"
		}
		if !explicit["key-file"] {
			o.keyFile = filepath.Join(home, ".config/agentos/subq.key")
		}
	default:
		return fmt.Errorf("unknown provider %q", o.provider)
	}
	if o.longStart && !(o.provider == "sail" && o.sailTier == "flex") && !explicit["first-token-timeout"] {
		o.firstTokenTimeout = 20 * time.Minute
	}
	if o.price != "" {
		parts := strings.Split(o.price, ",")
		if len(parts) != 3 {
			return fmt.Errorf("--price requires uncached,cached,output")
		}
		var vals [3]float64
		for i, s := range parts {
			v, e := strconv.ParseFloat(strings.TrimSpace(s), 64)
			if e != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
				return fmt.Errorf("invalid --price")
			}
			vals[i] = v
		}
		o.priceTable = tokenPrices{vals[0], vals[1], vals[2]}
		o.priceSet = true
	}
	if o.provider == "openai-plan" && !o.priceSet && o.model != "gpt-6-luna" && o.model != "gpt-6.1-sol" && o.model != defaultFidelityModel {
		return fmt.Errorf("unknown openai-plan model %q requires --price", o.model)
	}
	if o.provider == "openai-plan" && !o.priceSet && o.reviewModel != "" && o.reviewModel != "gpt-6-luna" && o.reviewModel != "gpt-6.1-sol" && o.reviewModel != defaultFidelityModel {
		return fmt.Errorf("unknown openai-plan review model %q requires --price", o.reviewModel)
	}
	return nil
}

func validReasoningEffort(provider, effort string) bool {
	if provider == "meta" {
		return oneOf(effort, "minimal", "low", "medium", "high", "xhigh", "max")
	}
	if effort == "" {
		return provider != "subq"
	}
	if effort == "low" || effort == "high" || effort == "max" {
		return true
	}
	return provider == "openai-plan" && (effort == "medium" || effort == "xhigh")
}
func (o runOptions) setReasoningEffort(body map[string]any, effort string) {
	if effort == "" {
		return
	}
	body["reasoning_effort"] = effort
	if o.provider != "meta" && !isDeepSeek(o.baseURL) {
		body["chat_template_kwargs"] = map[string]any{"reasoning_effort": effort}
	}
}

func (c *modelClient) configure(o runOptions) {
	c.provider = o.provider
	c.headers = o.headers
	c.sailTier = o.sailTier
	c.longStart = o.longStart
	c.followupTokenTimeout = o.followupTokenTimeout
	if c.followupTokenTimeout == 0 {
		c.followupTokenTimeout = 3 * time.Minute
	}
	if o.provider == "sail" && o.sailTier == "flex" {
		if transport, ok := c.client.Transport.(*http.Transport); ok {
			// Background requests need sockets only during submit and poll.
			if transport.MaxConnsPerHost == 0 || transport.MaxConnsPerHost > 4 {
				transport.MaxConnsPerHost = 4
			}
			transport.MaxIdleConnsPerHost = 4
			transport.ForceAttemptHTTP2 = true
		}
	}
	if o.firstTokenTimeout > 0 {
		c.firstTokenTimeout = o.firstTokenTimeout
	}
	if o.streamIdleTimeout > 0 {
		c.streamIdleTimeout = o.streamIdleTimeout
	}
}

// Model headers are added to inference requests only. Authentication and
// protocol headers remain owned by the provider client.
type modelHeaderFlag struct{ headers *http.Header }

func (h modelHeaderFlag) String() string { return "" }
func (h modelHeaderFlag) Set(raw string) error {
	name, value, ok := strings.Cut(raw, "=")
	if !ok {
		return fmt.Errorf("header must be K=V")
	}
	if err := validateModelHeader(name, value); err != nil {
		return err
	}
	if *h.headers == nil {
		*h.headers = make(http.Header)
	}
	h.headers.Add(name, value)
	return nil
}

func validateModelHeader(name, value string) error {
	if name == "" || strings.IndexFunc(name, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-.^`_|~", c))
	}) >= 0 || strings.IndexFunc(value, func(c rune) bool {
		return c < ' ' && c != '\t' || c == 127
	}) >= 0 {
		return fmt.Errorf("invalid model header")
	}
	switch strings.ToLower(name) {
	case "authorization", "proxy-authorization", "host", "content-length", "transfer-encoding", "connection", "upgrade", "x-sail-completion-window", "content-type":
		return fmt.Errorf("model header %q is managed by the client", name)
	}
	if strings.HasPrefix(strings.ToLower(name), "sec-websocket-") {
		return fmt.Errorf("model header %q is managed by the client", name)
	}
	return nil
}

func addModelHeaders(req *http.Request, headers http.Header) {
	for name, values := range headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
}

func readModelKey(o runOptions) (string, error) {
	if o.keyFile == "none" {
		if o.provider == "subq" {
			return "", fmt.Errorf("empty API key")
		}
		return "", nil
	}
	requiresKey := o.provider == "sail" || o.provider == "subq" || o.provider == "meta" || isDeepSeek(o.baseURL)
	var key string
	if o.keyFile != "" {
		data, err := os.ReadFile(o.keyFile)
		if err != nil && (requiresKey || !os.IsNotExist(err)) {
			return "", fmt.Errorf("read API key: %w", err)
		}
		key = strings.TrimSpace(string(data))
	}
	if requiresKey && key == "" {
		return "", fmt.Errorf("empty API key")
	}
	return key, nil
}
