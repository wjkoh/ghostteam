package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/gcpauth"
	"github.com/wjkoh/ghostteam/internal/policy"
)

const (
	releaseWatchStateKey      = "release_watch_state"
	releaseWatchInterval      = 30 * time.Minute
	releaseWatchDefaultSoakH  = 24
	releaseWatchMaxBytes      = 1 << 20 // 1 MiB cap for telemetry JSON
	releaseWatchDefaultGCSAPI = "https://storage.googleapis.com"
	releaseWatchLogToolTail   = 60
)

type releaseWatchState struct {
	LastCheckedAt  time.Time            `json:"last_checked_at"`
	ReadyAlerted   map[string]time.Time `json:"ready_alerted,omitempty"`
	AnomalyAlerted map[string]time.Time `json:"anomaly_alerted,omitempty"`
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
	Name            string         `json:"name"`
	Repo            string         `json:"repo"`
	ShadowRevision  string         `json:"shadow_revision"`
	ShadowVersion   string         `json:"shadow_version,omitempty"`
	ProdRevision    string         `json:"prod_revision,omitempty"`
	ProdStatus      string         `json:"prod_status,omitempty"`
	ProdUptimeHours float64        `json:"prod_uptime_hours,omitempty"`
	ShadowHealthy   bool           `json:"shadow_healthy"`
	ShadowActive    string         `json:"shadow_active_state"`
	SoakHours       float64        `json:"soak_hours"`
	MinSoakHours    int            `json:"min_soak_hours"`
	Restarts        int            `json:"restarts"`
	WarnLines       int            `json:"warn_lines"`
	ErrorLines      int            `json:"error_lines"`
	RecentErrors    []string       `json:"recent_errors,omitempty"`
	AheadOfProd     bool           `json:"ahead_of_prod"`
	ReadyToPromote  bool           `json:"ready_to_promote"`
	Reason          string         `json:"reason"`
	CollectedAtUTC  string         `json:"collected_at_utc,omitempty"`
	PromoteURL      string         `json:"promote_url,omitempty"`
	ShadowHealth    map[string]any `json:"shadow_health,omitempty"`
	LogTail         []string       `json:"log_tail,omitempty"`
	Error           string         `json:"error,omitempty"`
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
		healthStatus == "ok" &&
		hledgerOK &&
		withinCent &&
		sqliteOK &&
		rep.Restarts == 0

	if w.ProdHealthURL != "" {
		if prod, pErr := o.fetchProdHealth(ctx, w.ProdHealthURL); pErr == nil && prod != nil {
			rep.ProdRevision = stringField(prod, "git_revision")
			rep.ProdStatus = stringField(prod, "status")
			if up := floatField(prod, "uptime_seconds"); up > 0 {
				rep.ProdUptimeHours = up / 3600.0
			}
		}
	}

	rep.AheadOfProd = rep.ShadowRevision != "" && rep.ShadowRevision != "unknown" && rep.ShadowRevision != "dev" &&
		(rep.ProdRevision == "" || !strings.EqualFold(rep.ProdRevision, rep.ShadowRevision))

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
	if !st.LastCheckedAt.IsZero() && now.Sub(st.LastCheckedAt) < releaseWatchInterval {
		return 0, nil
	}
	if st.ReadyAlerted == nil {
		st.ReadyAlerted = make(map[string]time.Time)
	}
	if st.AnomalyAlerted == nil {
		st.AnomalyAlerted = make(map[string]time.Time)
	}

	alerts := 0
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
