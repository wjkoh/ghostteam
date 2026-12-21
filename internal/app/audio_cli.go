package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/wjkoh/ghostteam/internal/audiowatch"
)

type stringListFlag []string

func (s *stringListFlag) String() string { return strings.Join(*s, ",") }
func (s *stringListFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// RunWatchAudioCLI executes `ghostteam watch-audio` as a dumb, read-only local audio watcher.
func RunWatchAudioCLI(args []string) error {
	fs := flag.NewFlagSet("watch-audio", flag.ContinueOnError)
	var (
		dir          = fs.String("dir", "", "Read-only directory containing recorded audio files")
		statePath    = fs.String("state", defaultWatchStatePath(), "Path to local state JSON (kept outside file-sync directories)")
		device       = fs.String("device", "", "Optional device label override")
		interval     = fs.Duration("interval", 60*time.Second, "Polling interval")
		sinceStr     = fs.String("since", "", "Optional RFC3339 lower bound on file mtime")
		seedExisting = fs.Bool("seed-existing", false, "Record existing audio files as baseline done and exit")
		once         = fs.Bool("once", false, "Run a single sweep and exit")
		endpoints    stringListFlag
		tokenFiles   stringListFlag
		tokens       stringListFlag
	)
	fs.Var(&endpoints, "endpoint", "GhostTeam base URL (repeatable)")
	fs.Var(&tokenFiles, "token-file", "Path to file containing bearer token (repeatable, aligned with --endpoint)")
	fs.Var(&tokens, "token", "Direct bearer token (repeatable; prefer --token-file or GHOSTTEAM_AUDIO_INGEST_TOKEN)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	eps, err := resolveEndpoints(endpoints, tokenFiles, tokens)
	if err != nil {
		return err
	}

	var since time.Time
	if strings.TrimSpace(*sinceStr) != "" {
		t, pErr := time.Parse(time.RFC3339, strings.TrimSpace(*sinceStr))
		if pErr != nil {
			return fmt.Errorf("parse --since: %w", pErr)
		}
		since = t
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	w, err := audiowatch.NewWatcher(audiowatch.Config{
		Dir:          *dir,
		StatePath:    *statePath,
		Device:       *device,
		Endpoints:    eps,
		Since:        since,
		SeedExisting: *seedExisting,
		Logger:       logger,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	res, err := w.SweepOnce(ctx)
	if err != nil {
		return err
	}
	logger.Info("watch-audio sweep complete",
		"scanned", res.Scanned,
		"seeded", res.Seeded,
		"uploaded", res.Uploaded,
		"pending", res.Pending,
		"ignored", res.Ignored,
		"errors", res.Errors,
	)
	if *seedExisting || *once {
		return nil
	}

	if *interval < 10*time.Second {
		*interval = 10 * time.Second
	}
	ticker := time.NewTicker(*interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			logger.Info("watch-audio shutting down")
			return nil
		case <-ticker.C:
			res, err := w.SweepOnce(ctx)
			if err != nil {
				logger.Warn("watch-audio sweep error", "err", err)
				continue
			}
			if res.Uploaded > 0 || res.Pending > 0 || res.Errors > 0 {
				logger.Info("watch-audio sweep complete",
					"scanned", res.Scanned,
					"uploaded", res.Uploaded,
					"pending", res.Pending,
					"ignored", res.Ignored,
					"errors", res.Errors,
				)
			}
		}
	}
}

// RunUploadAudioCLI executes `ghostteam upload-audio <file>` for manual ad-hoc uploads.
func RunUploadAudioCLI(args []string) error {
	fs := flag.NewFlagSet("upload-audio", flag.ContinueOnError)
	var (
		endpoint  = fs.String("endpoint", "", "GhostTeam base URL")
		tokenFile = fs.String("token-file", "", "Path to bearer token file")
		token     = fs.String("token", "", "Direct bearer token (optional; defaults to GHOSTTEAM_AUDIO_INGEST_TOKEN)")
		mode      = fs.String("mode", audiowatch.ModeQuarantine, "Upload mode: quarantine or meeting")
		title     = fs.String("title", "", "Optional meeting or session title")
		device    = fs.String("device", "", "Optional device name")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("usage: ghostteam upload-audio [flags] <audio-file>")
	}
	srcPath := fs.Arg(0)

	var tFiles, tVals []string
	if strings.TrimSpace(*tokenFile) != "" {
		tFiles = []string{*tokenFile}
	}
	if strings.TrimSpace(*token) != "" {
		tVals = []string{*token}
	}
	eps, err := resolveEndpoints([]string{*endpoint}, tFiles, tVals)
	if err != nil {
		return err
	}
	dev := strings.TrimSpace(*device)
	if dev == "" {
		dev, _ = os.Hostname()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	resp, err := audiowatch.UploadOne(ctx, eps[0], srcPath, *mode, *title, dev, nil, nil, nil)
	if err != nil {
		return err
	}
	fmt.Printf("Uploaded %s (status=%s mode=%s sha256=%s)\n", srcPath, resp.Status, resp.Mode, resp.SHA256)
	return nil
}

func resolveEndpoints(urls, tokenFiles, tokens []string) ([]audiowatch.Endpoint, error) {
	if len(urls) == 0 {
		return nil, errors.New("at least one --endpoint is required")
	}
	envTok := strings.TrimSpace(os.Getenv("GHOSTTEAM_AUDIO_INGEST_TOKEN"))
	out := make([]audiowatch.Endpoint, 0, len(urls))
	for i, u := range urls {
		u = strings.TrimSpace(u)
		if u == "" {
			return nil, errors.New("empty --endpoint value")
		}
		var tok string
		if i < len(tokenFiles) && strings.TrimSpace(tokenFiles[i]) != "" {
			raw, err := os.ReadFile(expandHome(strings.TrimSpace(tokenFiles[i])))
			if err != nil {
				return nil, fmt.Errorf("read token file %q: %w", tokenFiles[i], err)
			}
			tok = strings.TrimSpace(string(raw))
		} else if i < len(tokens) && strings.TrimSpace(tokens[i]) != "" {
			tok = strings.TrimSpace(tokens[i])
		} else if len(tokenFiles) == 1 && strings.TrimSpace(tokenFiles[0]) != "" {
			raw, err := os.ReadFile(expandHome(strings.TrimSpace(tokenFiles[0])))
			if err != nil {
				return nil, fmt.Errorf("read token file %q: %w", tokenFiles[0], err)
			}
			tok = strings.TrimSpace(string(raw))
		} else if envTok != "" {
			tok = envTok
		}
		if tok == "" {
			return nil, fmt.Errorf("missing bearer token for endpoint %q (set --token-file or GHOSTTEAM_AUDIO_INGEST_TOKEN)", u)
		}
		out = append(out, audiowatch.Endpoint{BaseURL: u, Token: tok})
	}
	return out, nil
}

func defaultWatchStatePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".ghostteam-watch-state.json"
	}
	return filepath.Join(home, ".local", "state", "ghostteam-watch", "state.json")
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
