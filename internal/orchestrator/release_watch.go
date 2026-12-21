package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/gcpauth"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

const (
	releaseWatchStateKey         = "release_watch_state"
	releaseWatchInterval         = 30 * time.Minute
	releaseWatchdogCheckInterval = 2 * time.Minute
	releaseWatchdogWindow        = 15 * time.Minute
	releaseWatchDefaultSoakH     = 24
	releaseWatchMaxBytes         = 1 << 20 // 1 MiB cap for telemetry JSON
	releaseWatchDefaultGCSAPI    = "https://storage.googleapis.com"
	releaseWatchLogToolTail      = 60
)

type releasePromotionWatchdog struct {
	Name               string    `json:"name"`
	Repo               string    `json:"repo"`
	TargetVersionTag   string    `json:"target_version_tag"`
	TargetRevision     string    `json:"target_revision"`
	TargetSHA          string    `json:"target_sha"`
	PrevProdRevision   string    `json:"prev_prod_revision"`
	PrevProdSHA        string    `json:"prev_prod_sha,omitempty"`
	ProdHealthURL      string    `json:"prod_health_url"`
	PromoteURL         string    `json:"promote_url"`
	StartedAt          time.Time `json:"started_at"`
	WatchUntil         time.Time `json:"watch_until"`
	LastProbedAt       time.Time `json:"last_probed_at,omitempty"`
	ObservedTargetLive bool      `json:"observed_target_live"`
	ConsecutiveFails   int       `json:"consecutive_fails"`
	RollbackTriggered  bool      `json:"rollback_triggered"`
}

type releaseWatchState struct {
	LastCheckedAt   time.Time                            `json:"last_checked_at"`
	ReadyAlerted    map[string]time.Time                 `json:"ready_alerted,omitempty"`
	AnomalyAlerted  map[string]time.Time                 `json:"anomaly_alerted,omitempty"`
	LastVersionTag  map[string]string                    `json:"last_version_tag,omitempty"`
	ActiveWatchdogs map[string]*releasePromotionWatchdog `json:"active_watchdogs,omitempty"`
}

// RollbackSafetyAssessment reports whether promoting base->head is deterministically rollback-safe.
type RollbackSafetyAssessment struct {
	Safe    bool     `json:"safe"`
	BaseSHA string   `json:"base_sha,omitempty"`
	Reasons []string `json:"reasons,omitempty"`
}

type commitComparer interface {
	CompareCommits(ctx context.Context, owner, repo, base, head string) (builder.CommitCompareSnapshot, error)
}

type shadowTelemetryPayload struct {
	App             string         `json:"app"`
	Channel         string         `json:"channel"`
	Service         string         `json:"service"`
	CollectedAtUTC  string         `json:"collected_at_utc"`
	HealthReachable bool           `json:"health_reachable"`
	Health          map[string]any `json:"health"`
	GitRevision     string         `json:"git_revision"`
	DeployedRelease struct {
		Version     string `json:"version"`
		SHA         string `json:"sha"`
		SHA256      string `json:"sha256"`
		PublishedAt string `json:"published_at"`
	} `json:"deployed_release"`
	Systemd struct {
		ActiveState   string `json:"active_state"`
		SubState      string `json:"sub_state"`
		MainPID       int    `json:"main_pid"`
		Restarts      int    `json:"restarts"`
		UptimeSeconds int64  `json:"uptime_seconds"`
	} `json:"systemd"`
	LogSummary struct {
		TotalLines   int      `json:"total_lines"`
		WarnLines    int      `json:"warn_lines"`
		ErrorLines   int      `json:"error_lines"`
		RecentErrors []string `json:"recent_errors"`
	} `json:"log_summary"`
	LogTail []string `json:"log_tail"`
}

// ReleaseReadinessReport summarizes read-only shadow telemetry and prod health for a managed repository.
type ReleaseReadinessReport struct {
	Name             string         `json:"name"`
	Repo             string         `json:"repo"`
	ShadowRevision   string         `json:"shadow_revision"`
	ShadowSHA        string         `json:"shadow_sha,omitempty"`
	ShadowVersion    string         `json:"shadow_version,omitempty"`
	ProdRevision     string         `json:"prod_revision,omitempty"`
	ProdBuildVersion string         `json:"prod_build_version,omitempty"`
	ProdStatus       string         `json:"prod_status,omitempty"`
	ProdUptimeHours  float64        `json:"prod_uptime_hours,omitempty"`
	ShadowHealthy    bool           `json:"shadow_healthy"`
	ShadowActive     string         `json:"shadow_active_state"`
	SoakHours        float64        `json:"soak_hours"`
	MinSoakHours     int            `json:"min_soak_hours"`
	Restarts         int            `json:"restarts"`
	WarnLines        int            `json:"warn_lines"`
	ErrorLines       int            `json:"error_lines"`
	RecentErrors     []string       `json:"recent_errors,omitempty"`
	AheadOfProd      bool           `json:"ahead_of_prod"`
	ReadyToPromote   bool           `json:"ready_to_promote"`
	Reason           string         `json:"reason"`
	CollectedAtUTC   string         `json:"collected_at_utc,omitempty"`
	PromoteURL       string         `json:"promote_url,omitempty"`
	ShadowHealth     map[string]any `json:"shadow_health,omitempty"`
	LogTail          []string       `json:"log_tail,omitempty"`
	Error            string         `json:"error,omitempty"`
}

