package orchestrator

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

const (
	modelRadarStateKey               = "model_radar_state"
	modelRadarInterval               = 24 * time.Hour
	defaultOfficialVertexReleaseFeed = "https://cloud.google.com/feeds/vertex-ai-release-notes.xml"
	modelRadarMaxFeedBytes           = 512 << 10
	modelRadarMaxSmokeTestsPerSweep  = 3
	modelRadarMaxProbeFailures       = 3
)

var xmlTagStripRE = regexp.MustCompile(`<[^>]+>`)

type modelRadarState struct {
	LastCheckedAt   time.Time            `json:"last_checked_at"`
	KnownModels     map[string]string    `json:"known_models,omitempty"`
	EvaluatedModels map[string]time.Time `json:"evaluated_models,omitempty"`
	FailedProbes    map[string]int       `json:"failed_probes,omitempty"`
}

// isUpgradeCandidateModel filters Tier-1 catalog entries down to GA flagship reasoning models
// distinct from the currently active model, skipping specialized image, TTS, transcription, or decision models.
func isUpgradeCandidateModel(m PublisherModel, activeModel string) bool {
	id := strings.ToLower(strings.TrimSpace(m.ID))
	if id == "" || strings.EqualFold(id, strings.TrimSpace(activeModel)) {
		return false
	}
	if !strings.HasPrefix(id, "gemini-") {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(m.LaunchStage), "GA") {
		return false
	}
	for _, excluded := range []string{"image", "tts", "transcribe", "translate", "embedding", "decision", "live", "flash-lite", "nano", "vision"} {
		if strings.Contains(id, excluded) {
			return false
		}
	}
	for _, flagship := range []string{"helium", "neon", "carbon", "hydrogen", "argon", "pro", "ultra", "gemini-4", "gemini-5", "gemini-3"} {
		if strings.Contains(id, flagship) {
			return true
		}
	}
	return false
}

