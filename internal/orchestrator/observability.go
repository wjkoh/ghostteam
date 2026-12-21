package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/observability"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

const (
	observabilityLastSweepKey  = "observability_last_sweep_at"
	observabilityLatestSnapKey = "observability_latest_snapshot"
	observabilityAlertPrefix   = "observability_alert:"
	observabilitySweepInterval = 15 * time.Minute
	codebaseAuditLastRunPrefix = "codebase_audit_last_run:"
	codebaseAuditLastSHAPrefix = "codebase_audit_last_sha:"
	defaultCodebaseAuditDays   = 7
)

func (o *Orchestrator) repoInspectorGitHub() GitHubRepoInspector {
	if o == nil || o.prGitHub == nil {
		return nil
	}
	ins, ok := o.prGitHub.(GitHubRepoInspector)
	if !ok {
		return nil
	}
	return ins
}

// effectiveMonitoredServices returns the deduplicated set of monitored services across:
//  1. Explicit whitelist monitored_services entries.
//  2. Implicit health monitoring for ghostbook_url (if not already listed).
//  3. Implicit CI failure monitoring for every repository in self_improve_repos.
func (o *Orchestrator) effectiveMonitoredServices() []config.MonitoredService {
	if o == nil || o.wl == nil {
		return nil
	}
	byRepo := make(map[string]int)
	var out []config.MonitoredService
	for _, svc := range o.wl.MonitoredServices {
		clean := svc
		clean.Repo = normalizeRepoSlug(svc.Repo)
		if clean.Name == "" {
			clean.Name = clean.Repo
		}
		if clean.Repo != "" {
			byRepo[strings.ToLower(clean.Repo)] = len(out)
		}
		out = append(out, clean)
	}

	// Ensure every self_improve_repo gets at least GitHub Actions CI monitoring.
	for _, rawRepo := range o.wl.SelfImproveRepos {
		slug := normalizeRepoSlug(rawRepo)
		if slug == "" {
			continue
		}
		key := strings.ToLower(slug)
		if _, exists := byRepo[key]; !exists {
			parts := strings.Split(slug, "/")
			svc := config.MonitoredService{
				Name: parts[len(parts)-1],
				Repo: slug,
			}
			// Automatically attach ghostbook_url health probe for the ghostbook repository when unconfigured.
			if strings.Contains(strings.ToLower(svc.Name), "ghostbook") && strings.TrimSpace(o.wl.GhostbookURL) != "" {
				svc.HealthURL = strings.TrimRight(strings.TrimSpace(o.wl.GhostbookURL), "/")
			}
			byRepo[key] = len(out)
			out = append(out, svc)
		}
	}
	return out
}