// PromoteReleaseMeta holds structured metadata for an approval-gated promote-prod.yml dispatch.
type PromoteReleaseMeta struct {
	Name           string  `json:"name"`
	Repo           string  `json:"repo"`
	ShadowRevision string  `json:"shadow_revision"`
	ShadowSHA      string  `json:"shadow_sha,omitempty"`
	ProdRevision   string  `json:"prod_revision,omitempty"`
	VersionTag     string  `json:"version_tag"`
	SoakHours      float64 `json:"soak_hours"`
	PromoteURL     string  `json:"promote_url,omitempty"`
}

type workflowDispatcher interface {
	DispatchWorkflow(ctx context.Context, owner, repo, workflowFile, ref string, inputs map[string]string) error
}

func (o *Orchestrator) releaseWatchTokenProvider() gcpauth.TokenSource {
	if o != nil && o.releaseWatchTokens != nil {
		return o.releaseWatchTokens
	}
	return gcpauth.NewMetadataTokenProvider()
}

func (o *Orchestrator) releaseWatchHTTPClient() *http.Client {
	if o != nil && o.releaseWatchHTTP != nil {
		return o.releaseWatchHTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func parseGCSURI(raw string) (bucket, object string, err error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "gs://") {
		return "", "", fmt.Errorf("telemetry_gcs_uri must start with gs://")
	}
	rest := strings.TrimPrefix(trimmed, "gs://")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", "", fmt.Errorf("invalid gs:// URI %q", raw)
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), nil
}

func (o *Orchestrator) fetchShadowTelemetry(ctx context.Context, gcsURI string) (shadowTelemetryPayload, error) {
	var payload shadowTelemetryPayload
	bucket, object, err := parseGCSURI(gcsURI)
	if err != nil {
		return payload, err
	}
	tok, err := o.releaseWatchTokenProvider().Token(ctx)
	if err != nil {
		return payload, fmt.Errorf("fetch gcp token: %w", err)
	}
	baseURL := strings.TrimRight(strings.TrimSpace(o.releaseWatchGCSBaseURL), "/")
	if baseURL == "" {
		baseURL = releaseWatchDefaultGCSAPI
	}
	reqURL := fmt.Sprintf("%s/storage/v1/b/%s/o/%s?alt=media", baseURL, url.PathEscape(bucket), url.PathEscape(object))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return payload, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := o.releaseWatchHTTPClient().Do(req)
	if err != nil {
		return payload, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return payload, fmt.Errorf("gcs fetch %s returned HTTP %d", object, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, releaseWatchMaxBytes))
	if err != nil {
		return payload, err
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return payload, fmt.Errorf("decode telemetry json: %w", err)
	}
	return payload, nil
}

