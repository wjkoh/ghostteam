package audiowatch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultMinFileBytes  int64 = 64 * 1024
	DefaultMinDuration         = 30 * time.Second
	DefaultSettleWindow        = 30 * time.Second
	DefaultPendingExpiry       = 24 * time.Hour
)

var (
	// Matches MacWhisper filenames such as "New Recording 2026-12-16 13_51_39.m4a" or "Meeting 2026-12-16_13-51-39.m4a".
	filenameTimeRE = regexp.MustCompile(`(\d{4}-\d{2}-\d{2})[ T_](\d{2})[_:-](\d{2})[_:-](\d{2})`)
	audioExts      = map[string]bool{
		".m4a": true,
		".mp3": true,
		".wav": true,
		".ogg": true,
		".oga": true,
	}
)

// Endpoint configures one GhostTeam server target for the dumb local audio watchdog.
type Endpoint struct {
	BaseURL string
	Token   string
}

// Config configures the read-only local audio watcher.
type Config struct {
	Dir           string
	StatePath     string
	Device        string
	Endpoints     []Endpoint
	MinFileBytes  int64
	MinDuration   time.Duration
	SettleWindow  time.Duration
	PendingExpiry time.Duration
	Since         time.Time
	SeedExisting  bool
	Location      *time.Location
	HTTPClient    *http.Client
	Prober        func(ctx context.Context, path string) (time.Duration, error)
	Transcoder    func(ctx context.Context, srcPath, dstMP3Path string) error
	Now           func() time.Time
	Logger        *slog.Logger
}

