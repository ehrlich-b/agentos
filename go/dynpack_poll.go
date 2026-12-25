package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type dynPackSlot struct {
	id         int
	processing bool
	liveTokens int64
}

type dynPackSnapshot struct {
	lastOK          time.Time
	Healthy         bool
	slots           []dynPackSlot
	processingCount int
	totalLiveTokens int64
	kvUtil          float64
	memAvailableGiB float64
	requestsRunning float64
	predictedTPS    float64
}

func (s *dynPackSnapshot) checkFreshness(now time.Time, interval time.Duration) {
	s.Healthy = !s.lastOK.IsZero() && (interval > math.MaxInt64/3 || now.Sub(s.lastOK) <= 3*interval)
}

type dynPackPoller struct {
	config dynPackOptions
	clock  admissionClock
	client *http.Client
}

func (p dynPackPoller) run(ctx context.Context, update func(dynPackSnapshot, error)) {
	for ctx.Err() == nil {
		next := make(chan struct{})
		timer := p.clock.AfterFunc(p.config.interval, func() { close(next) })
		snapshot, err := p.poll(ctx)
		if ctx.Err() == nil {
			update(snapshot, err)
		}
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-next:
		}
	}
}

func (p dynPackPoller) poll(ctx context.Context) (dynPackSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, p.config.interval)
	defer cancel()
	var snapshot dynPackSnapshot
	raw, err := p.get(ctx, p.config.slotsURL)
	if err != nil {
		return snapshot, fmt.Errorf("slots: %w", err)
	}
	pool, err := snapshot.readSlots(raw)
	if err != nil {
		return snapshot, fmt.Errorf("slots: %w", err)
	}
	raw, err = p.get(ctx, p.config.metricsURL)
	if err != nil {
		return snapshot, fmt.Errorf("metrics: %w", err)
	}
	metrics := dynPackMetrics(raw)
	snapshot.kvUtil = float64(snapshot.totalLiveTokens) / float64(max(pool, 1))
	if ratio, ok, err := dynPackGauge(metrics, "llamacpp:kv_cache_usage_ratio", "llamacpp_kv_cache_usage_ratio"); err != nil {
		return snapshot, err
	} else if ok {
		snapshot.kvUtil = ratio
	}
	snapshot.requestsRunning, _, _ = dynPackGauge(metrics, "llamacpp:requests_processing")
	snapshot.predictedTPS, _, _ = dynPackGauge(metrics, "llamacpp:predicted_tokens_seconds")
	snapshot.memAvailableGiB, err = p.availableMemory(ctx)
	if err != nil {
		return snapshot, fmt.Errorf("available memory: %w", err)
	}
	snapshot.lastOK = p.clock.Now()
	snapshot.Healthy = true
	return snapshot, nil
}

const dynPackTelemetryLimit = 1 << 20

func (p dynPackPoller) get(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, dynPackTelemetryLimit+1))
	if err == nil && len(raw) > dynPackTelemetryLimit {
		err = fmt.Errorf("telemetry response exceeds %d bytes", dynPackTelemetryLimit)
	}
	return raw, err
}