// RunModelRadarSweep checks authenticated provider model catalogs (Tier 1 ground truth) at most once per 24h.
// On first run it seeds the baseline catalog at $0 LLM spend. On subsequent sweeps it smoke-tests any newly GA
// flagship model directly against the project, enriches with official release notes over a strict HTTPS allowlist,
// and queues a deduplicated Inbox evaluation task for managed repositories.
func (o *Orchestrator) RunModelRadarSweep(ctx context.Context, now time.Time) (int, error) {
	if o == nil || o.modelCatalog == nil {
		return 0, nil
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return 0, err
	} else if paused {
		return 0, policy.ErrSystemPaused
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var st modelRadarState
	if raw, exists, err := o.store.GetRuntimeValue(ctx, modelRadarStateKey); err == nil && exists && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &st)
	}
	if !st.LastCheckedAt.IsZero() && now.Sub(st.LastCheckedAt) < modelRadarInterval {
		return 0, nil
	}
	if st.KnownModels == nil {
		st.KnownModels = make(map[string]string)
	}
	if st.EvaluatedModels == nil {
		st.EvaluatedModels = make(map[string]time.Time)
	}
	if st.FailedProbes == nil {
		st.FailedProbes = make(map[string]int)
	}

	catalog, err := o.modelCatalog.ListPublisherModels(ctx)
	if err != nil {
		return 0, err
	}
	if len(catalog) == 0 {
		return 0, nil
	}

	// First run baseline seed: record existing catalog cleanly with zero alert spam and $0 LLM spend.
	if len(st.KnownModels) == 0 {
		for _, m := range catalog {
			if id := strings.TrimSpace(m.ID); id != "" {
				st.KnownModels[id] = strings.ToUpper(strings.TrimSpace(m.LaunchStage))
			}
		}
		st.LastCheckedAt = now.UTC()
		o.saveModelRadarState(ctx, st)
		o.log.Info("model radar seeded baseline catalog", "models", len(st.KnownModels))
		return 0, nil
	}

	activeModel := strings.TrimSpace(o.modelCatalog.ActiveModel())
	var candidates []PublisherModel
	for _, m := range catalog {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		prevStage, known := st.KnownModels[id]
		stage := strings.ToUpper(strings.TrimSpace(m.LaunchStage))
		// Detect either brand-new models or a previously preview model promoted to GA.
		if known && strings.EqualFold(prevStage, stage) {
			continue
		}
		if !isUpgradeCandidateModel(m, activeModel) {
			st.KnownModels[id] = stage
			continue
		}
		if _, alreadyEvaluated := st.EvaluatedModels[id]; alreadyEvaluated {
			st.KnownModels[id] = stage
			continue
		}
		candidates = append(candidates, m)
	}

	sort.Slice(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })

	var primaryAdminID int64
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		primaryAdminID = admins[0].TelegramID
	}

	queued := 0
	probed := 0
	for _, m := range candidates {
		if probed >= modelRadarMaxSmokeTestsPerSweep {
			break
		}
		probed++
		probe := o.modelCatalog.SmokeTestModel(ctx, m.ID)
		if !probe.OK {
			st.FailedProbes[m.ID]++
			o.log.Warn("model radar smoke test failed; deferring evaluation", "model", m.ID, "attempts", st.FailedProbes[m.ID], "err", probe.Error)
			if st.FailedProbes[m.ID] >= modelRadarMaxProbeFailures {
				st.KnownModels[m.ID] = strings.ToUpper(strings.TrimSpace(m.LaunchStage))
			}
			continue
		}

		releaseNote := o.fetchOfficialReleaseNotesExcerpt(ctx, m.ID)
		var repos []string
		if o.wl != nil {
			for _, r := range o.wl.SelfImproveRepos {
				if clean := strings.TrimSpace(r); clean != "" {
					repos = append(repos, clean)
				}
			}
		}
		if len(repos) == 0 {
			repos = o.allowedGitHubIssueRepos()
		}
		reposLine := "all managed repositories"
		if len(repos) > 0 {
			reposLine = strings.Join(repos, ", ")
		}

		evalCount, _ := o.store.CountGoldenEvalTasks(ctx)
		var desc strings.Builder
		fmt.Fprintf(&desc, "Tier-1 Vertex AI Model Garden verified a newly available GA model: %s (launch stage: %s).\n", m.ID, m.LaunchStage)
		fmt.Fprintf(&desc, "Live 1-token smoke test passed on this project: latency=%dms, thinkingConfig(HIGH)=%v, current active model=%s.\n", probe.LatencyMS, probe.ThinkingOK, activeModel)
		fmt.Fprintf(&desc, "Verified Harbor golden eval dataset currently contains %d scrubbed benchmark tasks (export via `ghostteam export-evals --out ./evals.jsonl`).\n", evalCount)
		if releaseNote != "" {
			fmt.Fprintf(&desc, "\nOfficial Vertex AI release notes excerpt:\n%s\n", releaseNote)
		}
		fmt.Fprintf(&desc, "\nRequired evaluation steps across %s:\n", reposLine)
		fmt.Fprintf(&desc, "1) Use read_github_repo_file to locate hardcoded model constants, model-family conditionals (for example thinkingConfig guards), and worker defaults in each managed repository.\n")
		fmt.Fprintf(&desc, "2) Benchmark %s against %s on the %d verified Harbor golden eval tasks (exported via `ghostteam export-evals`) and compare accuracy, latency, token pricing, and breaking-change risk in a net-positive vs net-negative trade-off table.\n", m.ID, activeModel, evalCount)
		fmt.Fprintf(&desc, "3) For each repository where upgrading is clearly net-positive, open a well-scoped GitHub Issue with the verified smoke-test evidence and upgrade plan (never mutate production runtime secrets or whitelist.json silently).\n")

		_, created, sErr := o.ScheduleInboxTask(ctx, InboxTaskRequest{
			Title:       fmt.Sprintf("[inbox] Evaluate official model upgrade to %s", m.ID),
			Description: desc.String(),
			SourceRef:   "model_radar:" + strings.ToLower(m.ID),
			Priority:    20,
			OwnerUserID: primaryAdminID,
		})
		if sErr != nil {
			o.log.Warn("model radar failed queueing inbox evaluation task", "model", m.ID, "err", sErr)
			continue
		}

		st.KnownModels[m.ID] = strings.ToUpper(strings.TrimSpace(m.LaunchStage))
		st.EvaluatedModels[m.ID] = now.UTC()
		delete(st.FailedProbes, m.ID)
		if created {
			queued++
			o.notifyAdminsHTML(ctx, fmt.Sprintf(
				"<b>New Official Model Verified on Vertex AI</b>\n• Model: <code>%s</code> (%s)\n• Active model: <code>%s</code>\n• Smoke test: <code>HTTP 200</code> in %dms | thinking HIGH: <code>%v</code>\n• Queued an Inbox evaluation task across managed repos.",
				html.EscapeString(m.ID),
				html.EscapeString(m.LaunchStage),
				html.EscapeString(activeModel),
				probe.LatencyMS,
				probe.ThinkingOK,
			))
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				ActorID:    primaryAdminID,
				AgentRole:  string(config.RoleScout),
				EventType:  "model_radar_verified",
				BeforeText: fmt.Sprintf("active=%s", activeModel),
				AfterText:  fmt.Sprintf("Verified %s (%s) via Tier-1 API (latency=%dms, thinking=%v) and queued evaluation across %s", m.ID, m.LaunchStage, probe.LatencyMS, probe.ThinkingOK, reposLine),
				Decision:   "queued_model_eval:" + m.ID,
			})
		}
	}

	st.LastCheckedAt = now.UTC()
	o.saveModelRadarState(ctx, st)
	return queued, nil
}