type fileState struct {
	Status      string    `json:"status"` // "done" | "pending"
	Reason      string    `json:"reason,omitempty"`
	FirstSeenAt time.Time `json:"first_seen_at"`
	NextCheckAt time.Time `json:"next_check_at,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type stateStore struct {
	// Keyed by endpointBaseURL + "|" + sha256.
	Entries map[string]fileState `json:"entries"`
}

// SweepResult summarizes one read-only scan cycle.
type SweepResult struct {
	Scanned  int
	Seeded   int
	Uploaded int
	Pending  int
	Ignored  int
	Errors   int
}

// Watcher scans a Syncthing-mirrored MacWhisper directory strictly read-only, queries GhostTeam
// with metadata only, and streams scratch-transcoded MP3s only when GhostTeam returns upload.
type Watcher struct {
	cfg Config
}

func NewWatcher(cfg Config) (*Watcher, error) {
	if strings.TrimSpace(cfg.Dir) == "" {
		return nil, errors.New("audiowatch: dir is required")
	}
	if strings.TrimSpace(cfg.StatePath) == "" {
		return nil, errors.New("audiowatch: state path is required")
	}
	if len(cfg.Endpoints) == 0 {
		return nil, errors.New("audiowatch: at least one endpoint is required")
	}
	for i := range cfg.Endpoints {
		cfg.Endpoints[i].BaseURL = strings.TrimRight(strings.TrimSpace(cfg.Endpoints[i].BaseURL), "/")
		cfg.Endpoints[i].Token = strings.TrimSpace(cfg.Endpoints[i].Token)
		if cfg.Endpoints[i].BaseURL == "" || cfg.Endpoints[i].Token == "" {
			return nil, errors.New("audiowatch: each endpoint requires base URL and bearer token")
		}
	}
	if cfg.MinFileBytes <= 0 {
		cfg.MinFileBytes = DefaultMinFileBytes
	}
	if cfg.MinDuration <= 0 {
		cfg.MinDuration = DefaultMinDuration
	}
	if cfg.SettleWindow <= 0 {
		cfg.SettleWindow = DefaultSettleWindow
	}
	if cfg.PendingExpiry <= 0 {
		cfg.PendingExpiry = DefaultPendingExpiry
	}
	if cfg.Location == nil {
		cfg.Location = time.Local
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Minute}
	}
	if cfg.Prober == nil {
		cfg.Prober = FFProbeDuration
	}
	if cfg.Transcoder == nil {
		cfg.Transcoder = FFmpegTranscodeMP3
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Watcher{cfg: cfg}, nil
}

// SweepOnce performs a single read-only walk of cfg.Dir and updates local state outside Syncthing.
func (w *Watcher) SweepOnce(ctx context.Context) (SweepResult, error) {
	st, err := loadState(w.cfg.StatePath)
	if err != nil {
		return SweepResult{}, err
	}
	var res SweepResult
	files, err := w.discoverSettledFiles()
	if err != nil {
		return res, err
	}
	now := w.cfg.Now().UTC()
	dirty := false

	for _, f := range files {
		if ctx.Err() != nil {
			break
		}
		res.Scanned++

		sha, err := hashFileSHA256(f.path)
		if err != nil {
			w.cfg.Logger.Warn("hash audio failed", "path", f.path, "err", err)
			res.Errors++
			continue
		}

		// Baseline seeding marks existing archive files done without contacting the server.
		if w.cfg.SeedExisting {
			for _, ep := range w.cfg.Endpoints {
				key := ep.BaseURL + "|" + sha
				if _, exists := st.Entries[key]; !exists {
					st.Entries[key] = fileState{
						Status:      "done",
						Reason:      "seeded_baseline",
						FirstSeenAt: now,
						UpdatedAt:   now,
					}
					res.Seeded++
					dirty = true
				}
			}
			continue
		}

		var dur time.Duration
		probed := false
		for _, ep := range w.cfg.Endpoints {
			key := ep.BaseURL + "|" + sha
			entry, exists := st.Entries[key]
			if exists {
				if entry.Status == "done" {
					continue
				}
				if entry.Status == "pending" {
					if now.Sub(entry.FirstSeenAt) > w.cfg.PendingExpiry {
						entry.Status = "done"
						entry.Reason = "pending_expired"
						entry.UpdatedAt = now
						st.Entries[key] = entry
						dirty = true
						res.Ignored++
						continue
					}
					if !entry.NextCheckAt.IsZero() && now.Before(entry.NextCheckAt) {
						res.Pending++
						continue
					}
				}
			}

			if !probed {
				d, pErr := w.cfg.Prober(ctx, f.path)
				if pErr != nil {
					w.cfg.Logger.Warn("probe duration failed", "path", f.path, "err", pErr)
					res.Errors++
					break
				}
				dur = d
				probed = true
			}
			if dur < w.cfg.MinDuration {
				st.Entries[key] = fileState{
					Status:      "done",
					Reason:      "too_short",
					FirstSeenAt: now,
					UpdatedAt:   now,
				}
				dirty = true
				res.Ignored++
				continue
			}

			endUTC := inferRecordingEndUTC(f.path, f.modTime, w.cfg.Location)
			startUTC := endUTC.Add(-dur)
			device := w.inferDevice(f.path)
			checkReq := CheckRequest{
				SHA256:      sha,
				StartUTC:    startUTC,
				EndUTC:      endUTC,
				DurationSec: int(dur.Seconds()),
				Device:      device,
			}

			dec, cErr := w.callCheck(ctx, ep, checkReq)
			if cErr != nil {
				w.cfg.Logger.Warn("audio check failed", "endpoint", ep.BaseURL, "sha", sha[:12], "err", cErr)
				res.Errors++
				continue
			}

			firstSeen := now
			if exists && !entry.FirstSeenAt.IsZero() {
				firstSeen = entry.FirstSeenAt
			}

			switch dec.Decision {
			case DecisionIgnore:
				st.Entries[key] = fileState{
					Status:      "done",
					Reason:      dec.Reason,
					FirstSeenAt: firstSeen,
					UpdatedAt:   now,
				}
				dirty = true
				res.Ignored++
			case DecisionPending:
				retry := dec.RetryAfterSec
				if retry <= 0 {
					retry = 300
				}
				st.Entries[key] = fileState{
					Status:      "pending",
					Reason:      dec.Reason,
					FirstSeenAt: firstSeen,
					NextCheckAt: now.Add(time.Duration(retry) * time.Second),
					UpdatedAt:   now,
				}
				dirty = true
				res.Pending++
			case DecisionUpload:
				if uErr := w.transcodeAndUpload(ctx, ep, f.path, sha, dec.Mode, dec.MeetingUID, device, "", int(dur.Seconds()), false); uErr != nil {
					w.cfg.Logger.Warn("audio upload failed", "endpoint", ep.BaseURL, "sha", sha[:12], "err", uErr)
					res.Errors++
					continue
				}
				st.Entries[key] = fileState{
					Status:      "done",
					Reason:      "uploaded:" + dec.Mode,
					FirstSeenAt: firstSeen,
					UpdatedAt:   now,
				}
				dirty = true
				res.Uploaded++
			default:
				w.cfg.Logger.Warn("unknown audio check decision", "decision", dec.Decision)
				res.Errors++
			}
		}
	}

	if dirty {
		if err := saveState(w.cfg.StatePath, st); err != nil {
			return res, err
		}
	}
	return res, nil
}

// UploadOne transcodes one local recording to a scratch MP3 in /tmp and uploads it directly
// using manual override headers for spontaneous or ad-hoc uploads from a laptop or workstation.
func UploadOne(ctx context.Context, ep Endpoint, srcPath, mode, title, device string, prober func(context.Context, string) (time.Duration, error), transcoder func(context.Context, string, string) error, client *http.Client) (UploadResponse, error) {
	ep.BaseURL = strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/")
	ep.Token = strings.TrimSpace(ep.Token)
	if ep.BaseURL == "" || ep.Token == "" {
		return UploadResponse{}, errors.New("audiowatch: endpoint URL and token are required")
	}
	if mode == "" {
		mode = ModeQuarantine
	}
	if prober == nil {
		prober = FFProbeDuration
	}
	if transcoder == nil {
		transcoder = FFmpegTranscodeMP3
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	sha, err := hashFileSHA256(srcPath)
	if err != nil {
		return UploadResponse{}, err
	}
	dur, err := prober(ctx, srcPath)
	if err != nil {
		dur = 0
	}
	tmpPath := filepath.Join(os.TempDir(), fmt.Sprintf("ghostteam-upload-%s-%d.mp3", sha[:12], time.Now().UnixNano()))
	defer func() { _ = os.Remove(tmpPath) }()
	if err := transcoder(ctx, srcPath, tmpPath); err != nil {
		return UploadResponse{}, fmt.Errorf("transcode mp3: %w", err)
	}
	return streamUploadMP3(ctx, client, ep, tmpPath, sha, mode, "", device, title, int(dur.Seconds()), true)
}

type discoveredFile struct {
	path    string
	modTime time.Time
}

func (w *Watcher) discoverSettledFiles() ([]discoveredFile, error) {
	now := w.cfg.Now()
	var out []discoveredFile
	err := filepath.WalkDir(w.cfg.Dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if strings.HasPrefix(name, ".") && p != w.cfg.Dir {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") || strings.Contains(name, ".syncthing.") || strings.HasSuffix(strings.ToLower(name), ".tmp") {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(name))
		if !audioExts[ext] {
			return nil
		}
		info, iErr := d.Info()
		if iErr != nil {
			return nil
		}
		if info.Size() < w.cfg.MinFileBytes {
			return nil
		}
		if now.Sub(info.ModTime()) < w.cfg.SettleWindow {
			return nil
		}
		if !w.cfg.Since.IsZero() && info.ModTime().Before(w.cfg.Since) {
			return nil
		}
		out = append(out, discoveredFile{path: p, modTime: info.ModTime()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].modTime.Before(out[j].modTime)
	})
	return out, nil
}

func (w *Watcher) inferDevice(filePath string) string {
	if strings.TrimSpace(w.cfg.Device) != "" {
		return strings.TrimSpace(w.cfg.Device)
	}
	rel, err := filepath.Rel(w.cfg.Dir, filePath)
	if err == nil {
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) >= 2 && strings.TrimSpace(parts[0]) != "" {
			return parts[0]
		}
	}
	host, _ := os.Hostname()
	return host
}

func (w *Watcher) callCheck(ctx context.Context, ep Endpoint, req CheckRequest) (CheckResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return CheckResponse{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.BaseURL+"/api/audio/check", bytes.NewReader(body))
	if err != nil {
		return CheckResponse{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+ep.Token)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := w.cfg.HTTPClient.Do(httpReq)
	if err != nil {
		return CheckResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return CheckResponse{}, fmt.Errorf("check status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out CheckResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return CheckResponse{}, fmt.Errorf("decode check response: %w", err)
	}
	return out, nil
}

func (w *Watcher) transcodeAndUpload(ctx context.Context, ep Endpoint, srcPath, sha, mode, meetingUID, device, title string, durationSec int, manual bool) error {
	tmpPath := filepath.Join(os.TempDir(), fmt.Sprintf("ghostteam-watch-%s-%d.mp3", sha[:12], time.Now().UnixNano()))
	defer func() {
		_ = os.Remove(tmpPath)
	}()
	if err := w.cfg.Transcoder(ctx, srcPath, tmpPath); err != nil {
		return fmt.Errorf("transcode scratch mp3: %w", err)
	}
	_, err := streamUploadMP3(ctx, w.cfg.HTTPClient, ep, tmpPath, sha, mode, meetingUID, device, title, durationSec, manual)
	return err
}

func streamUploadMP3(ctx context.Context, client *http.Client, ep Endpoint, mp3Path, sha, mode, meetingUID, device, title string, durationSec int, manual bool) (UploadResponse, error) {
	f, err := os.Open(mp3Path)
	if err != nil {
		return UploadResponse{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return UploadResponse{}, err
	}
	if info.Size() == 0 {
		return UploadResponse{}, errors.New("transcoded mp3 is empty")
	}
	if info.Size() > MaxUploadBytes {
		return UploadResponse{}, fmt.Errorf("transcoded mp3 exceeds %d-byte limit (%d bytes)", MaxUploadBytes, info.Size())
	}

	uploadSHA, err := hashFileSHA256(mp3Path)
	if err != nil {
		return UploadResponse{}, fmt.Errorf("hash transcoded mp3: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.BaseURL+"/api/audio/upload", f)
	if err != nil {
		return UploadResponse{}, err
	}
	httpReq.ContentLength = info.Size()
	httpReq.Header.Set("Authorization", "Bearer "+ep.Token)
	httpReq.Header.Set("Content-Type", "audio/mpeg")
	httpReq.Header.Set(HeaderAudioSHA256, sha)
	httpReq.Header.Set(HeaderUploadSHA256, uploadSHA)
	if mode != "" {
		httpReq.Header.Set(HeaderAudioMode, mode)
	}
	if meetingUID != "" {
		httpReq.Header.Set(HeaderMeetingUID, meetingUID)
	}
	if device != "" {
		httpReq.Header.Set(HeaderDevice, device)
	}
	if title != "" {
		httpReq.Header.Set(HeaderTitle, title)
	}
	if durationSec > 0 {
		httpReq.Header.Set(HeaderDurationSec, strconv.Itoa(durationSec))
	}
	if manual {
		httpReq.Header.Set(HeaderManual, "true")
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return UploadResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return UploadResponse{}, fmt.Errorf("upload status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out UploadResponse
	_ = json.Unmarshal(raw, &out)
	return out, nil
}

// inferRecordingEndUTC parses MacWhisper's local filename timestamp (YYYY-MM-DD HH_MM_SS) when present,
// falling back to file mtime. MacWhisper stamps recording stop time in "New Recording ..." filenames.
func inferRecordingEndUTC(filePath string, modTime time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.Local
	}
	base := filepath.Base(filePath)
	if m := filenameTimeRE.FindStringSubmatch(base); len(m) == 5 {
		tsStr := fmt.Sprintf("%s %s:%s:%s", m[1], m[2], m[3], m[4])
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", tsStr, loc); err == nil {
			return t.UTC()
		}
	}
	return modTime.UTC()
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// FFProbeDuration runs ffprobe to inspect an audio file's exact duration without modifying the file.
func FFProbeDuration(ctx context.Context, path string) (time.Duration, error) {
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		path,
	)
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("ffprobe %q: %w", path, err)
	}
	secs, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil || secs <= 0 {
		return 0, fmt.Errorf("parse ffprobe duration %q: %w", strings.TrimSpace(string(out)), err)
	}
	return time.Duration(secs * float64(time.Second)), nil
}

// FFmpegTranscodeMP3 transcodes srcPath into a speech-optimized 32 kbps 16 kHz mono MP3 at dstMP3Path.
func FFmpegTranscodeMP3(ctx context.Context, srcPath, dstMP3Path string) error {
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-y",
		"-nostdin",
		"-loglevel", "error",
		"-i", srcPath,
		"-vn",
		"-ac", "1",
		"-ar", "16000",
		"-b:a", "32k",
		"-f", "mp3",
		dstMP3Path,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg transcode: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func loadState(path string) (stateStore, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return stateStore{Entries: make(map[string]fileState)}, nil
	}
	if err != nil {
		return stateStore{}, err
	}
	var st stateStore
	if err := json.Unmarshal(raw, &st); err != nil {
		return stateStore{}, fmt.Errorf("parse state %q: %w", path, err)
	}
	if st.Entries == nil {
		st.Entries = make(map[string]fileState)
	}
	return st, nil
}

func saveState(path string, st stateStore) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
