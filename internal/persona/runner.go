package persona

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	defaultPerCallTimeout = 180 * time.Second
	defaultMaxAttempts    = 2
	defaultRetryBackoff   = 250 * time.Millisecond
)

// Runner executes blind parallel persona panels with strict per-call isolation,
// bounded timeouts, transient retries, and fail-closed JSON validation.
type Runner struct {
	Caller         Caller
	PerCallTimeout time.Duration
	MaxAttempts    int
	RetryBackoff   time.Duration
}

// NewRunner creates a Runner with production fail-closed defaults.
func NewRunner(caller Caller) *Runner {
	return &Runner{
		Caller:         caller,
		PerCallTimeout: defaultPerCallTimeout,
		MaxAttempts:    defaultMaxAttempts,
		RetryBackoff:   defaultRetryBackoff,
	}
}

// Evaluate fans out one isolated LLM call per Spec concurrently, validates every JSON vote,
// and computes the deterministic QuorumPolicy outcome in Go.
func (r *Runner) Evaluate(ctx context.Context, specs []Spec, sharedEvidence string, policy QuorumPolicy) (Outcome, error) {
	if r == nil || r.Caller == nil {
		return Outcome{}, errors.New("persona: caller not configured")
	}
	if len(specs) == 0 {
		return EvaluateQuorum(nil, nil, policy), nil
	}

	timeout := r.PerCallTimeout
	if timeout <= 0 {
		timeout = defaultPerCallTimeout
	}
	maxAttempts := r.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultMaxAttempts
	}
	backoff := r.RetryBackoff
	if backoff <= 0 {
		backoff = defaultRetryBackoff
	}

	votes := make([]Vote, len(specs))
	errs := make([]error, len(specs))

	var wg sync.WaitGroup
	for i, sp := range specs {
		wg.Add(1)
		go func(idx int, spec Spec) {
			defer wg.Done()
			userPrompt := sharedEvidence
			if spec.BuildEvidence != nil {
				userPrompt = spec.BuildEvidence(spec.ID)
			}
			op := strings.TrimSpace(spec.Operation)
			if op == "" {
				op = "persona:" + strings.TrimSpace(spec.ID)
			}
			req := InvokeRequest{
				Operation:     op,
				Model:         strings.TrimSpace(spec.Model),
				ThinkingLevel: strings.TrimSpace(spec.ThinkingLevel),
				SystemPrompt:  spec.SystemPrompt,
				UserPrompt:    userPrompt,
				JSONMode:      true,
			}

			var lastErr error
			for attempt := 0; attempt < maxAttempts; attempt++ {
				if ctx.Err() != nil {
					lastErr = ctx.Err()
					break
				}
				callCtx, cancel := context.WithTimeout(ctx, timeout)
				raw, callErr := r.Caller.InvokePersona(callCtx, req)
				cancel()
				if callErr != nil {
					lastErr = callErr
					if attempt+1 < maxAttempts && ctx.Err() == nil && !errors.Is(callErr, context.Canceled) {
						select {
						case <-time.After(backoff * time.Duration(attempt+1)):
						case <-ctx.Done():
							lastErr = ctx.Err()
						}
						continue
					}
					break
				}
				v, parseErr := ParseVoteJSON(spec, raw)
				if parseErr != nil {
					// Malformed JSON is non-transient; fail closed immediately with persona attribution.
					lastErr = parseErr
					break
				}
				votes[idx] = v
				lastErr = nil
				break
			}
			if lastErr != nil {
				errs[idx] = fmt.Errorf("blind persona %s failed: %w", spec.ID, lastErr)
				votes[idx] = Vote{
					PersonaID:   spec.ID,
					DisplayName: displayNameOrID(spec),
					Err:         errs[idx],
				}
			}
		}(i, sp)
	}
	wg.Wait()

	var healthySpecs []Spec
	var healthyVotes []Vote
	for i, err := range errs {
		if err != nil {
			if !policy.AllowPartialVotes || specs[i].Blocking {
				return Outcome{}, err
			}
			continue
		}
		healthySpecs = append(healthySpecs, specs[i])
		healthyVotes = append(healthyVotes, votes[i])
	}
	if len(healthyVotes) == 0 {
		return Outcome{}, errors.New("persona: all blind personas failed")
	}
	return EvaluateQuorum(healthySpecs, healthyVotes, policy), nil
}

// ParseVoteJSON parses a raw LLM JSON string (with optional markdown code fences) into a normalized Vote.
func ParseVoteJSON(spec Spec, raw string) (Vote, error) {
	cleaned := stripCodeFence(raw)
	if cleaned == "" {
		return Vote{}, fmt.Errorf("empty JSON response for %s", spec.ID)
	}
	var parsed struct {
		Score              *float64 `json:"score"`
		Verdict            string   `json:"verdict"`
		Veto               bool     `json:"veto"`
		Findings           string   `json:"findings"`
		Critique           string   `json:"critique"`
		FixSuggestions     string   `json:"fix_suggestions"`
		NeedsHumanDecision bool     `json:"needs_human_decision"`
		DecisionQuestion   string   `json:"decision_question"`
		DecisionOptions    []string `json:"decision_options"`
	}
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		return Vote{}, fmt.Errorf("parse %s verdict JSON: %w", spec.ID, err)
	}
	if parsed.Score == nil {
		return Vote{}, fmt.Errorf("parse %s verdict JSON: missing required score field", spec.ID)
	}
	score := *parsed.Score
	if score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}

	findings := strings.TrimSpace(parsed.Findings)
	if findings == "" {
		findings = strings.TrimSpace(parsed.Critique)
	}

	verdict := strings.ToLower(strings.TrimSpace(parsed.Verdict))
	if parsed.Veto {
		verdict = "reject"
	} else if verdict == "" {
		if score >= defaultMinPassScore {
			verdict = "approve"
		} else {
			verdict = "request_changes"
		}
	}

	var cleanOpts []string
	for _, opt := range parsed.DecisionOptions {
		if t := strings.TrimSpace(opt); t != "" {
			cleanOpts = append(cleanOpts, t)
		}
	}

	return Vote{
		PersonaID:          strings.TrimSpace(spec.ID),
		DisplayName:        displayNameOrID(spec),
		Score:              score,
		Verdict:            verdict,
		Veto:               parsed.Veto || verdict == "reject",
		Findings:           findings,
		FixSuggestions:     strings.TrimSpace(parsed.FixSuggestions),
		NeedsHumanDecision: parsed.NeedsHumanDecision,
		DecisionQuestion:   strings.TrimSpace(parsed.DecisionQuestion),
		DecisionOptions:    cleanOpts,
	}, nil
}

func displayNameOrID(spec Spec) string {
	if dn := strings.TrimSpace(spec.DisplayName); dn != "" {
		return dn
	}
	return strings.TrimSpace(spec.ID)
}

func stripCodeFence(s string) string {
	t := strings.TrimSpace(s)
	if strings.HasPrefix(t, "```") {
		if nl := strings.IndexByte(t, '\n'); nl >= 0 {
			t = t[nl+1:]
		}
		t = strings.TrimSuffix(strings.TrimSpace(t), "```")
	}
	return strings.TrimSpace(t)
}