func (o *Orchestrator) saveModelRadarState(ctx context.Context, st modelRadarState) {
	if b, err := json.Marshal(st); err == nil {
		_ = o.store.SetRuntimeValue(ctx, modelRadarStateKey, string(b))
	}
}

// fetchOfficialReleaseNotesExcerpt fetches the hardcoded official Vertex AI Atom release notes feed
// over HTTPS with cross-domain redirects blocked fail-closed and extracts matching entries for modelID.
func (o *Orchestrator) fetchOfficialReleaseNotesExcerpt(ctx context.Context, modelID string) string {
	feedURL := strings.TrimSpace(o.modelRadarFeedURL)
	if feedURL == "" {
		feedURL = defaultOfficialVertexReleaseFeed
	}
	u, err := url.Parse(feedURL)
	if err != nil || u.Host == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	isLoopback := host == "127.0.0.1" || host == "localhost"
	if !isLoopback && (u.Scheme != "https" || host != "cloud.google.com") {
		return ""
	}

	hc := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 2 {
				return errors.New("too many redirects")
			}
			rHost := strings.ToLower(req.URL.Hostname())
			if !strings.EqualFold(rHost, host) {
				return errors.New("cross-host redirect blocked")
			}
			if !isLoopback && req.URL.Scheme != "https" {
				return errors.New("https downgrade blocked")
			}
			return nil
		},
	}

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, feedURL, nil)
	if err != nil {
		return ""
	}
	resp, err := hc.Do(req)
	if err != nil {
		return ""
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, modelRadarMaxFeedBytes))
	if err != nil {
		return ""
	}

	var feed struct {
		Entries []struct {
			Title   string `xml:"title"`
			Updated string `xml:"updated"`
			Summary string `xml:"summary"`
			Content string `xml:"content"`
		} `xml:"entry"`
	}
	if err := xml.Unmarshal(raw, &feed); err != nil {
		return ""
	}

	needleID := strings.ToLower(strings.TrimSpace(modelID))
	needleSpaced := strings.ReplaceAll(needleID, "-", " ")
	var matches []string
	for _, e := range feed.Entries {
		body := strings.TrimSpace(e.Summary)
		if body == "" {
			body = strings.TrimSpace(e.Content)
		}
		plain := strings.Join(strings.Fields(html.UnescapeString(xmlTagStripRE.ReplaceAllString(e.Title+" "+body, " "))), " ")
		low := strings.ToLower(plain)
		if strings.Contains(low, needleID) || (needleSpaced != "" && strings.Contains(low, needleSpaced)) {
			updated := strings.TrimSpace(e.Updated)
			if len(updated) > 10 {
				updated = updated[:10]
			}
			matches = append(matches, fmt.Sprintf("- [%s] %s", updated, truncateRunes(plain, 320)))
			if len(matches) >= 2 {
				break
			}
		}
	}
	return strings.Join(matches, "\n")
}
