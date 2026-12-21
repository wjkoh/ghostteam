package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ServerConfig configures one external Streamable HTTP MCP server.
type ServerConfig struct {
	Name           string   `json:"name"`
	URL            string   `json:"url"`
	BearerToken    string   `json:"bearer_token,omitempty"`
	ReadOnly       bool     `json:"read_only,omitempty"`
	AllowedTools   []string `json:"allowed_tools,omitempty"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty"`
}

// Tool describes one dynamically discovered MCP tool normalized for Vertex AI function declarations.
type Tool struct {
	ServerName  string         `json:"server_name"`
	Name        string         `json:"name"`
	FullName    string         `json:"full_name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
	ReadOnly    bool           `json:"read_only"`
}

// Client speaks JSON-RPC 2.0 Streamable HTTP MCP (initialize, tools/list, and tools/call) to one server.
type Client struct {
	cfg     ServerConfig
	http    *http.Client
	allowed map[string]struct{}

	mu          sync.RWMutex
	sessionID   string
	initialized bool
	tools       []Tool
}

// NewClient constructs a generic Streamable HTTP MCP client.
func NewClient(cfg ServerConfig) *Client {
	cfg.Name = sanitizeToken(cfg.Name)
	cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	cfg.BearerToken = strings.TrimSpace(cfg.BearerToken)
	allowed := make(map[string]struct{}, len(cfg.AllowedTools))
	for _, t := range cfg.AllowedTools {
		if n := strings.TrimSpace(t); n != "" {
			allowed[n] = struct{}{}
		}
	}
	timeout := 75 * time.Second
	if cfg.TimeoutSeconds > 0 {
		secs := cfg.TimeoutSeconds
		if secs < 5 {
			secs = 5
		} else if secs > 180 {
			secs = 180
		}
		timeout = time.Duration(secs) * time.Second
	}
	return &Client{
		cfg:     cfg,
		http:    &http.Client{Timeout: timeout},
		allowed: allowed,
	}
}

// SetHTTPClient overrides the HTTP client for hermetic tests.
func (c *Client) SetHTTPClient(hc *http.Client) {
	if hc != nil {
		c.http = hc
	}
}

// Name returns the sanitized server identifier.
func (c *Client) Name() string {
	return c.cfg.Name
}

// ReadOnly reports whether this MCP server is marked safe for read-only contexts (such as DM replies).
func (c *Client) ReadOnly() bool {
	return c.cfg.ReadOnly
}

// DiscoverTools performs a best-effort MCP initialize handshake (capturing Mcp-Session-Id for stateful
// servers while remaining compatible with stateless endpoints), calls tools/list, filters by AllowedTools,
// and normalizes JSON Schema parameters into Vertex AI compatible function declaration schemas.
func (c *Client) DiscoverTools(ctx context.Context) ([]Tool, error) {
	if c.cfg.URL == "" {
		return nil, nil
	}
	c.ensureInitialized(ctx)
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
		"params":  map[string]any{},
	})
	if err != nil {
		return nil, err
	}
	raw, err := c.postRPC(ctx, payload)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, fmt.Errorf("mcp %s tools/list parse: %w", c.cfg.Name, err)
	}
	var out []Tool
	for _, t := range parsed.Tools {
		name := strings.TrimSpace(t.Name)
		if name == "" {
			continue
		}
		if len(c.allowed) > 0 {
			if _, ok := c.allowed[name]; !ok {
				continue
			}
		}
		fullName := fmt.Sprintf("mcp_%s_%s", c.cfg.Name, sanitizeToken(name))
		out = append(out, Tool{
			ServerName:  c.cfg.Name,
			Name:        name,
			FullName:    fullName,
			Description: strings.TrimSpace(t.Description),
			Parameters:  NormalizeVertexSchema(t.InputSchema),
			ReadOnly:    c.cfg.ReadOnly,
		})
	}
	c.mu.Lock()
	c.tools = out
	c.mu.Unlock()
	return out, nil
}

// CachedTools returns the most recently discovered tools.
func (c *Client) CachedTools() []Tool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Tool, len(c.tools))
	copy(out, c.tools)
	return out
}

// CallTool invokes tools/call on the MCP server and fails closed on HTTP, JSON-RPC, or MCP tool errors.
func (c *Client) CallTool(ctx context.Context, toolName string, args map[string]any) (string, error) {
	if c.cfg.URL == "" {
		return "", fmt.Errorf("mcp %s: url not configured", c.cfg.Name)
	}
	name := strings.TrimSpace(toolName)
	if len(c.allowed) > 0 {
		if _, ok := c.allowed[name]; !ok {
			return "", fmt.Errorf("mcp %s: tool %q is not allowlisted", c.cfg.Name, name)
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		return "", err
	}
	return c.postRPC(ctx, payload)
}

// Registry aggregates multiple Streamable HTTP MCP servers and dispatches full tool names safely.
type Registry struct {
	mu      sync.RWMutex
	clients map[string]*Client
	byTool  map[string]Tool
}

// NewRegistry builds an MCP server registry from ServerConfig entries.
func NewRegistry(configs []ServerConfig) *Registry {
	reg := &Registry{
		clients: make(map[string]*Client, len(configs)),
		byTool:  make(map[string]Tool),
	}
	for _, cfg := range configs {
		if strings.TrimSpace(cfg.URL) == "" || strings.TrimSpace(cfg.Name) == "" {
			continue
		}
		cli := NewClient(cfg)
		reg.clients[cli.Name()] = cli
	}
	return reg
}

// DiscoverAll queries tools/list across all configured MCP servers, logging/skipping unreachable ones
// and indexing all discovered tools by their normalized FullName.
func (r *Registry) DiscoverAll(ctx context.Context) ([]Tool, map[string]error) {
	if r == nil {
		return nil, nil
	}
	r.mu.RLock()
	clients := make(map[string]*Client, len(r.clients))
	for name, cli := range r.clients {
		clients[name] = cli
	}
	r.mu.RUnlock()

	nextByTool := make(map[string]Tool)
	var all []Tool
	errs := make(map[string]error)
	for name, cli := range clients {
		tools, err := cli.DiscoverTools(ctx)
		if err != nil {
			errs[name] = err
			continue
		}
		for _, t := range tools {
			nextByTool[t.FullName] = t
			all = append(all, t)
		}
	}
	r.mu.Lock()
	r.byTool = nextByTool
	r.mu.Unlock()
	return all, errs
}

// Tools returns all discovered MCP tools (optionally filtered to read-only servers).
func (r *Registry) Tools(readOnlyOnly bool) []Tool {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []Tool
	for _, t := range r.byTool {
		if readOnlyOnly && !t.ReadOnly {
			continue
		}
		out = append(out, t)
	}
	return out
}

// Call dispatches a discovered MCP tool by FullName (mcp_<server>_<tool>).
func (r *Registry) Call(ctx context.Context, fullName string, args map[string]any, readOnlyOnly bool) (string, error) {
	if r == nil {
		return "", fmt.Errorf("mcp: registry not configured")
	}
	r.mu.RLock()
	t, ok := r.byTool[fullName]
	cli := r.clients[t.ServerName]
	r.mu.RUnlock()
	if !ok || cli == nil {
		return "", fmt.Errorf("mcp: unknown tool %q", fullName)
	}
	if readOnlyOnly && !t.ReadOnly {
		return "", fmt.Errorf("mcp: tool %q is not permitted in read-only mode", fullName)
	}
	return cli.CallTool(ctx, t.Name, args)
}

func (c *Client) ensureInitialized(ctx context.Context) {
	c.mu.RLock()
	done := c.initialized
	c.mu.RUnlock()
	if done {
		return
	}
	initPayload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      0,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo": map[string]any{
				"name":    "ghostteam",
				"version": "0.1.0",
			},
		},
	})
	if err == nil {
		if _, err := c.postRPC(ctx, initPayload); err == nil {
			notifyPayload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"method":  "notifications/initialized",
			})
			_, _ = c.postRPC(ctx, notifyPayload)
			c.mu.Lock()
			c.initialized = true
			c.mu.Unlock()
		}
	}
}

func (c *Client) postRPC(ctx context.Context, body []byte) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.cfg.BearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.BearerToken)
	}
	c.mu.RLock()
	sid := c.sessionID
	c.mu.RUnlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("mcp %s request: %w", c.cfg.Name, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if newSID := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); newSID != "" {
		c.mu.Lock()
		c.sessionID = newSID
		c.mu.Unlock()
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("mcp %s status %d: %s", c.cfg.Name, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return unwrapRPCResponse(string(raw))
}

func unwrapRPCResponse(raw string) (string, error) {
	body := strings.TrimSpace(raw)
	if strings.Contains(body, "data:") {
		for _, line := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "data:") {
				candidate := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if strings.HasPrefix(candidate, "{") {
					body = candidate
					break
				}
			}
		}
	}
	var rpc struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &rpc); err != nil {
		return body, nil
	}
	if rpc.Error != nil {
		return "", fmt.Errorf("mcp rpc error %d: %s", rpc.Error.Code, strings.TrimSpace(rpc.Error.Message))
	}
	if len(rpc.Result) == 0 {
		return body, nil
	}
	var toolRes struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rpc.Result, &toolRes); err == nil && (toolRes.IsError || len(toolRes.Content) > 0) {
		var parts []string
		for _, item := range toolRes.Content {
			if t := strings.TrimSpace(item.Text); t != "" {
				parts = append(parts, t)
			}
		}
		text := strings.Join(parts, "\n")
		if toolRes.IsError {
			if text == "" {
				text = string(rpc.Result)
			}
			return "", fmt.Errorf("mcp tool error: %s", text)
		}
		if text != "" {
			return text, nil
		}
	}
	return strings.TrimSpace(string(rpc.Result)), nil
}

// NormalizeVertexSchema converts a standard JSON Schema into the subset accepted by Vertex AI functionDeclarations.
func NormalizeVertexSchema(in map[string]any) map[string]any {
	if len(in) == 0 {
		return map[string]any{"type": "OBJECT", "properties": map[string]any{}}
	}
	out := make(map[string]any)
	switch t := in["type"].(type) {
	case string:
		out["type"] = mapSchemaType(t)
	case []any:
		for _, v := range t {
			if s, ok := v.(string); ok && !strings.EqualFold(s, "null") {
				out["type"] = mapSchemaType(s)
				break
			}
		}
	}
	if _, ok := out["type"]; !ok {
		out["type"] = "OBJECT"
	}
	if desc, ok := in["description"].(string); ok && strings.TrimSpace(desc) != "" {
		out["description"] = strings.TrimSpace(desc)
	}
	if enumVals, ok := in["enum"].([]any); ok && len(enumVals) > 0 {
		var strs []string
		for _, v := range enumVals {
			if s, ok := v.(string); ok {
				strs = append(strs, s)
			}
		}
		if len(strs) > 0 {
			out["enum"] = strs
		}
	}
	if props, ok := in["properties"].(map[string]any); ok {
		cleanProps := make(map[string]any, len(props))
		for k, v := range props {
			if sub, ok := v.(map[string]any); ok {
				cleanProps[k] = NormalizeVertexSchema(sub)
			}
		}
		out["properties"] = cleanProps
	}
	if items, ok := in["items"].(map[string]any); ok {
		out["items"] = NormalizeVertexSchema(items)
	}
	if req, ok := in["required"].([]any); ok && len(req) > 0 {
		var reqStrs []string
		for _, v := range req {
			if s, ok := v.(string); ok && s != "" {
				reqStrs = append(reqStrs, s)
			}
		}
		if len(reqStrs) > 0 {
			out["required"] = reqStrs
		}
	}
	return out
}

func mapSchemaType(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "string":
		return "STRING"
	case "integer":
		return "INTEGER"
	case "number":
		return "NUMBER"
	case "boolean":
		return "BOOLEAN"
	case "array":
		return "ARRAY"
	default:
		return "OBJECT"
	}
}

func sanitizeToken(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else if r == '-' || r == '.' || r == ' ' {
			b.WriteByte('_')
		}
	}
	res := strings.Trim(b.String(), "_")
	if res == "" {
		return "server"
	}
	return res
}