// RunServiceObservabilitySweep probes all configured companion services and allowlisted repos
// (health endpoints, /api/telemetry, optional Cloud Logging errors, and GitHub Actions CI failures),
// caches the latest snapshot for self-improvement discovery and Q&A tools, and alerts pilot_admin
// only on newly detected outages or new failed CI runs.
func (o *Orchestrator) RunServiceObservabilitySweep(ctx context.Context, now time.Time) (checked int, issuesFound int, err error) {
	if paused, pErr := o.store.IsPaused(ctx); pErr != nil {
		return 0, 0, pErr
	} else if paused {
		return 0, 0, policy.ErrSystemPaused
	}
	if o.observer == nil {
		return 0, 0, nil
	}
	services := o.effectiveMonitoredServices()
	if len(services) == 0 {
		return 0, 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	if rawLast, ok, _ := o.store.GetRuntimeValue(ctx, observabilityLastSweepKey); ok && strings.TrimSpace(rawLast) != "" {
		if lastRun, pErr := time.Parse(time.RFC3339, strings.TrimSpace(rawLast)); pErr == nil && now.Sub(lastRun) < observabilitySweepInterval {
			return 0, 0, nil
		}
	}
	_ = o.store.SetRuntimeValue(ctx, observabilityLastSweepKey, now.UTC().Format(time.RFC3339))

	var primaryAdminID int64
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		primaryAdminID = admins[0].TelegramID
	}

	reports := make([]observability.ServiceReport, 0, len(services))
	for _, svc := range services {
		rep := o.observer.ProbeService(ctx, svc, now)
		reports = append(reports, rep)
		checked++
		if rep.HasIssues() {
			issuesFound++
		}

		// Alert on service outage transitions (deduplicated until recovered).
		downKey := observabilityAlertPrefix + "down:" + strings.ToLower(rep.Name)
		if rep.HealthStatus == "down" {
			if seen, exists, _ := o.store.GetRuntimeValue(ctx, downKey); !exists || seen == "" {
				_ = o.store.SetRuntimeValue(ctx, downKey, now.UTC().Format(time.RFC3339))
				o.notifyAdminsHTML(ctx, fmt.Sprintf(
					"<b>Service Health Alert</b>\n<code>%s</code> (%s)\n• Status: <b>DOWN</b>\n• Error: %s",
					html.EscapeString(rep.Name),
					html.EscapeString(rep.Repo),
					html.EscapeString(truncateRunes(rep.HealthError, 220)),
				))
				_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
					ActorID:    primaryAdminID,
					EventType:  "service_observability_alert",
					BeforeText: fmt.Sprintf("%s (%s)", rep.Name, rep.Repo),
					AfterText:  "DOWN: " + truncateRunes(rep.HealthError, 200),
					Decision:   "alerted",
				})
			}
		} else if rep.HealthStatus == "ok" {
			if seen, exists, _ := o.store.GetRuntimeValue(ctx, downKey); exists && seen != "" {
				_ = o.store.SetRuntimeValue(ctx, downKey, "")
			}
		}

		// Alert once per failed GitHub Actions CI run ID on default branch.
		for _, run := range rep.FailedCIRuns {
			ciKey := fmt.Sprintf("%sci:%s:%d", observabilityAlertPrefix, strings.ToLower(rep.Repo), run.ID)
			if seen, exists, _ := o.store.GetRuntimeValue(ctx, ciKey); exists && seen != "" {
				continue
			}
			_ = o.store.SetRuntimeValue(ctx, ciKey, now.UTC().Format(time.RFC3339))
			o.notifyAdminsHTML(ctx, fmt.Sprintf(
				"<b>CI Failure on %s</b>\n• Workflow: <b>%s</b> (%s)\n• Branch: <code>%s</code>\n\n<a href=\"%s\">Inspect Failed Run</a>",
				html.EscapeString(rep.Repo),
				html.EscapeString(run.Name),
				html.EscapeString(run.Conclusion),
				html.EscapeString(run.Branch),
				html.EscapeString(run.URL),
			))
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				ActorID:    primaryAdminID,
				EventType:  "service_ci_failure",
				BeforeText: fmt.Sprintf("%s %s (%s)", rep.Repo, run.Name, run.Branch),
				AfterText:  run.URL,
				Decision:   run.Conclusion,
			})
		}
	}

	if b, mErr := json.Marshal(reports); mErr == nil {
		_ = o.store.SetRuntimeValue(ctx, observabilityLatestSnapKey, string(b))
	}
	return checked, issuesFound, nil
}

func (o *Orchestrator) latestObservabilityReports(ctx context.Context) []observability.ServiceReport {
	raw, exists, err := o.store.GetRuntimeValue(ctx, observabilityLatestSnapKey)
	if err != nil || !exists || strings.TrimSpace(raw) == "" {
		return nil
	}
	var reps []observability.ServiceReport
	if json.Unmarshal([]byte(raw), &reps) != nil {
		return nil
	}
	return reps
}

func (o *Orchestrator) formatObservabilitySignals(ctx context.Context) (fpPart string, text string) {
	reps := o.latestObservabilityReports(ctx)
	if len(reps) == 0 {
		return "", ""
	}
	var b strings.Builder
	var fp []string
	for _, r := range reps {
		if !r.HasIssues() {
			continue
		}
		if r.HealthStatus == "down" {
			fmt.Fprintf(&b, "- [%s health=DOWN] %s\n", r.Repo, truncateRunes(r.HealthError, 180))
			fp = append(fp, r.Repo+":down")
		}
		for i, te := range r.TelemetryErrors {
			if i >= 4 {
				break
			}
			fmt.Fprintf(&b, "- [%s telemetry] %s\n", r.Repo, truncateRunes(te, 180))
			fp = append(fp, fmt.Sprintf("%s:tel:%d", r.Repo, len(r.TelemetryErrors)))
		}
		for i, le := range r.LogErrors {
			if i >= 4 {
				break
			}
			fmt.Fprintf(&b, "- [%s cloud_log] %s\n", r.Repo, truncateRunes(le, 180))
			fp = append(fp, fmt.Sprintf("%s:log:%d", r.Repo, len(r.LogErrors)))
		}
		for _, ci := range r.FailedCIRuns {
			fmt.Fprintf(&b, "- [%s ci=%s] workflow %s on %s failed (%s)\n", r.Repo, ci.Conclusion, ci.Name, ci.Branch, ci.URL)
			fp = append(fp, fmt.Sprintf("%s:ci:%d", r.Repo, ci.ID))
		}
	}
	if len(fp) == 0 {
		return "", ""
	}
	return "obs:" + strings.Join(fp, ","), strings.TrimSpace(b.String())
}

