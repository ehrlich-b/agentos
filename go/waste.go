package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// rejectionStreak counts consecutive failed submits; other tool calls leave it intact.
type rejectionStreak struct {
	class string
	count int
}

func (s *rejectionStreak) record(class string) int {
	if class == "" {
		s.class, s.count = "", 0
		return 0
	}
	if s.class != class {
		s.class, s.count = class, 0
	}
	s.count++
	return s.count
}
func rejectionClass(result string) string {
	s := strings.ToLower(result)
	switch {
	case strings.Contains(s, "file not found"):
		return "file-not-found"
	case strings.Contains(s, "namespace outside"):
		return "namespace"
	case strings.Contains(s, "path outside") || strings.Contains(s, "path or namespace outside"):
		return "path"
	case strings.Contains(s, "docstring"):
		return "docstring"
	case strings.Contains(s, "order") || strings.Contains(s, "sketch_index"):
		return "order"
	case strings.Contains(s, "duplicate") || strings.Contains(s, "already exists"):
		return "duplicate"
	case strings.Contains(s, "sorry") && !strings.Contains(s, "elaboration"):
		return "not-sorry"
	case strings.Contains(s, "elaboration") || strings.Contains(s, "probe failed"):
		return "elaboration"
	default:
		return "other"
	}
}
func truncateBytes(s string) string {
	if len(s) > 300 {
		n := 300
		for n > 0 && !utf8.ValidString(s[:n]) {
			n--
		}
		return s[:n]
	}
	return s
}

type yieldPoint struct {
	accepted bool
	class    string
	before   float64
}
type yieldSnapshot struct {
	Submits, Accepted                            int
	Spent, WindowCost, USDPerProblem, AcceptRate float64
	Top                                          map[string]int
	NoProblems                                   bool
}
type yieldMonitor struct {
	mu       sync.Mutex
	points   []yieldPoint
	total    int
	previous float64
	stopped  bool
	stop     chan struct{}
	opts     runOptions
}

func newYieldMonitor(o runOptions) *yieldMonitor {
	return &yieldMonitor{opts: o, stop: make(chan struct{})}
}
func (m *yieldMonitor) record(accepted bool, class string, spent float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.points = append(m.points, yieldPoint{accepted, class, m.previous})
	if spent > m.previous {
		m.previous = spent
	}
	m.total++
	if m.opts.yieldWindow > 0 && len(m.points) > m.opts.yieldWindow {
		m.points = m.points[len(m.points)-m.opts.yieldWindow:]
	}
}
func (m *yieldMonitor) snapshot(spent float64) yieldSnapshot {
	s := yieldSnapshot{Submits: len(m.points), Spent: spent, Top: map[string]int{}}
	if s.Submits > 0 {
		s.WindowCost = spent - m.points[0].before
		if s.WindowCost < 0 {
			s.WindowCost = 0
		}
	}
	for _, p := range m.points {
		if p.accepted {
			s.Accepted++
		} else {
			s.Top[p.class]++
		}
	}
	if s.Submits > 0 {
		s.AcceptRate = float64(s.Accepted) / float64(s.Submits)
	}
	s.NoProblems = s.Accepted == 0
	if !s.NoProblems {
		s.USDPerProblem = s.WindowCost / float64(s.Accepted)
	}
	return s
}
func (m *yieldMonitor) evaluate(spent float64, force bool) (yieldSnapshot, bool, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.snapshot(spent)
	if m.stopped {
		return s, true, false
	}
	if !force && (!m.opts.yieldGuard || m.total < m.opts.yieldWarmupSubmits || spent < m.opts.yieldWarmupUSD) {
		return s, false, false
	}
	fail := s.NoProblems || s.USDPerProblem > m.opts.maxUSDPerProblem || s.AcceptRate < m.opts.minAcceptRate
	if fail {
		m.stopped = true
		close(m.stop)
	}
	return s, fail, fail
}
func (m *yieldMonitor) admitted() bool { m.mu.Lock(); defer m.mu.Unlock(); return !m.stopped }
func (s yieldSnapshot) event(kind string) map[string]any {
	var per any = s.USDPerProblem
	if s.NoProblems {
		per = nil
	}
	return map[string]any{"event": kind, "submits": s.Submits, "problems": s.Accepted, "spent": s.Spent, "window_cost": s.WindowCost, "usd_per_problem": per, "accept_rate": s.AcceptRate, "rejections": s.Top}
}
func (s yieldSnapshot) String() string {
	per := fmt.Sprintf("$%.4f", s.USDPerProblem)
	if s.NoProblems {
		per = "undefined (zero accepted)"
	}
	keys := make([]string, 0, len(s.Top))
	for k := range s.Top {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if s.Top[keys[i]] == s.Top[keys[j]] {
			return keys[i] < keys[j]
		}
		return s.Top[keys[i]] > s.Top[keys[j]]
	})
	if len(keys) > 5 {
		keys = keys[:5]
	}
	top := make([]string, 0, len(keys))
	for _, k := range keys {
		top = append(top, fmt.Sprintf("%s=%d", k, s.Top[k]))
	}
	return fmt.Sprintf("problems=%d submits=%d cost=$%.4f $/problem=%s acceptance=%.1f%% top rejections=[%s]", s.Accepted, s.Submits, s.WindowCost, per, 100*s.AcceptRate, strings.Join(top, ", "))
}
