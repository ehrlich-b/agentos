package main

import (
	"flag"
	"fmt"
	"math"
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
		if o.model == "gpt-6.1-sol" {
			return tokenPrices{2, .10, 10}
		}
	}
	if o.provider == "sail" {
		if o.sailTier == "asap" {
			return tokenPrices{.09, .006, .30}
		}
		return tokenPrices{.07, .005, .22}
	}
	return tokenPrices{.15, .003, .60}
}
func (o runOptions) peak() bool {
	return o.provider != "sail" && isDeepSeek(o.baseURL) && isPeak(time.Now())
}
func providerFlags(f *flag.FlagSet, o *runOptions) {
	f.StringVar(&o.provider, "provider", "deepseek", "provider: deepseek, sail or openai-plan")
	f.StringVar(&o.sailTier, "sail-tier", "balanced", "Sail completion window: asap or balanced")
	f.StringVar(&o.price, "price", "", "USD per million tokens: uncached,cached,output")
	f.BoolVar(&o.longStart, "long-start", false, "protect the first-token window from lane stall timeout")
}
func configureProvider(f *flag.FlagSet, o *runOptions) error {
	explicit := map[string]bool{}
	f.Visit(func(v *flag.Flag) { explicit[v.Name] = true })
	switch o.provider {
	case "deepseek":
	case "openai-plan":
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
		if o.sailTier == "flex" {
			return fmt.Errorf("Sail flex needs Responses background mode")
		}
		if o.sailTier != "asap" && o.sailTier != "balanced" {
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
	default:
		return fmt.Errorf("unknown provider %q", o.provider)
	}
	if o.longStart && !explicit["first-token-timeout"] {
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
	if o.provider == "openai-plan" && !o.priceSet && o.model != "gpt-6-luna" && o.model != "gpt-6.1-sol" {
		return fmt.Errorf("unknown openai-plan model %q requires --price", o.model)
	}
	return nil
}
func (c *modelClient) configure(o runOptions) {
	c.provider = o.provider
	c.sailTier = o.sailTier
	c.longStart = o.longStart
	if o.firstTokenTimeout > 0 {
		c.firstTokenTimeout = o.firstTokenTimeout
	}
	if o.streamIdleTimeout > 0 {
		c.streamIdleTimeout = o.streamIdleTimeout
	}
}
