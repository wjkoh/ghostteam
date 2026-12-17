package telemetry

import (
	"context"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	maxLogEntries   = 200
	maxErrorEntries = 50
	maxLLMTraces    = 50
	maxToolTraces   = 50
)

// LogEntry is a bounded, secret-redacted structured log record retained in memory for self-debugging.
type LogEntry struct {
	Time  string         `json:"time"`
	Level string         `json:"level"`
	Msg   string         `json:"msg"`
	Attrs map[string]any `json:"attrs,omitempty"`
}

// LLMCallTrace records latency, status, and token accounting for a single Vertex / Gemini call.
type LLMCallTrace struct {
	Time             string `json:"time"`
	Op               string `json:"op"`
	Model            string `json:"model"`
	ThinkingLevel    string `json:"thinking_level,omitempty"`
	DurationMS       int64  `json:"duration_ms"`
	PromptTokens     int    `json:"prompt_tokens,omitempty"`
	CandidatesTokens int    `json:"candidates_tokens,omitempty"`
	ThoughtsTokens   int    `json:"thoughts_tokens,omitempty"`
	OK               bool   `json:"ok"`
	Error            string `json:"error,omitempty"`
}

// ToolCallTrace records latency and outcome for a single agent tool invocation.
type ToolCallTrace struct {
	Time       string `json:"time"`
	Tool       string `json:"tool"`
	DurationMS int64  `json:"duration_ms"`
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
}

// Counters summarizes cumulative process telemetry since startup.
type Counters struct {
	HTTPRequests      int64  `json:"http_requests"`
	HTTPErrors        int64  `json:"http_errors"`
	LLMCalls          int64  `json:"llm_calls"`
	LLMErrors         int64  `json:"llm_errors"`
	PromptTokens      int64  `json:"prompt_tokens"`
	CandidatesTokens  int64  `json:"candidates_tokens"`
	ThoughtsTokens    int64  `json:"thoughts_tokens"`
	ToolCalls         int64  `json:"tool_calls"`
	ToolErrors        int64  `json:"tool_errors"`
	SupervisorTicks   int64  `json:"supervisor_ticks"`
	LastSupervisorAt  string `json:"last_supervisor_at,omitempty"`
	LastSupervisorMsg string `json:"last_supervisor_msg,omitempty"`
}

// Snapshot is the JSON-serializable self-debugging payload returned by /api/telemetry and get_system_telemetry.
type Snapshot struct {
	StartedAt       string          `json:"started_at"`
	UptimeSec       int64           `json:"uptime_sec"`
	GoVersion       string          `json:"go_version"`
	Goroutines      int             `json:"goroutines"`
	AllocMiB        float64         `json:"alloc_mib"`
	SysMiB          float64         `json:"sys_mib"`
	Counters        Counters        `json:"counters"`
	RecentErrors    []LogEntry      `json:"recent_errors"`
	RecentLLMCalls  []LLMCallTrace  `json:"recent_llm_calls"`
	RecentToolCalls []ToolCallTrace `json:"recent_tool_calls"`
	RecentLogs      []LogEntry      `json:"recent_logs"`
}

// Collector aggregates bounded in-memory telemetry for outside debugging and agent self-debugging.
type Collector struct {
	mu         sync.RWMutex
	startedAt  time.Time
	counters   Counters
	logs       []LogEntry
	errs       []LogEntry
	llmTraces  []LLMCallTrace
	toolTraces []ToolCallTrace
}

// NewCollector constructs a thread-safe bounded telemetry collector.
func NewCollector() *Collector {
	return &Collector{
		startedAt: time.Now().UTC(),
	}
}

// RecordHTTP increments HTTP request and error counters.
func (c *Collector) RecordHTTP(statusCode int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.counters.HTTPRequests++
	if statusCode >= 400 {
		c.counters.HTTPErrors++
	}
	c.mu.Unlock()
}

// RecordLLMCall records a Vertex/Gemini call's latency, token usage, and outcome.
func (c *Collector) RecordLLMCall(tr LLMCallTrace) {
	if c == nil {
		return
	}
	if tr.Time == "" {
		tr.Time = time.Now().UTC().Format(time.RFC3339)
	}
	c.mu.Lock()
	c.counters.LLMCalls++
	if !tr.OK {
		c.counters.LLMErrors++
	}
	c.counters.PromptTokens += int64(tr.PromptTokens)
	c.counters.CandidatesTokens += int64(tr.CandidatesTokens)
	c.counters.ThoughtsTokens += int64(tr.ThoughtsTokens)
	c.llmTraces = appendBounded(c.llmTraces, tr, maxLLMTraces)
	c.mu.Unlock()
}

// RecordToolCall records an agent loop tool invocation's duration and outcome.
func (c *Collector) RecordToolCall(tr ToolCallTrace) {
	if c == nil {
		return
	}
	if tr.Time == "" {
		tr.Time = time.Now().UTC().Format(time.RFC3339)
	}
	c.mu.Lock()
	c.counters.ToolCalls++
	if !tr.OK {
		c.counters.ToolErrors++
	}
	c.toolTraces = appendBounded(c.toolTraces, tr, maxToolTraces)
	c.mu.Unlock()
}