func (s *dynPackSnapshot) readSlots(raw []byte) (int64, error) {
	type token struct {
		Decoded int64 `json:"n_decoded"`
	}
	var rows []struct {
		ID         *int            `json:"id"`
		Context    int64           `json:"n_ctx"`
		Pool       int64           `json:"n_ctx_pool"`
		Unified    *bool           `json:"kv_unified"`
		Processing *bool           `json:"is_processing"`
		Past       int64           `json:"n_past"`
		Cache      int64           `json:"n_cache"`
		Prompt     int64           `json:"n_prompt_tokens_processed"`
		Decoded    int64           `json:"n_decoded"`
		Next       json.RawMessage `json:"next_token"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return 0, err
	}
	if rows == nil {
		return 0, fmt.Errorf("expected an array of slots")
	}
	s.slots = make([]dynPackSlot, len(rows))
	seen := make([]bool, len(rows))
	var pool, perSlotPool, largestContext int64
	var unified *bool
	for _, row := range rows {
		if row.ID == nil || *row.ID < 0 || *row.ID >= len(rows) || seen[*row.ID] || row.Processing == nil ||
			row.Context <= 0 || min(row.Pool, row.Past, row.Cache, row.Prompt, row.Decoded) < 0 {
			return 0, fmt.Errorf("invalid slot telemetry")
		}
		if row.Unified != nil {
			if unified != nil && *unified != *row.Unified {
				return 0, fmt.Errorf("conflicting KV layout")
			}
			unified = row.Unified
		}
		if row.Pool > 0 {
			if pool > 0 && pool != row.Pool {
				return 0, fmt.Errorf("conflicting KV pool capacity")
			}
			pool = row.Pool
		}
		if row.Context > math.MaxInt64-perSlotPool {
			return 0, fmt.Errorf("invalid KV pool capacity")
		}
		perSlotPool += row.Context
		largestContext = max(largestContext, row.Context)
		decoded := row.Decoded
		if len(row.Next) > 0 {
			var tokens []token
			if row.Next[0] == '{' {
				tokens = make([]token, 1)
				if err := json.Unmarshal(row.Next, &tokens[0]); err != nil {
					return 0, err
				}
			} else if err := json.Unmarshal(row.Next, &tokens); err != nil {
				return 0, err
			}
			for _, next := range tokens {
				if next.Decoded < 0 {
					return 0, fmt.Errorf("invalid decoded token count")
				}
				decoded = max(decoded, next.Decoded)
			}
		}
		if decoded > math.MaxInt64-row.Prompt {
			return 0, fmt.Errorf("invalid slot token count")
		}
		live := max(row.Past, row.Cache, row.Prompt+decoded)
		if live > math.MaxInt64-s.totalLiveTokens {
			return 0, fmt.Errorf("invalid total token count")
		}
		s.totalLiveTokens += live
		if *row.Processing {
			s.processingCount++
		}
		id := *row.ID
		s.slots[id] = dynPackSlot{id: id, processing: *row.Processing, liveTokens: live}
		seen[id] = true
	}
	if pool > 0 {
		return pool, nil
	}
	if unified != nil && !*unified {
		return perSlotPool, nil
	}
	// Without layout metadata, n_ctx may be the same unified capacity on
	// every row. Use the largest n_ctx to avoid overstating free KV.
	return largestContext, nil
}

var dynPackMetricLine = regexp.MustCompile(`^([^\s{]+)(?:\{(?:[^"{}]|"(?:[^"\\]|\\.)*")*\})?\s+(\S+)`)

func dynPackMetrics(raw []byte) map[string]string {
	metrics := map[string]string{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if m := dynPackMetricLine.FindStringSubmatch(line); m != nil {
			metrics[m[1]] = m[2]
		}
	}
	return metrics
}

func dynPackGauge(metrics map[string]string, names ...string) (float64, bool, error) {
	for _, name := range names {
		if raw, ok := metrics[name]; ok {
			value, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
				return 0, false, fmt.Errorf("invalid %s gauge", name)
			}
			return value, true, nil
		}
	}
	return 0, false, nil
}

func (p dynPackPoller) availableMemory(ctx context.Context) (float64, error) {
	if p.config.exporterURL != "" {
		raw, err := p.get(ctx, p.config.exporterURL)
		if err != nil {
			return 0, err
		}
		value, ok, err := dynPackGauge(dynPackMetrics(raw), "forge3_mem_available_bytes", "node_memory_MemAvailable_bytes", "mem_available_bytes")
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, fmt.Errorf("MemAvailable gauge missing")
		}
		return value / (1 << 30), nil
	}
	file, err := os.Open(p.config.meminfoPath)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	scanner := bufio.NewScanner(io.LimitReader(file, dynPackTelemetryLimit))
	for scanner.Scan() {
		fields := bytes.Fields(scanner.Bytes())
		if len(fields) == 0 || string(fields[0]) != "MemAvailable:" {
			continue
		}
		if len(fields) != 3 || string(fields[2]) != "kB" {
			return 0, fmt.Errorf("invalid MemAvailable field")
		}
		value, err := strconv.ParseUint(string(fields[1]), 10, 64)
		return float64(value) / (1 << 20), err
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("MemAvailable field missing")
}
