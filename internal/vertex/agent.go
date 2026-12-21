package vertex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

var _ orchestrator.AgentLoopRunner = (*AgentRunner)(nil)

// AgentRunner executes bounded multi-turn Vertex AI function-calling loops on gemini-4-neon
// while preserving raw model turns (including thoughtSignature fields) losslessly across turns.
type AgentRunner struct {
	client *Client
}

// NewAgentRunner constructs a multi-turn tool-calling agent runner backed by keyless Vertex AI.
func NewAgentRunner(client *Client) *AgentRunner {
	return &AgentRunner{client: client}
}

// HeliumModel returns the configured fast interactive model ID (default "gemini-helium").
func (r *AgentRunner) HeliumModel() string {
	if r == nil || r.client == nil {
		return defaultHeliumModel
	}
	return r.client.cfg.Normalized().HeliumModel
}

// RunAgentLoop executes up to req.MaxTurns (default 6, hard-capped at 12) of multi-turn thinking and tool calling.
func (r *AgentRunner) RunAgentLoop(ctx context.Context, req orchestrator.AgentLoopRequest) (orchestrator.AgentLoopResult, error) {
	if r.client == nil {
		return orchestrator.AgentLoopResult{}, ErrNotConfigured
	}
	cfg := r.client.cfg.Normalized()
	if !cfg.Enabled() {
		return orchestrator.AgentLoopResult{}, ErrNotConfigured
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = cfg.NeonModel
	}
	thinking := strings.ToUpper(strings.TrimSpace(req.ThinkingLevel))
	if thinking == "" {
		thinking = "LOW"
	}
	maxTurns := req.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 6
	}
	if maxTurns > 12 {
		maxTurns = 12
	}

	decls := make([]map[string]any, 0, len(req.Tools))
	for _, t := range req.Tools {
		params := t.Parameters
		if len(params) == 0 {
			params = map[string]any{"type": "OBJECT", "properties": map[string]any{}}
		}
		decls = append(decls, map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"parameters":  params,
		})
	}

	contents := []any{
		map[string]any{
			"role":  "user",
			"parts": []map[string]any{{"text": strings.TrimSpace(req.UserPrompt)}},
		},
	}

	op := strings.TrimSpace(req.Operation)
	if op == "" {
		op = operationFromContext(ctx, "agent_turn")
	}
	fallbackModel := strings.TrimSpace(req.FallbackModel)
	callTurn := func(turnModel string, payload map[string]any) ([]byte, []rawModelPart, error) {
		runOnce := func(m string) ([]byte, []rawModelPart, error) {
			tctx := ctx
			var cancel context.CancelFunc
			if req.PerTurnTimeout > 0 {
				tctx, cancel = context.WithTimeout(ctx, req.PerTurnTimeout)
				defer cancel()
			}
			turnPayload := payload
			if !supportsThinkingLevel(m) {
				if gc, ok := payload["generationConfig"].(map[string]any); ok {
					if _, hasThinking := gc["thinkingConfig"]; hasThinking {
						cloned := make(map[string]any, len(payload))
						for k, v := range payload {
							cloned[k] = v
						}
						clonedGC := make(map[string]any, len(gc))
						for k, v := range gc {
							if k != "thinkingConfig" {
								clonedGC[k] = v
							}
						}
						cloned["generationConfig"] = clonedGC
						turnPayload = cloned
					}
				}
			}
			return r.callGenerateRaw(tctx, op, cfg, m, turnPayload)
		}
		raw, parts, err := runOnce(turnModel)
		if err != nil && fallbackModel != "" && fallbackModel != turnModel && ctx.Err() == nil {
			if r.client.log != nil {
				r.client.log.Warn("agent turn primary model failed; falling back",
					"op", op, "primary_model", turnModel, "fallback_model", fallbackModel, "err", err)
			}
			return runOnce(fallbackModel)
		}
		return raw, parts, err
	}

	var out orchestrator.AgentLoopResult
	for turn := 1; turn <= maxTurns; turn++ {
		out.TurnsUsed = turn
		compactAgentContents(contents, req.SystemPrompt, turn)
		genCfg := map[string]any{
			"temperature": 0.2,
		}
		if supportsThinkingLevel(model) {
			genCfg["thinkingConfig"] = map[string]any{"thinkingLevel": thinking}
		}
		payload := map[string]any{
			"contents":         contents,
			"generationConfig": genCfg,
		}
		if strings.TrimSpace(req.SystemPrompt) != "" {
			payload["systemInstruction"] = map[string]any{
				"parts": []map[string]any{{"text": strings.TrimSpace(req.SystemPrompt)}},
			}
		}
		if len(decls) > 0 {
			payload["tools"] = []map[string]any{{"functionDeclarations": decls}}
		}

		rawModelContent, parts, err := callTurn(model, payload)
		if err != nil {
			return out, err
		}
		if len(rawModelContent) > 0 {
			contents = append(contents, json.RawMessage(rawModelContent))
		}

		var fnCalls []struct {
			Name string
			Args map[string]any
		}
		var texts []string
		for _, p := range parts {
			if p.FunctionCall != nil && strings.TrimSpace(p.FunctionCall.Name) != "" {
				fnCalls = append(fnCalls, struct {
					Name string
					Args map[string]any
				}{
					Name: strings.TrimSpace(p.FunctionCall.Name),
					Args: p.FunctionCall.Args,
				})
				continue
			}
			if !p.Thought && strings.TrimSpace(p.Text) != "" {
				texts = append(texts, strings.TrimSpace(p.Text))
			}
		}

		if len(fnCalls) == 0 {
			out.Text = strings.TrimSpace(strings.Join(texts, "\n"))
			return out, nil
		}
		if req.Execute == nil {
			return out, fmt.Errorf("vertex agent loop: model requested tool %q without executor", fnCalls[0].Name)
		}

		responseParts := make([]map[string]any, 0, len(fnCalls)+1)
		for _, fc := range fnCalls {
			out.ToolCalls = append(out.ToolCalls, fc.Name)
			resMap, execErr := req.Execute(ctx, fc.Name, fc.Args)
			if execErr != nil {
				resMap = map[string]any{"error": execErr.Error()}
			}
			if resMap == nil {
				resMap = map[string]any{"ok": true}
			}
			responseParts = append(responseParts, map[string]any{
				"functionResponse": map[string]any{
					"name":     fc.Name,
					"response": resMap,
				},
			})
		}
		contents = append(contents, map[string]any{
			"role":  "user",
			"parts": responseParts,
		})
	}

	// If maxTurns was reached on tool calls, close the tool loop with an explicit model/user handoff
	// and disable function calling (mode=NONE) so Vertex always accepts the turn structure and
	// synthesizes a grounded final text response instead of emitting ignored functionCall parts.
	if out.Text == "" {
		compactAgentContents(contents, req.SystemPrompt, maxTurns+1)
		finalContents := append([]any(nil), contents...)
		finalContents = append(finalContents,
			map[string]any{
				"role":  "model",
				"parts": []map[string]any{{"text": "Tool inspection is complete. Preparing the final response now."}},
			},
			map[string]any{
				"role":  "user",
				"parts": []map[string]any{{"text": "Provide your complete final answer now based strictly on the tool results gathered above. Do not request any further tools."}},
			},
		)
		genCfg := map[string]any{"temperature": 0.2}
		if supportsThinkingLevel(model) {
			genCfg["thinkingConfig"] = map[string]any{"thinkingLevel": thinking}
		}
		payload := map[string]any{
			"contents":         finalContents,
			"generationConfig": genCfg,
		}
		if strings.TrimSpace(req.SystemPrompt) != "" {
			payload["systemInstruction"] = map[string]any{
				"parts": []map[string]any{{"text": strings.TrimSpace(req.SystemPrompt)}},
			}
		}
		if len(decls) > 0 {
			payload["tools"] = []map[string]any{{"functionDeclarations": decls}}
			payload["toolConfig"] = map[string]any{
				"functionCallingConfig": map[string]any{
					"mode": "NONE",
				},
			}
		}
		_, parts, err := callTurn(model, payload)
		if err != nil {
			return out, err
		}
		var texts []string
		for _, p := range parts {
			if !p.Thought && strings.TrimSpace(p.Text) != "" {
				texts = append(texts, strings.TrimSpace(p.Text))
			}
		}
		out.Text = strings.TrimSpace(strings.Join(texts, "\n"))
	}
	return out, nil
}

