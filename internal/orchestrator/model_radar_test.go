package orchestrator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeModelCatalog struct {
	active       string
	models       []PublisherModel
	listCalls    int
	smokeCalls   []string
	smokeResults map[string]ModelSmokeTestResult
}

func (f *fakeModelCatalog) ActiveModel() string { return f.active }

func (f *fakeModelCatalog) ListPublisherModels(_ context.Context) ([]PublisherModel, error) {
	f.listCalls++
	return append([]PublisherModel(nil), f.models...), nil
}

func (f *fakeModelCatalog) SmokeTestModel(_ context.Context, modelID string) ModelSmokeTestResult {
	f.smokeCalls = append(f.smokeCalls, modelID)
	if res, ok := f.smokeResults[modelID]; ok {
		return res
	}
	return ModelSmokeTestResult{ModelID: modelID, OK: false, Error: "not entitled"}
}

func TestModelRadarBaselineDetectionSmokeTestAndInboxQueue(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam", "acme/app-v0"}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "model_radar.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <title>Gemini Helium GA Release</title>
    <updated>2026-12-18T18:00:00Z</updated>
    <summary>Gemini Helium (gemini-helium) is now generally available on Vertex AI with HIGH thinking support.</summary>
  </entry>
</feed>`))
	}))
	defer feedSrv.Close()

	catalog := &fakeModelCatalog{
		active: "gemini-4-neon",
		models: []PublisherModel{
			{ID: "gemini-4-neon", LaunchStage: "GA"},
			{ID: "gemini-3.5-flash", LaunchStage: "GA"},
		},
		smokeResults: map[string]ModelSmokeTestResult{
			"gemini-helium": {ModelID: "gemini-helium", OK: true, ThinkingOK: true, LatencyMS: 320},
		},
	}
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	orch := New(Dependencies{
		Whitelist:    wl,
		Store:        st,
		Policy:       pol,
		Telegram:     tg,
		ModelCatalog: catalog,
	})
	orch.modelRadarFeedURL = feedSrv.URL

	ctx := context.Background()
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	// 1. First run seeds baseline cleanly with $0 spend and 0 smoke tests.
	if n, err := orch.RunModelRadarSweep(ctx, t0); err != nil || n != 0 || len(catalog.smokeCalls) != 0 {
		t.Fatalf("expected baseline seed with 0 queued and 0 smoke tests, got n=%d smoke=%v err=%v", n, catalog.smokeCalls, err)
	}

	// 2. Within 24h cadence -> skipped immediately without even listing catalog.
	if n, err := orch.RunModelRadarSweep(ctx, t0.Add(6*time.Hour)); err != nil || n != 0 || catalog.listCalls != 1 {
		t.Fatalf("expected 24h cadence skip, got n=%d listCalls=%d err=%v", n, catalog.listCalls, err)
	}

	// 3. Next day: gemini-helium (GA), a TTS model (filtered), a preview model (filtered), and an unentitled GA model appear.
	catalog.models = append(catalog.models,
		PublisherModel{ID: "gemini-helium", LaunchStage: "GA"},
		PublisherModel{ID: "gemini-3.8-flash-tts", LaunchStage: "GA"},
		PublisherModel{ID: "gemini-5-preview", LaunchStage: "PUBLIC_PREVIEW"},
		PublisherModel{ID: "gemini-5-pro", LaunchStage: "GA"}, // Fails smoke test (not entitled)
	)
	n, err := orch.RunModelRadarSweep(ctx, t0.Add(25*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("expected exactly 1 verified model queued (gemini-helium), got n=%d err=%v", n, err)
	}
	if len(catalog.smokeCalls) != 2 || catalog.smokeCalls[0] != "gemini-5-pro" || catalog.smokeCalls[1] != "gemini-helium" {
		t.Fatalf("expected smoke tests only on GA reasoning candidates, got %v", catalog.smokeCalls)
	}
	goal, found, err := st.FindGoalBySourceRef(ctx, "model_radar:gemini-helium")
	if err != nil || !found {
		t.Fatalf("expected deduplicated inbox goal for gemini-helium, found=%v err=%v", found, err)
	}
	if !strings.Contains(goal.Description, "latency=320ms") || !strings.Contains(goal.Description, "generally available on Vertex AI") || !strings.Contains(goal.Description, "acme/ghostteam") {
		t.Fatalf("unexpected inbox goal description:\n%s", goal.Description)
	}

	// 4. Subsequent day: gemini-helium is NOT re-probed or duplicated.
	prevSmoke := len(catalog.smokeCalls)
	if n, err := orch.RunModelRadarSweep(ctx, t0.Add(50*time.Hour)); err != nil || n != 0 {
		t.Fatalf("expected 0 duplicate queues on subsequent day, got n=%d err=%v", n, err)
	}
	// Only the still-unentitled gemini-5-pro retries once (not gemini-helium).
	if len(catalog.smokeCalls) != prevSmoke+1 || catalog.smokeCalls[len(catalog.smokeCalls)-1] != "gemini-5-pro" {
		t.Fatalf("expected only unentitled candidate retry, got %v", catalog.smokeCalls)
	}

	// 5. Anti-spoof feed guard rejects untrusted non-cloud.google.com hosts cleanly.
	orch.modelRadarFeedURL = "https://spoofed.example.com/feed.xml"
	if excerpt := orch.fetchOfficialReleaseNotesExcerpt(ctx, "gemini-helium"); excerpt != "" {
		t.Fatalf("expected untrusted feed host to be blocked, got %q", excerpt)
	}

	// 6. Agent tool check_official_models works read-only for pilot_admin and denies non-admin callers.
	toolRes, err := orch.executeAgentTool(ctx, true, config.User{TelegramID: 10001, Tier: config.TierPilotAdmin, Role: "admin"}, "check_official_models", map[string]any{
		"model_id": "gemini-helium",
	})
	if err != nil {
		t.Fatalf("check_official_models tool error: %v", err)
	}
	if listed, _ := toolRes["listed"].(bool); !listed {
		t.Fatalf("expected listed=true from check_official_models, got %+v", toolRes)
	}
	deniedRes, err := orch.executeAgentTool(ctx, true, config.User{TelegramID: 10002, Tier: config.TierProactivePilot}, "check_official_models", map[string]any{
		"model_id": "gemini-helium",
	})
	if err != nil {
		t.Fatalf("non-admin check_official_models unexpected err: %v", err)
	}
	if _, hasErr := deniedRes["error"]; !hasErr {
		t.Fatalf("expected non-admin check_official_models to be denied, got %+v", deniedRes)
	}
}
