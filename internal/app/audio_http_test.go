package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/audiowatch"
)

func TestAudioIngestEndpoints_AuthCheckAndStreamedUpload(t *testing.T) {
	t.Setenv("GHOSTTEAM_AUDIO_INGEST_TOKEN", "test-audio-token")
	t.Setenv("GHOSTTEAM_UNSCHEDULED_AUDIO_MODE", "quarantine")
	t.Setenv("TELEGRAM_BOT_TOKEN", "dummy-tg-token")
	t.Setenv("RESEND_API_KEY", "")
	t.Setenv("RECALL_API_KEY", "")
	t.Setenv("DASHBOARD_TOKEN", "")
	t.Setenv("CALENDAR_FEED_TOKEN", "")

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	defer tgSrv.Close()

	var wg sync.WaitGroup
	rt, err := BuildRuntime(ServerConfig{
		WhitelistPath:   filepath.Join("..", "..", "examples", "whitelist.example.json"),
		DBPath:          filepath.Join(t.TempDir(), "audio-http.db"),
		TelegramBaseURL: tgSrv.URL,
	}, context.Background(), func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	})
	if err != nil {
		t.Fatalf("BuildRuntime: %v", err)
	}
	defer func() {
		wg.Wait()
		_ = rt.Store.Close()
	}()

	srv := httptest.NewServer(rt.Handler)
	defer srv.Close()

	// 1. Unauthorized check returns 401.
	unauthReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/audio/check", bytes.NewReader([]byte(`{}`)))
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthorized, got %d", unauthResp.StatusCode)
	}

	// 2. Upload without prior check (and without manual header) returns 403.
	sha := "abcdef0123456789abcdef0123456789"
	forbReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/audio/upload", bytes.NewReader([]byte("ID3-mp3")))
	forbReq.Header.Set("Authorization", "Bearer test-audio-token")
	forbReq.Header.Set(audiowatch.HeaderAudioSHA256, sha)
	forbResp, err := http.DefaultClient.Do(forbReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = forbResp.Body.Close()
	if forbResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unapproved sha256, got %d", forbResp.StatusCode)
	}

	// 3. Valid check for unscheduled recording returns upload + quarantine mode.
	checkBody, _ := json.Marshal(audiowatch.CheckRequest{
		SHA256:      sha,
		StartUTC:    time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC),
		EndUTC:      time.Date(2026, 12, 18, 17, 30, 0, 0, time.UTC),
		DurationSec: 1800,
		Device:      "laptop-1",
	})
	chkReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/audio/check", bytes.NewReader(checkBody))
	chkReq.Header.Set("Authorization", "Bearer test-audio-token")
	chkReq.Header.Set("Content-Type", "application/json")
	chkResp, err := http.DefaultClient.Do(chkReq)
	if err != nil {
		t.Fatal(err)
	}
	var chkOut audiowatch.CheckResponse
	_ = json.NewDecoder(chkResp.Body).Decode(&chkOut)
	_ = chkResp.Body.Close()
	if chkResp.StatusCode != http.StatusOK || chkOut.Decision != audiowatch.DecisionUpload || chkOut.Mode != audiowatch.ModeQuarantine {
		t.Fatalf("expected 200 upload quarantine, status=%d out=%+v", chkResp.StatusCode, chkOut)
	}

	// 4. Now upload succeeds with 202 Accepted and runs async quarantine cleanup cleanly!
	upReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/audio/upload", bytes.NewReader([]byte("ID3-sample-mp3-bytes")))
	upReq.Header.Set("Authorization", "Bearer test-audio-token")
	upReq.Header.Set("Content-Type", "audio/mpeg")
	upReq.Header.Set(audiowatch.HeaderAudioSHA256, sha)
	upReq.Header.Set(audiowatch.HeaderAudioMode, audiowatch.ModeQuarantine)
	upReq.Header.Set(audiowatch.HeaderDevice, "laptop-1")
	upResp, err := http.DefaultClient.Do(upReq)
	if err != nil {
		t.Fatal(err)
	}
	var upOut audiowatch.UploadResponse
	_ = json.NewDecoder(upResp.Body).Decode(&upOut)
	_ = upResp.Body.Close()
	if upResp.StatusCode != http.StatusAccepted || upOut.Status != "accepted" || upOut.SHA256 != sha {
		t.Fatalf("expected 202 accepted, status=%d out=%+v", upResp.StatusCode, upOut)
	}

	// 5. Per-user scoped audio_upload token authenticates independently and binds immutable owner_user_id.
	bobTok, _, err := rt.Store.MintUserAPIToken(context.Background(), 10002, "bob-laptop", []string{"audio_upload"})
	if err != nil {
		t.Fatalf("MintUserAPIToken: %v", err)
	}
	bobSHA := "11112222333344445555666677778888"
	bobCheckBody, _ := json.Marshal(audiowatch.CheckRequest{
		SHA256:      bobSHA,
		StartUTC:    time.Date(2026, 12, 18, 19, 0, 0, 0, time.UTC),
		EndUTC:      time.Date(2026, 12, 18, 19, 20, 0, 0, time.UTC),
		DurationSec: 1200,
		Device:      "bob-laptop",
	})
	bobChkReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/audio/check", bytes.NewReader(bobCheckBody))
	bobChkReq.Header.Set("Authorization", "Bearer "+bobTok)
	bobChkReq.Header.Set("Content-Type", "application/json")
	bobChkResp, err := http.DefaultClient.Do(bobChkReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = bobChkResp.Body.Close()
	if bobChkResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for Bob scoped audio_upload token, got %d", bobChkResp.StatusCode)
	}
	ing, err := rt.Store.GetAudioIngest(context.Background(), bobSHA)
	if err != nil || ing.OwnerUserID != 10002 || ing.Visibility != "uploader_only" {
		t.Fatalf("expected Bob audio ingest bound to owner 10002 uploader_only, got %+v err=%v", ing, err)
	}
	wg.Wait()
}