type rawModelPart struct {
	Text         string `json:"text,omitempty"`
	Thought      bool   `json:"thought,omitempty"`
	FunctionCall *struct {
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"functionCall,omitempty"`
}

const (
	compactionTurnThreshold       = 6
	compactionTokenThreshold      = 60000
	compactionKeepRecentToolTurns = 2
	compactionMaxSummaryChars     = 600
)

// estimatePromptTokens returns a deterministic ~4 chars/token estimate for systemInstruction + contents.
func estimatePromptTokens(systemPrompt string, contents []any) int {
	totalBytes := len(systemPrompt)
	if b, err := json.Marshal(contents); err == nil {
		totalBytes += len(b)
	}
	return (totalBytes + 3) / 4
}

// compactAgentContents deterministically compacts older functionResponse payloads in contents
// once the loop exceeds compactionTurnThreshold turns or compactionTokenThreshold estimated tokens.
// It always preserves contents[0] (initial user prompt), model turns (including thoughtSignature),
// and the most recent compactionKeepRecentToolTurns tool-response turns verbatim.
func compactAgentContents(contents []any, systemPrompt string, turn int) {
	if len(contents) <= 1 {
		return
	}
	var toolTurnIndices []int
	for i := 1; i < len(contents); i++ {
		if isToolResponseTurn(contents[i]) {
			toolTurnIndices = append(toolTurnIndices, i)
		}
	}
	if len(toolTurnIndices) <= compactionKeepRecentToolTurns {
		return
	}
	if turn <= compactionTurnThreshold && estimatePromptTokens(systemPrompt, contents) <= compactionTokenThreshold {
		return
	}
	cutoff := len(toolTurnIndices) - compactionKeepRecentToolTurns
	for _, idx := range toolTurnIndices[:cutoff] {
		m, ok := contents[idx].(map[string]any)
		if !ok {
			continue
		}
		parts, ok := m["parts"].([]map[string]any)
		if !ok {
			continue
		}
		for _, p := range parts {
			fr, ok := p["functionResponse"].(map[string]any)
			if !ok {
				continue
			}
			toolName, _ := fr["name"].(string)
			resp, _ := fr["response"].(map[string]any)
			fr["response"] = compactFunctionResponse(toolName, resp)
		}
	}
}

func isToolResponseTurn(entry any) bool {
	m, ok := entry.(map[string]any)
	if !ok {
		return false
	}
	parts, ok := m["parts"].([]map[string]any)
	if !ok {
		return false
	}
	for _, p := range parts {
		if _, hasFR := p["functionResponse"]; hasFR {
			return true
		}
	}
	return false
}

func compactFunctionResponse(toolName string, resp map[string]any) map[string]any {
	if resp == nil {
		return map[string]any{
			"compacted": true,
			"tool":      toolName,
			"status":    "ok",
		}
	}
	if compacted, _ := resp["compacted"].(bool); compacted {
		return resp
	}
	status := "ok"
	if errVal, ok := resp["error"]; ok && errVal != nil && strings.TrimSpace(fmt.Sprint(errVal)) != "" {
		status = "error"
	}
	out := map[string]any{
		"compacted": true,
		"tool":      toolName,
		"status":    status,
	}
	keyFields := []string{
		"slug", "path", "repo", "number", "id", "goal_id", "task_id",
		"title", "url", "revision_sha", "provider", "query", "error",
	}
	var summaryParts []string
	for _, k := range keyFields {
		v, ok := resp[k]
		if !ok || v == nil {
			continue
		}
		s := strings.TrimSpace(fmt.Sprint(v))
		if s == "" {
			continue
		}
		s = truncateCompactedRunes(s, 120)
		out[k] = s
		summaryParts = append(summaryParts, fmt.Sprintf("%s=%s", k, s))
	}
	rawBytes, _ := json.Marshal(resp)
	snippet := strings.TrimSpace(string(rawBytes))
	prefix := ""
	if len(summaryParts) > 0 {
		prefix = strings.Join(summaryParts, ", ") + " | "
	}
	remaining := compactionMaxSummaryChars - len([]rune(prefix))
	if remaining < 80 {
		remaining = 80
	}
	out["summary"] = truncateCompactedRunes(prefix+truncateCompactedRunes(snippet, remaining), compactionMaxSummaryChars)
	return out
}

func truncateCompactedRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func (r *AgentRunner) callGenerateRaw(ctx context.Context, op string, cfg Config, model string, payload map[string]any) (json.RawMessage, []rawModelPart, error) {
	if strings.TrimSpace(op) == "" {
		op = "agent_turn"
	}
	endpoint, authHeader, apiKeyHeader, err := r.client.resolveEndpoint(ctx, cfg, model)
	if err != nil {
		return nil, nil, err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if authHeader != "" {
		httpReq.Header.Set("Authorization", authHeader)
	}
	if apiKeyHeader != "" {
		httpReq.Header.Set("x-goog-api-key", apiKeyHeader)
	}
	start := time.Now()
	resp, err := r.client.http.Do(httpReq)
	if err != nil {
		retErr := fmt.Errorf("vertex agent loop request: %w", err)
		r.client.recordLLM(op, model, "", start, usageMetadata{}, retErr)
		return nil, nil, retErr
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		r.client.recordLLM(op, model, "", start, usageMetadata{}, err)
		return nil, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retErr := fmt.Errorf("vertex agent loop status %d: %s", resp.StatusCode, strings.TrimSpace(string(rawResp)))
		r.client.recordLLM(op, model, "", start, usageMetadata{}, retErr)
		return nil, nil, retErr
	}
	var parsed struct {
		Candidates []struct {
			Content json.RawMessage `json:"content"`
		} `json:"candidates"`
		UsageMetadata usageMetadata `json:"usageMetadata"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		retErr := fmt.Errorf("vertex agent loop decode: %w", err)
		r.client.recordLLM(op, model, "", start, parsed.UsageMetadata, retErr)
		return nil, nil, retErr
	}
	if len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content) == 0 {
		retErr := fmt.Errorf("vertex agent loop returned empty candidates")
		r.client.recordLLM(op, model, "", start, parsed.UsageMetadata, retErr)
		return nil, nil, retErr
	}
	var contentObj struct {
		Parts []rawModelPart `json:"parts"`
	}
	if err := json.Unmarshal(parsed.Candidates[0].Content, &contentObj); err != nil {
		retErr := fmt.Errorf("vertex agent loop parts decode: %w", err)
		r.client.recordLLM(op, model, "", start, parsed.UsageMetadata, retErr)
		return nil, nil, retErr
	}
	r.client.recordLLM(op, model, "", start, parsed.UsageMetadata, nil)
	return parsed.Candidates[0].Content, contentObj.Parts, nil
}
