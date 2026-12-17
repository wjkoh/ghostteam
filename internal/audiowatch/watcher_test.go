package audiowatch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestWatcher_ReadOnlySyncthingSeedPendingAndUpload(t *testing.T) {
	watchDir := filepath.Join(t.TempDir(), "macwhisper")
	devDir := filepath.Join(watchDir, "corp-mbp-14")
	if err := os.MkdirAll(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(t.TempDir(), "state", "state.json")

	// Create 3 files: 1 valid settled m4a, 1 syncthing .tmp file (must skip), 1 too-recent m4a (must skip).
	validPath := filepath.Join(devDir, "New Recording 2026-12-18 11_00_00.m4a")
	payload := make([]byte, 80*1024)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	if err := os.WriteFile(validPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Date(2026, 12, 18, 19, 0, 0, 0, time.UTC)
	_ = os.Chtimes(validPath, oldTime, oldTime)

	tmpSyncPath := filepath.Join(devDir, ".syncthing.New Recording.m4a.tmp")
	_ = os.WriteFile(tmpSyncPath, payload, 0o644)
	_ = os.Chtimes(tmpSyncPath, oldTime, oldTime)

	freshPath := filepath.Join(devDir, "New Recording 2026-12-18 11_10_00.m4a")
	_ = os.WriteFile(freshPath, payload, 0o644)
	nowFixed := oldTime.Add(10 * time.Minute)
	_ = os.Chtimes(freshPath, nowFixed.Add(-5*time.Second), nowFixed.Add(-5*time.Second))

	var (
		mu             sync.Mutex
		checkCalls     int
		uploadCalls    int
		lastCheckReq   CheckRequest
		lastUploadMode string
		serverDecision = DecisionPending
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/audio/check":
			checkCalls++
			_ = json.NewDecoder(r.Body).Decode(&lastCheckReq)
			_ = json.NewEncoder(w).Encode(CheckResponse{
				Decision:      serverDecision,
				Mode:          ModeQuarantine,
				Reason:        "test",
				RetryAfterSec: 120,
			})
		case "/api/audio/upload":
			uploadCalls++
			lastUploadMode = r.Header.Get(HeaderAudioMode)
			_, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(UploadResponse{
				Status: "accepted",
				SHA256: r.Header.Get(HeaderAudioSHA256),
				Mode:   lastUploadMode,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var transcodedTmpPaths []string
	curNow := nowFixed
	w, err := NewWatcher(Config{
		Dir:       watchDir,
		StatePath: statePath,
		Endpoints: []Endpoint{{BaseURL: srv.URL, Token: "secret-tok"}},
		Location:  time.UTC,
		Now:       func() time.Time { return curNow },
		Prober: func(_ context.Context, _ string) (time.Duration, error) {
			return 40 * time.Minute, nil
		},
		Transcoder: func(_ context.Context, _ string, dst string) error {
			transcodedTmpPaths = append(transcodedTmpPaths, dst)
			return os.WriteFile(dst, []byte("ID3-compressed-mp3"), 0o600)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Sweep 1: server returns pending -> zero transcode, zero upload, state saved outside watchDir.
	res1, err := w.SweepOnce(context.Background())
	if err != nil || res1.Scanned != 1 || res1.Pending != 1 || uploadCalls != 0 {
		t.Fatalf("unexpected sweep 1: res=%+v uploads=%d err=%v", res1, uploadCalls, err)
	}
	if lastCheckReq.Device != "corp-mbp-14" || lastCheckReq.DurationSec != 2400 {
		t.Fatalf("unexpected check metadata: %+v", lastCheckReq)
	}
	// Verify MacWhisper filename end timestamp (11:00 UTC) minus 40m = 10:20 UTC!
	wantStart := time.Date(2026, 12, 18, 10, 20, 0, 0, time.UTC)
	if !lastCheckReq.StartUTC.Equal(wantStart) {
		t.Fatalf("expected start_utc %s, got %s", wantStart, lastCheckReq.StartUTC)
	}

	// Sweep 2 immediately (within retry_after_sec=120) -> skips HTTP call.
	_, err = w.SweepOnce(context.Background())
	if err != nil || checkCalls != 1 {
		t.Fatalf("expected backoff to skip check, checkCalls=%d err=%v", checkCalls, err)
	}

	// Advance clock past retry_after_sec and flip server decision to upload!
	curNow = curNow.Add(3 * time.Minute)
	mu.Lock()
	serverDecision = DecisionUpload
	mu.Unlock()
	res3, err := w.SweepOnce(context.Background())
	if err != nil || res3.Uploaded != 1 || uploadCalls != 1 || lastUploadMode != ModeQuarantine {
		t.Fatalf("expected upload on sweep 3, res=%+v uploads=%d err=%v", res3, uploadCalls, err)
	}
	// Verify temporary MP3 was deleted and original watchDir has zero extra files!
	for _, p := range transcodedTmpPaths {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected scratch mp3 %q cleaned up", p)
		}
	}
	entries, _ := os.ReadDir(devDir)
	if len(entries) != 3 {
		t.Fatalf("watchDir must remain strictly read-only with 3 entries, got %d", len(entries))
	}
}

func TestWatcher_SeedExistingMakesZeroHTTPCalls(t *testing.T) {
	watchDir := t.TempDir()
	p := filepath.Join(watchDir, "New Recording 2026-12-10 09_00_00.m4a")
	_ = os.WriteFile(p, make([]byte, 80*1024), 0o644)
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(p, old, old)

	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer srv.Close()

	statePath := filepath.Join(t.TempDir(), "state.json")
	w, err := NewWatcher(Config{
		Dir:          watchDir,
		StatePath:    statePath,
		Endpoints:    []Endpoint{{BaseURL: srv.URL, Token: "tok"}},
		SeedExisting: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := w.SweepOnce(context.Background())
	if err != nil || res.Seeded != 1 || called {
		t.Fatalf("expected 1 seeded file with 0 HTTP calls, res=%+v called=%v err=%v", res, called, err)
	}
}