func (o *Orchestrator) fetchProdHealth(ctx context.Context, healthURL string) (map[string]any, error) {
	u := strings.TrimSpace(healthURL)
	if u == "" {
		return nil, nil
	}
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return nil, fmt.Errorf("invalid prod_health_url %q", u)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := o.releaseWatchHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("prod healthz HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func boolFieldOrTrue(m map[string]any, key string) bool {
	if m == nil {
		return true
	}
	v, ok := m[key]
	if !ok {
		return true
	}
	b, ok := v.(bool)
	return !ok || b
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func floatField(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	if f, ok := m[key].(float64); ok {
		return f
	}
	return 0
}

func (o *Orchestrator) inspectReleaseWatch(ctx context.Context, w config.ReleaseWatchConfig, includeLogs bool) ReleaseReadinessReport {
	minSoak := w.MinSoakHours
	if minSoak <= 0 {
		minSoak = releaseWatchDefaultSoakH
	}
	repo := normalizeRepoSlug(w.Repo)
	name := strings.TrimSpace(w.Name)
	if name == "" {
		name = repo
	}
	rep := ReleaseReadinessReport{
		Name:         name,
		Repo:         repo,
		MinSoakHours: minSoak,
	}
	if repo != "" {
		rep.PromoteURL = fmt.Sprintf("https://github.com/%s/actions/workflows/promote-prod.yml", repo)
	}

	shadow, err := o.fetchShadowTelemetry(ctx, w.TelemetryGCSURI)
	if err != nil {
		rep.Error = err.Error()
		rep.Reason = "shadow telemetry unavailable"
		return rep
	}

	shadowRev := strings.TrimSpace(shadow.GitRevision)
	if shadowRev == "" || shadowRev == "dev" || shadowRev == "unknown" {
		if len(shadow.DeployedRelease.SHA) >= 8 {
			shadowRev = shadow.DeployedRelease.SHA[:8]
		}
	}
	rep.ShadowRevision = shadowRev
	rep.ShadowSHA = strings.TrimSpace(shadow.DeployedRelease.SHA)
	rep.ShadowVersion = strings.TrimSpace(shadow.DeployedRelease.Version)
	rep.ShadowActive = strings.TrimSpace(shadow.Systemd.ActiveState)
	rep.SoakHours = float64(shadow.Systemd.UptimeSeconds) / 3600.0
	rep.Restarts = shadow.Systemd.Restarts
	rep.WarnLines = shadow.LogSummary.WarnLines
	rep.ErrorLines = shadow.LogSummary.ErrorLines
	rep.RecentErrors = shadow.LogSummary.RecentErrors
	rep.CollectedAtUTC = strings.TrimSpace(shadow.CollectedAtUTC)
	rep.ShadowHealth = shadow.Health
	if includeLogs && len(shadow.LogTail) > 0 {
		start := len(shadow.LogTail) - releaseWatchLogToolTail
		if start < 0 {
			start = 0
		}
		rep.LogTail = shadow.LogTail[start:]
	}

	healthStatus := strings.ToLower(stringField(shadow.Health, "status"))
	hledgerOK := boolFieldOrTrue(shadow.Health, "hledger_strict_ok") && boolFieldOrTrue(shadow.Health, "hledger_strict_verified")
	withinCent := boolFieldOrTrue(shadow.Health, "within_one_cent")
	sqliteOK := boolFieldOrTrue(shadow.Health, "sqlite_wal_ok")
	rep.ShadowHealthy = shadow.HealthReachable &&
		strings.EqualFold(rep.ShadowActive, "active") &&
		(healthStatus == "ok" || healthStatus == "ready") &&
		hledgerOK &&
		withinCent &&
		sqliteOK &&
		rep.Restarts == 0

	if w.ProdHealthURL != "" {
		if prod, pErr := o.fetchProdHealth(ctx, w.ProdHealthURL); pErr == nil && prod != nil {
			rep.ProdRevision = stringField(prod, "git_revision")
			rep.ProdBuildVersion = stringField(prod, "build_version")
			rep.ProdStatus = stringField(prod, "status")
			if up := floatField(prod, "uptime_seconds"); up > 0 {
				rep.ProdUptimeHours = up / 3600.0
			}
		}
	}

	rep.AheadOfProd = rep.ShadowRevision != "" && rep.ShadowRevision != "unknown" && rep.ShadowRevision != "dev" &&
		(rep.ProdRevision == "" || !sameGitRevision(rep.ProdRevision, rep.ShadowRevision))

	switch {
	case !rep.ShadowHealthy:
		rep.Reason = fmt.Sprintf("shadow unhealthy (state=%s health=%s restarts=%d)", rep.ShadowActive, healthStatus, rep.Restarts)
	case rep.ErrorLines > w.MaxRecentErrors:
		rep.Reason = fmt.Sprintf("shadow logged %d error lines (max %d)", rep.ErrorLines, w.MaxRecentErrors)
	case !rep.AheadOfProd:
		rep.Reason = fmt.Sprintf("prod already matches shadow revision %s", rep.ShadowRevision)
	case rep.SoakHours < float64(minSoak):
		rep.Reason = fmt.Sprintf("shadow soaking %.1fh / %dh required", rep.SoakHours, minSoak)
	default:
		rep.ReadyToPromote = true
		rep.Reason = fmt.Sprintf("shadow %s soaked cleanly %.1fh with %d errors", rep.ShadowRevision, rep.SoakHours, rep.ErrorLines)
	}
	return rep
}

// RunReleaseReadinessSweep polls configured read-only shadow telemetry objects and prod health URLs
// at most once every 30 minutes, alerting pilot_admin once per anomaly or clean promotion candidate.
func (o *Orchestrator) RunReleaseReadinessSweep(ctx context.Context, now time.Time) (int, error) {
	if o == nil || o.wl == nil || len(o.wl.ReleaseWatches) == 0 {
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

	var st releaseWatchState
	if raw, exists, err := o.store.GetRuntimeValue(ctx, releaseWatchStateKey); err == nil && exists && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &st)
	}
	if st.ReadyAlerted == nil {
		st.ReadyAlerted = make(map[string]time.Time)
	}
	if st.AnomalyAlerted == nil {
		st.AnomalyAlerted = make(map[string]time.Time)
	}
	if st.LastVersionTag == nil {
		st.LastVersionTag = make(map[string]string)
	}
	if st.ActiveWatchdogs == nil {
		st.ActiveWatchdogs = make(map[string]*releasePromotionWatchdog)
	}

	alerts := o.runPromotionWatchdogs(ctx, &st, now)
	if !st.LastCheckedAt.IsZero() && now.Sub(st.LastCheckedAt) < releaseWatchInterval {
		if alerts > 0 || len(st.ActiveWatchdogs) > 0 {
			if raw, err := json.Marshal(st); err == nil {
				_ = o.store.SetRuntimeValue(ctx, releaseWatchStateKey, string(raw))
			}
		}
		return alerts, nil
	}

	for _, w := range o.wl.ReleaseWatches {
		rep := o.inspectReleaseWatch(ctx, w, false)
		if rep.Error != "" {
			o.log.Warn("release watch telemetry fetch failed", "repo", rep.Repo, "err", rep.Error)
			continue
		}
		key := fmt.Sprintf("%s@%s", strings.ToLower(rep.Repo), strings.ToLower(rep.ShadowRevision))
		if !rep.ShadowHealthy || rep.ErrorLines > w.MaxRecentErrors {
			if last, seen := st.AnomalyAlerted[key]; !seen || now.Sub(last) >= 6*time.Hour {
				topErr := ""
				if len(rep.RecentErrors) > 0 {
					topErr = "\n• Latest error: <code>" + html.EscapeString(truncateRunes(rep.RecentErrors[len(rep.RecentErrors)-1], 220)) + "</code>"
				}
				o.notifyAdminsHTML(ctx, fmt.Sprintf(
					"<b>Shadow Soak Alert: %s</b>\n• Repo: <code>%s</code> (%s)\n• Status: %s%s",
					html.EscapeString(rep.Name),
					html.EscapeString(rep.Repo),
					html.EscapeString(rep.ShadowRevision),
					html.EscapeString(rep.Reason),
					topErr,
				))
				st.AnomalyAlerted[key] = now
				alerts++
			}
			continue
		}
		if rep.ReadyToPromote {
			if _, seen := st.ReadyAlerted[key]; !seen {
				prodLine := "unreleased"
				if rep.ProdRevision != "" {
					prodLine = rep.ProdRevision
				}
				repoKey := strings.ToLower(rep.Repo)
				nextTag := nextPromoteVersionTag(rep.ProdBuildVersion, st.LastVersionTag[repoKey])
				if w.AutoPromote {
					safety := o.checkRollbackSafetyBeforeAutoPromote(ctx, rep)
					if !safety.Safe {
						blockReason := "Auto-promote blocked (rollback safety gate): " + strings.Join(safety.Reasons, "; ")
						if queued := o.queuePromoteReleaseApprovalWithNote(ctx, rep, prodLine, nextTag, blockReason); queued {
							st.LastVersionTag[repoKey] = nextTag
							st.ReadyAlerted[key] = now
							alerts++
						}
						continue
					}
					if err := o.dispatchPromoteWorkflow(ctx, rep, nextTag, true); err != nil {
						o.log.Warn("auto-promote dispatch failed; falling back to alert", "repo", rep.Repo, "err", err)
						o.notifyAdminsHTML(ctx, fmt.Sprintf(
							"<b>Auto-Promote Failed: %s</b>\n• Repo: <code>%s</code> (%s)\n• Error: <code>%s</code>\n• <a href=\"%s\">Open Promote to Production workflow</a>",
							html.EscapeString(rep.Name),
							html.EscapeString(rep.Repo),
							html.EscapeString(rep.ShadowRevision),
							html.EscapeString(truncateRunes(err.Error(), 200)),
							html.EscapeString(rep.PromoteURL),
						))
						continue
					}
					st.LastVersionTag[repoKey] = nextTag
					st.ReadyAlerted[key] = now
					if w.ProdHealthURL != "" {
						st.ActiveWatchdogs[repoKey] = &releasePromotionWatchdog{
							Name:             rep.Name,
							Repo:             rep.Repo,
							TargetVersionTag: nextTag,
							TargetRevision:   rep.ShadowRevision,
							TargetSHA:        rep.ShadowSHA,
							PrevProdRevision: rep.ProdRevision,
							PrevProdSHA:      safety.BaseSHA,
							ProdHealthURL:    w.ProdHealthURL,
							PromoteURL:       rep.PromoteURL,
							StartedAt:        now,
							WatchUntil:       now.Add(releaseWatchdogWindow),
						}
					}
					alerts++
					continue
				}
				if w.AllowApprovalPromote {
					if queued := o.queuePromoteReleaseApproval(ctx, rep, prodLine, nextTag); queued {
						st.LastVersionTag[repoKey] = nextTag
						st.ReadyAlerted[key] = now
						alerts++
					}
					continue
				}
				o.notifyAdminsHTML(ctx, fmt.Sprintf(
					"<b>Ready to Promote to Production: %s</b>\n• Repo: <code>%s</code>\n• Shadow revision: <code>%s</code> (soaked %.1fh, 0 errors)\n• Current prod: <code>%s</code>\n• <a href=\"%s\">Open Promote to Production workflow</a>",
					html.EscapeString(rep.Name),
					html.EscapeString(rep.Repo),
					html.EscapeString(rep.ShadowRevision),
					rep.SoakHours,
					html.EscapeString(prodLine),
					html.EscapeString(rep.PromoteURL),
				))
				st.ReadyAlerted[key] = now
				alerts++
			}
		}
	}

	st.LastCheckedAt = now
	if raw, err := json.Marshal(st); err == nil {
		_ = o.store.SetRuntimeValue(ctx, releaseWatchStateKey, string(raw))
	}
	return alerts, nil
}

func (o *Orchestrator) execCheckReleaseReadinessTool(ctx context.Context, filter string, includeLogs bool) (map[string]any, error) {
	if o == nil || o.wl == nil || len(o.wl.ReleaseWatches) == 0 {
		return map[string]any{"configured": false, "reports": []ReleaseReadinessReport{}}, nil
	}
	needle := strings.ToLower(strings.TrimSpace(filter))
	var reports []ReleaseReadinessReport
	for _, w := range o.wl.ReleaseWatches {
		if needle != "" &&
			!strings.Contains(strings.ToLower(w.Repo), needle) &&
			!strings.Contains(strings.ToLower(w.Name), needle) {
			continue
		}
		reports = append(reports, o.inspectReleaseWatch(ctx, w, includeLogs))
	}
	return map[string]any{
		"configured": true,
		"count":      len(reports),
		"reports":    reports,
	}, nil
}

func sameGitRevision(a, b string) bool {
	na := strings.ToLower(strings.TrimSpace(a))
	nb := strings.ToLower(strings.TrimSpace(b))
	if na == "" || nb == "" {
		return false
	}
	if na == nb {
		return true
	}
	if len(na) >= 7 && len(nb) >= 7 {
		return strings.HasPrefix(na, nb) || strings.HasPrefix(nb, na)
	}
	return false
}

func parseSemverTriple(raw string) (int, int, int, bool) {
	v := strings.TrimSpace(raw)
	if !strings.HasPrefix(v, "v") {
		return 0, 0, 0, false
	}
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(parts) != 3 {
		return 0, 0, 0, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	patch, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || major < 0 || minor < 0 || patch < 0 {
		return 0, 0, 0, false
	}
	return major, minor, patch, true
}

func nextPromoteVersionTag(prodVersion, lastVersion string) string {
	bestMaj, bestMin, bestPatch, ok := parseSemverTriple(prodVersion)
	if lmaj, lmin, lpatch, lok := parseSemverTriple(lastVersion); lok {
		if !ok || lmaj > bestMaj || (lmaj == bestMaj && lmin > bestMin) || (lmaj == bestMaj && lmin == bestMin && lpatch > bestPatch) {
			bestMaj, bestMin, bestPatch, ok = lmaj, lmin, lpatch, true
		}
	}
	if ok {
		return fmt.Sprintf("v%d.%d.%d", bestMaj, bestMin, bestPatch+1)
	}
	return "v0.1.2"
}

func (o *Orchestrator) dispatchPromoteWorkflow(ctx context.Context, rep ReleaseReadinessReport, versionTag string, automatic bool) error {
	repoSlug := normalizeRepoSlug(rep.Repo)
	parts := strings.SplitN(repoSlug, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("invalid repo slug %q", repoSlug)
	}
	dispatcher, ok := o.prGitHub.(workflowDispatcher)
	if !ok || dispatcher == nil {
		return errors.New("github workflow dispatcher not configured; open promote-prod.yml manually")
	}
	inputs := map[string]string{
		"version_tag": strings.TrimSpace(versionTag),
	}
	if sha := strings.TrimSpace(rep.ShadowSHA); sha != "" {
		inputs["source_sha"] = sha
	}
	if err := dispatcher.DispatchWorkflow(ctx, parts[0], parts[1], "promote-prod.yml", "main", inputs); err != nil {
		return fmt.Errorf("dispatch promote-prod.yml failed (%w); manual link: %s", err, rep.PromoteURL)
	}
	heading := "Production Promotion Dispatched"
	if automatic {
		heading = "Auto-Promoted to Production"
	}
	o.notifyAdminsHTML(ctx, fmt.Sprintf(
		"<b>%s: %s</b>\n• Repo: <code>%s</code>\n• Version tag: <code>%s</code> (commit <code>%s</code>, soaked %.1fh, 0 errors)\n• <a href=\"%s\">Watch promote-prod.yml run</a>",
		heading,
		html.EscapeString(rep.Name),
		html.EscapeString(repoSlug),
		html.EscapeString(versionTag),
		html.EscapeString(rep.ShadowRevision),
		rep.SoakHours,
		html.EscapeString(rep.PromoteURL),
	))
	return nil
}

func (o *Orchestrator) queuePromoteReleaseApproval(ctx context.Context, rep ReleaseReadinessReport, prodLine, versionTag string) bool {
	return o.queuePromoteReleaseApprovalWithNote(ctx, rep, prodLine, versionTag, "")
}

func (o *Orchestrator) queuePromoteReleaseApprovalWithNote(ctx context.Context, rep ReleaseReadinessReport, prodLine, versionTag, safetyNote string) bool {
	ticketRef := strings.ToLower(rep.Repo) + "@" + strings.ToLower(rep.ShadowRevision)
	if hasPending, err := o.store.HasPendingApprovalForTicket(ctx, "promote_release", ticketRef); err == nil && hasPending {
		return true
	}
	admins := o.wl.AdminUsers()
	var targetAdmin int64
	if len(admins) > 0 {
		targetAdmin = admins[0].TelegramID
	}
	if strings.TrimSpace(versionTag) == "" {
		versionTag = nextPromoteVersionTag(rep.ProdBuildVersion, "")
	}
	meta := PromoteReleaseMeta{
		Name:           rep.Name,
		Repo:           rep.Repo,
		ShadowRevision: rep.ShadowRevision,
		ShadowSHA:      rep.ShadowSHA,
		ProdRevision:   prodLine,
		VersionTag:     versionTag,
		SoakHours:      rep.SoakHours,
		PromoteURL:     rep.PromoteURL,
	}
	metaBytes, _ := json.Marshal(meta)
	body := fmt.Sprintf(
		"Promote %s (%s) commit %s to production as %s.\nSoaked %.1fh cleanly with 0 errors (current prod: %s).\nWorkflow: %s",
		rep.Name, rep.Repo, rep.ShadowRevision, versionTag, rep.SoakHours, prodLine, rep.PromoteURL,
	)
	if strings.TrimSpace(safetyNote) != "" {
		body = strings.TrimSpace(safetyNote) + "\n\n" + body
	}
	aprID, err := o.store.CreateApproval(ctx, store.Approval{
		Kind:         "promote_release",
		TargetUserID: targetAdmin,
		TicketID:     ticketRef,
		Body:         body,
		MetadataJSON: string(metaBytes),
	})
	if err != nil {
		o.log.Warn("failed to queue promote_release approval", "repo", rep.Repo, "err", err)
		return false
	}
	o.notifyAdminsApproval(ctx, aprID, fmt.Sprintf("Promote %s to Prod (%s)", rep.Name, versionTag), body)
	return true
}

// assessRollbackSafety deterministically blocks zero-touch auto-promotion whenever the prod..shadow diff
// includes database schema/migration changes, SQL DDL/DML, protobuf/API contract edits, runtime/deploy changes,
// or explicit breaking-change markers.
func assessRollbackSafety(cmp builder.CommitCompareSnapshot) RollbackSafetyAssessment {
	out := RollbackSafetyAssessment{
		Safe:    true,
		BaseSHA: cmp.BaseSHA,
	}
	seen := make(map[string]struct{})
	addReason := func(msg string) {
		if _, ok := seen[msg]; ok {
			return
		}
		seen[msg] = struct{}{}
		out.Reasons = append(out.Reasons, msg)
		out.Safe = false
	}
	for _, msg := range cmp.CommitMessages {
		up := strings.ToUpper(msg)
		if strings.Contains(up, "BREAKING CHANGE") || strings.Contains(up, "NO-AUTO-PROMOTE") || strings.Contains(up, "[MANUAL-PROMOTE]") {
			addReason("commit message carries breaking or manual-promote marker")
		}
	}
	ddlTokens := []string{
		"DROP TABLE",
		"DROP COLUMN",
		"ALTER TABLE",
		"CREATE TABLE",
		"RENAME TO",
		"PRAGMA USER_VERSION",
		"CREATE UNIQUE INDEX",
		"DELETE FROM",
	}
	for _, f := range cmp.Files {
		name := strings.TrimSpace(f.Filename)
		low := strings.ToLower(name)
		switch {
		case strings.Contains(low, "migration") || strings.Contains(low, "schema") || strings.HasSuffix(low, ".sql"):
			addReason("database schema or migration file modified: " + name)
		case strings.HasPrefix(low, "proto/") || strings.HasPrefix(low, "gen/") || strings.HasSuffix(low, ".proto"):
			addReason("API or protobuf contract modified: " + name)
		case strings.HasPrefix(low, "deploy/") || low == "go.mod":
			addReason("runtime or deploy contract modified: " + name)
		}
		if strings.HasSuffix(low, ".go") && !strings.HasSuffix(low, "_test.go") && f.Patch != "" {
			for _, line := range strings.Split(f.Patch, "\n") {
				if !strings.HasPrefix(line, "+") || strings.HasPrefix(line, "+++") {
					continue
				}
				up := strings.ToUpper(line)
				for _, tok := range ddlTokens {
					if strings.Contains(up, tok) {
						addReason(fmt.Sprintf("SQL schema change (%s) detected in %s", tok, name))
						break
					}
				}
			}
		}
	}
	return out
}

func (o *Orchestrator) checkRollbackSafetyBeforeAutoPromote(ctx context.Context, rep ReleaseReadinessReport) RollbackSafetyAssessment {
	base := strings.TrimSpace(rep.ProdRevision)
	head := strings.TrimSpace(rep.ShadowSHA)
	if head == "" {
		head = strings.TrimSpace(rep.ShadowRevision)
	}
	if base == "" || head == "" {
		return RollbackSafetyAssessment{Safe: false, Reasons: []string{"missing baseline prod or shadow revision for rollback safety diff"}}
	}
	comparer, ok := o.prGitHub.(commitComparer)
	if !ok || comparer == nil {
		return RollbackSafetyAssessment{Safe: false, Reasons: []string{"github commit comparer unavailable (fail-closed)"}}
	}
	owner, repoName, ok := splitRepoSlug(rep.Repo)
	if !ok {
		return RollbackSafetyAssessment{Safe: false, Reasons: []string{"invalid repo slug for commit comparison"}}
	}
	cmp, err := comparer.CompareCommits(ctx, owner, repoName, base, head)
	if err != nil {
		return RollbackSafetyAssessment{Safe: false, Reasons: []string{"commit comparison failed (fail-closed): " + truncateRunes(err.Error(), 140)}}
	}
	return assessRollbackSafety(cmp)
}

func (o *Orchestrator) runPromotionWatchdogs(ctx context.Context, st *releaseWatchState, now time.Time) int {
	if len(st.ActiveWatchdogs) == 0 {
		return 0
	}
	alerts := 0
	for repoKey, wd := range st.ActiveWatchdogs {
		if wd == nil {
			delete(st.ActiveWatchdogs, repoKey)
			continue
		}
		if !wd.LastProbedAt.IsZero() && now.Sub(wd.LastProbedAt) < releaseWatchdogCheckInterval {
			continue
		}
		wd.LastProbedAt = now

		prod, err := o.fetchProdHealth(ctx, wd.ProdHealthURL)
		healthy := false
		prodRev := ""
		failDetail := ""
		if err != nil {
			failDetail = err.Error()
		} else {
			prodRev = stringField(prod, "git_revision")
			pStatus := strings.ToLower(stringField(prod, "status"))
			sqliteStr := strings.ToLower(stringField(prod, "sqlite"))
			sqliteOK := sqliteStr == "" || sqliteStr == "ok"
			healthy = (pStatus == "ok" || pStatus == "ready") && sqliteOK
			if !healthy {
				failDetail = fmt.Sprintf("status=%q sqlite=%q", pStatus, sqliteStr)
			}
		}

		if healthy {
			wd.ConsecutiveFails = 0
			if sameGitRevision(prodRev, wd.TargetRevision) {
				wd.ObservedTargetLive = true
			}
			if now.After(wd.WatchUntil) {
				if wd.ObservedTargetLive {
					o.notifyAdminsHTML(ctx, fmt.Sprintf(
						"<b>Post-Promotion Watchdog Passed: %s</b>\n• Repo: <code>%s</code>\n• Release: <code>%s</code> (commit <code>%s</code>) verified healthy through 15m watchdog",
						html.EscapeString(wd.Name),
						html.EscapeString(wd.Repo),
						html.EscapeString(wd.TargetVersionTag),
						html.EscapeString(wd.TargetRevision),
					))
					alerts++
				}
				delete(st.ActiveWatchdogs, repoKey)
			}
			continue
		}

		wd.ConsecutiveFails++
		if wd.ConsecutiveFails >= 2 || wd.ObservedTargetLive {
			rollbackSHA := strings.TrimSpace(wd.PrevProdSHA)
			rollbackRev := strings.TrimSpace(wd.PrevProdRevision)
			rollbackNote := "manual rollback required (previous SHA unavailable)"
			if rollbackSHA != "" {
				rbTag := wd.TargetVersionTag + "-rb"
				rbRep := ReleaseReadinessReport{
					Name:           wd.Name,
					Repo:           wd.Repo,
					ShadowRevision: rollbackRev,
					ShadowSHA:      rollbackSHA,
					PromoteURL:     wd.PromoteURL,
				}
				if rbErr := o.dispatchPromoteWorkflow(ctx, rbRep, rbTag, true); rbErr != nil {
					rollbackNote = "auto-rollback dispatch failed: " + truncateRunes(rbErr.Error(), 160)
				} else {
					rollbackNote = fmt.Sprintf("auto-rollback dispatched to previous commit %s as %s", rollbackRev, rbTag)
				}
			}
			o.notifyAdminsHTML(ctx, fmt.Sprintf(
				"<b>POST-PROMOTION WATCHDOG ALERT: %s</b>\n• Repo: <code>%s</code> (%s)\n• Failure: <code>%s</code>\n• Action: %s",
				html.EscapeString(wd.Name),
				html.EscapeString(wd.Repo),
				html.EscapeString(wd.TargetVersionTag),
				html.EscapeString(truncateRunes(failDetail, 180)),
				html.EscapeString(rollbackNote),
			))
			wd.RollbackTriggered = true
			alerts++
			delete(st.ActiveWatchdogs, repoKey)
		}
	}
	return alerts
}

func (o *Orchestrator) executePromoteReleaseApproval(ctx context.Context, apr store.Approval) error {
	var meta PromoteReleaseMeta
	if err := json.Unmarshal([]byte(apr.MetadataJSON), &meta); err != nil {
		return fmt.Errorf("decode promote_release metadata: %w", err)
	}
	repoSlug := normalizeRepoSlug(meta.Repo)
	allowed := false
	for _, w := range o.wl.ReleaseWatches {
		if strings.EqualFold(normalizeRepoSlug(w.Repo), repoSlug) && (w.AllowApprovalPromote || w.AutoPromote) {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("release promotion dispatch is disabled for %s (allow_approval_promote=false)", repoSlug)
	}
	parts := strings.SplitN(repoSlug, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("invalid repo slug %q", repoSlug)
	}
	dispatcher, ok := o.prGitHub.(workflowDispatcher)
	if !ok || dispatcher == nil {
		return errors.New("github workflow dispatcher not configured; open promote-prod.yml manually")
	}
	inputs := map[string]string{
		"version_tag": strings.TrimSpace(meta.VersionTag),
	}
	if sha := strings.TrimSpace(meta.ShadowSHA); sha != "" {
		inputs["source_sha"] = sha
	}
	if err := dispatcher.DispatchWorkflow(ctx, parts[0], parts[1], "promote-prod.yml", "main", inputs); err != nil {
		return fmt.Errorf("dispatch promote-prod.yml failed (%w); manual link: %s", err, meta.PromoteURL)
	}
	o.notifyAdminsHTML(ctx, fmt.Sprintf(
		"<b>Production Promotion Dispatched: %s</b>\n• Repo: <code>%s</code>\n• Version tag: <code>%s</code> (commit <code>%s</code>)\n• <a href=\"%s\">Watch promote-prod.yml run</a>",
		html.EscapeString(meta.Name),
		html.EscapeString(repoSlug),
		html.EscapeString(meta.VersionTag),
		html.EscapeString(meta.ShadowRevision),
		html.EscapeString(meta.PromoteURL),
	))
	return nil
}