type codebaseAuditFinding struct {
	Title           string `json:"title"`
	ProblemEvidence string `json:"problem_evidence"`
	ProposedChange  string `json:"proposed_change"`
	Risk            string `json:"risk"`
}

func parseCodebaseAuditFindings(raw string) []codebaseAuditFinding {
	s := strings.TrimSpace(raw)
	start := strings.Index(s, "[")
	end := strings.LastIndex(s, "]")
	if start < 0 || end <= start {
		return nil
	}
	var out []codebaseAuditFinding
	if err := json.Unmarshal([]byte(s[start:end+1]), &out); err != nil {
		return nil
	}
	return out
}

// RunWeeklyCodebaseAudit performs a commit-gated periodic codebase review across self_improve_repos.
// For each repo whose default branch HEAD SHA changed since the last audit (default 7-day cadence),
// it studies real source files via read_github_repo_file, checks existing open issues to avoid
// duplicates, runs the 4-persona evaluation panel, and files high-ROI findings as agent-proposal
// GitHub issues without ever auto-dispatching PR code workers.
func (o *Orchestrator) RunWeeklyCodebaseAudit(ctx context.Context, now time.Time) (audited int, proposed int, err error) {
	if paused, pErr := o.store.IsPaused(ctx); pErr != nil {
		return 0, 0, pErr
	} else if paused {
		return 0, 0, policy.ErrSystemPaused
	}
	gh := o.issueGitHub()
	inspector := o.repoInspectorGitHub()
	if gh == nil || inspector == nil || o.agentLoop == nil || o.repoContentGitHub() == nil {
		return 0, 0, nil
	}
	if len(o.wl.SelfImproveRepos) == 0 {
		return 0, 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	if spend, sErr := o.store.GetDailyLLMOpSpendUSD(ctx, now.UTC().Format("2006-01-02"), llmOpCodebaseAudit); sErr == nil && spend >= codebaseAuditDailyCapUSD {
		return 0, 0, nil
	}

	intervalDays := defaultCodebaseAuditDays
	if o.wl.CodebaseAuditIntervalDays > 0 {
		intervalDays = o.wl.CodebaseAuditIntervalDays
	}
	interval := time.Duration(intervalDays) * 24 * time.Hour

	var primaryAdminID int64
	var adminUser config.User
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		adminUser = admins[0]
		primaryAdminID = adminUser.TelegramID
	}
	panel := o.selfImprovePanel()
	minScore := o.wl.SelfImproveMinScore
	if minScore <= 0 || minScore > 1 {
		minScore = 0.85
	}

	for _, rawRepo := range o.wl.SelfImproveRepos {
		repoSlug := normalizeRepoSlug(rawRepo)
		owner, repoName, ok := splitRepoSlug(repoSlug)
		if !ok {
			continue
		}

		lastRunKey := codebaseAuditLastRunPrefix + strings.ToLower(repoSlug)
		if rawLast, exists, _ := o.store.GetRuntimeValue(ctx, lastRunKey); exists && strings.TrimSpace(rawLast) != "" {
			if lastRun, pErr := time.Parse(time.RFC3339, strings.TrimSpace(rawLast)); pErr == nil && now.Sub(lastRun) < interval {
				continue
			}
		}

		// Commit-gated check ($0 LLM spend when default branch HEAD has not moved).
		branch, headSHA, hErr := inspector.GetDefaultBranchHeadSHA(ctx, owner, repoName)
		if hErr != nil || headSHA == "" {
			continue
		}
		lastSHAKey := codebaseAuditLastSHAPrefix + strings.ToLower(repoSlug)
		if prevSHA, exists, _ := o.store.GetRuntimeValue(ctx, lastSHAKey); exists && prevSHA == headSHA {
			_ = o.store.SetRuntimeValue(ctx, lastRunKey, now.UTC().Format(time.RFC3339))
			continue
		}

		systemPrompt := fmt.Sprintf(
			"You are performing a focused periodic engineering audit of repository `%s` (branch `%s`, HEAD `%s`).\n"+
				"You MUST inspect real files in `%s` using `read_github_repo_file`, check existing open issues via `list_github_issues`, and check live health/errors via `get_service_observability`.\n"+
				"Focus ONLY on high-impact concrete issues:\n"+
				"1) Real bugs, race conditions, nil dereferences, or silently swallowed errors.\n"+
				"2) Missing deterministic unit tests on critical policy, auth, or data-integrity paths.\n"+
				"3) Security, secret-handling, or privacy guardrail gaps.\n"+
				"4) High-leverage dead code or fragile complexity removal.\n"+
				"NEVER propose cosmetic style nits, speculative rewrites, or duplicates of existing open issues.\n"+
				"Returning `[]` is strongly preferred when the codebase is solid.\n"+
				"Respond ONLY with a JSON array of at most 2 findings: `[{\"title\":\"short concrete title\",\"problem_evidence\":\"exact file path + function + concrete defect\",\"proposed_change\":\"minimal testable fix\",\"risk\":\"low|medium\"}]`.",
			repoSlug, branch, truncateRunes(headSHA, 10), repoSlug,
		)

		isPrivate := o.isGitHubRepoPrivate(ctx, owner, repoName)
		auditTools := o.buildAgentTools(true)
		auditExec := func(tctx context.Context, name string, args map[string]any) (map[string]any, error) {
			return o.executeAgentTool(tctx, true, adminUser, name, args)
		}
		if !isPrivate {
			auditTools = filterPublicRepoTools(auditTools)
			auditExec = func(tctx context.Context, name string, args map[string]any) (map[string]any, error) {
				if !isPublicRepoSafeTool(name) {
					return map[string]any{"error": fmt.Sprintf("tool %q is blocked on public repository audits", name)}, nil
				}
				return o.executeAgentTool(tctx, true, adminUser, name, args)
			}
		}

		res, aErr := o.agentLoop.RunAgentLoop(ctx, AgentLoopRequest{
			Operation:     llmOpCodebaseAudit,
			ThinkingLevel: "HIGH",
			SystemPrompt:  systemPrompt,
			UserPrompt:    fmt.Sprintf("Audit `%s` starting from the repository root and key source files.", repoSlug),
			MaxTurns:      12,
			Tools:         auditTools,
			Execute:       auditExec,
		})
		if aErr != nil {
			o.log.Warn("weekly codebase audit agent loop failed; applying 1h retry backoff", "repo", repoSlug, "sha", truncateRunes(headSHA, 10), "err", aErr)
			// Back off 1h without poisoning lastSHAKey so transient LLM errors do not skip an entire 7-day window.
			backoffAt := now.UTC().Add(-interval + time.Hour)
			_ = o.store.SetRuntimeValue(ctx, lastRunKey, backoffAt.Format(time.RFC3339))
			break
		}

		// Commit full interval and SHA only after a successful audit run.
		_ = o.store.SetRuntimeValue(ctx, lastRunKey, now.UTC().Format(time.RFC3339))
		_ = o.store.SetRuntimeValue(ctx, lastSHAKey, headSHA)
		audited++

		if len(res.ToolCalls) == 0 {
			break
		}

		findings := parseCodebaseAuditFindings(res.Text)
		for i, f := range findings {
			if i >= 2 {
				break
			}
			title := strings.TrimSpace(f.Title)
			evidence := strings.TrimSpace(f.ProblemEvidence)
			change := strings.TrimSpace(f.ProposedChange)
			if title == "" || evidence == "" || change == "" {
				continue
			}
			prop := ImprovementProposal{
				Repo:            repoSlug,
				Title:           title,
				ProblemEvidence: evidence,
				ProposedChange:  change,
				TriggerSource:   fmt.Sprintf("weekly_codebase_audit:%s@%s", branch, truncateRunes(headSHA, 8)),
				Risk:            strings.TrimSpace(f.Risk),
			}
			eval := PersonaPanelEvaluation{MinScore: minScore, AvgScore: minScore, Summary: "Periodic codebase audit finding backed by direct source inspection."}
			scorecard := fmt.Sprintf("- codebase_audit: %.2f — Verified via %s", minScore, strings.Join(res.ToolCalls, ", "))
			if panel != nil {
				e, eErr := panel.EvaluateProposal(ctx, prop, "")
				if eErr != nil {
					continue
				}
				e = normalizePersonaEvaluation(e, prop)
				if e.Vetoed || e.AvgScore < minScore {
					continue
				}
				eval = e
				scorecard = formatPersonaScorecard(e)
			}
			if _, created, pErr := o.proposeGitHubIssue(ctx, repoSlug, prop, eval, scorecard, primaryAdminID, now); pErr == nil && created {
				proposed++
			}
		}

		// Audit at most 1 repo per supervisor tick so bursts stay bounded in latency and spend.
		break
	}
	return audited, proposed, nil
}