// RecordSupervisorTick updates the last autonomous supervisor tick timestamp and summary.
func (c *Collector) RecordSupervisorTick(summary string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.counters.SupervisorTicks++
	c.counters.LastSupervisorAt = time.Now().UTC().Format(time.RFC3339)
	c.counters.LastSupervisorMsg = strings.TrimSpace(summary)
	c.mu.Unlock()
}

// RecordLog appends a structured log entry (and mirrors WARN/ERROR into recent_errors).
func (c *Collector) RecordLog(entry LogEntry) {
	if c == nil {
		return
	}
	if entry.Time == "" {
		entry.Time = time.Now().UTC().Format(time.RFC3339)
	}
	c.mu.Lock()
	c.logs = appendBounded(c.logs, entry, maxLogEntries)
	lvl := strings.ToUpper(strings.TrimSpace(entry.Level))
	if lvl == "WARN" || lvl == "ERROR" {
		c.errs = appendBounded(c.errs, entry, maxErrorEntries)
	}
	c.mu.Unlock()
}

// Snapshot returns a point-in-time copy of all counters, memory/goroutine stats, and recent traces (newest first).
func (c *Collector) Snapshot() Snapshot {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	now := time.Now().UTC()
	if c == nil {
		return Snapshot{
			StartedAt:  now.Format(time.RFC3339),
			GoVersion:  runtime.Version(),
			Goroutines: runtime.NumGoroutine(),
			AllocMiB:   round1(float64(mem.Alloc) / (1024 * 1024)),
			SysMiB:     round1(float64(mem.Sys) / (1024 * 1024)),
		}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return Snapshot{
		StartedAt:       c.startedAt.Format(time.RFC3339),
		UptimeSec:       int64(now.Sub(c.startedAt).Seconds()),
		GoVersion:       runtime.Version(),
		Goroutines:      runtime.NumGoroutine(),
		AllocMiB:        round1(float64(mem.Alloc) / (1024 * 1024)),
		SysMiB:          round1(float64(mem.Sys) / (1024 * 1024)),
		Counters:        c.counters,
		RecentErrors:    reverseCopy(c.errs),
		RecentLLMCalls:  reverseCopy(c.llmTraces),
		RecentToolCalls: reverseCopy(c.toolTraces),
		RecentLogs:      reverseCopy(c.logs),
	}
}

// WrapHandler returns a slog.Handler that forwards every log record to inner while teeing a
// secret-redacted copy into this Collector's bounded ring buffer.
func (c *Collector) WrapHandler(inner slog.Handler) slog.Handler {
	return &teeHandler{inner: inner, collector: c}
}

type teeHandler struct {
	inner     slog.Handler
	collector *Collector
	baseAttrs []slog.Attr
	group     string
}

func (h *teeHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *teeHandler) Handle(ctx context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	addAttr := func(a slog.Attr) {
		key := a.Key
		if h.group != "" {
			key = h.group + "." + key
		}
		if isSensitiveKey(key) {
			attrs[key] = "[REDACTED]"
			return
		}
		val := a.Value.Resolve().Any()
		switch typed := val.(type) {
		case error:
			attrs[key] = typed.Error()
		case interface{ String() string }:
			attrs[key] = typed.String()
		default:
			attrs[key] = val
		}
	}
	for _, a := range h.baseAttrs {
		addAttr(a)
	}
	r.Attrs(func(a slog.Attr) bool {
		addAttr(a)
		return true
	})
	ts := r.Time
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	h.collector.RecordLog(LogEntry{
		Time:  ts.UTC().Format(time.RFC3339),
		Level: r.Level.String(),
		Msg:   r.Message,
		Attrs: attrs,
	})
	return h.inner.Handle(ctx, r)
}

func (h *teeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := make([]slog.Attr, 0, len(h.baseAttrs)+len(attrs))
	next = append(next, h.baseAttrs...)
	next = append(next, attrs...)
	return &teeHandler{
		inner:     h.inner.WithAttrs(attrs),
		collector: h.collector,
		baseAttrs: next,
		group:     h.group,
	}
}

func (h *teeHandler) WithGroup(name string) slog.Handler {
	g := name
	if h.group != "" && name != "" {
		g = h.group + "." + name
	}
	return &teeHandler{
		inner:     h.inner.WithGroup(name),
		collector: h.collector,
		baseAttrs: h.baseAttrs,
		group:     g,
	}
}

func isSensitiveKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	for _, needle := range []string{"token", "secret", "password", "authorization", "api_key", "apikey", "cookie"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func appendBounded[T any](slice []T, item T, max int) []T {
	if len(slice) >= max {
		copy(slice, slice[1:])
		slice[len(slice)-1] = item
		return slice
	}
	return append(slice, item)
}

func reverseCopy[T any](in []T) []T {
	if len(in) == 0 {
		return []T{}
	}
	out := make([]T, len(in))
	for i := range in {
		out[i] = in[len(in)-1-i]
	}
	return out
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10
}
