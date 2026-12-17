package orchestrator

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const sqliteDailyBackupKey = "sqlite_last_backup_day"

// MaybeBackupDatabaseToGCS performs at most one online SQLite VACUUM INTO hot snapshot per UTC day,
// gzips it, and uploads it to the private GCS bucket via keyless workload identity.
func (o *Orchestrator) MaybeBackupDatabaseToGCS(ctx context.Context, now time.Time) (string, error) {
	if o.store == nil || o.cloudrun == nil {
		return "", nil
	}
	uploader, ok := o.cloudrun.(GCSObjectUploader)
	if !ok {
		return "", nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	day := now.UTC().Format("2006-01-02")
	if lastDay, exists, err := o.store.GetRuntimeValue(ctx, sqliteDailyBackupKey); err == nil && exists && strings.TrimSpace(lastDay) == day {
		return "", nil
	}

	tmpDir, err := os.MkdirTemp("", "ghostteam-backup-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	snapPath := filepath.Join(tmpDir, "ghostteam.db")
	if err := o.store.BackupToFile(ctx, snapPath); err != nil {
		return "", fmt.Errorf("sqlite vacuum backup: %w", err)
	}
	rawDB, err := os.ReadFile(snapPath)
	if err != nil {
		return "", err
	}
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	if _, err := gzw.Write(rawDB); err != nil {
		_ = gzw.Close()
		return "", err
	}
	if err := gzw.Close(); err != nil {
		return "", err
	}

	gzBytes := gzBuf.Bytes()
	sum := sha256.Sum256(gzBytes)
	team := strings.TrimSpace(o.wl.TeamID)
	if team == "" {
		team = "default"
	}
	objPath := fmt.Sprintf("backups/%s/ghostteam-%s.db.gz", team, day)
	gsURI, err := uploader.UploadGCSObject(ctx, objPath, "application/gzip", gzBytes)
	if err != nil {
		return "", err
	}
	_ = o.store.SetRuntimeValue(ctx, sqliteDailyBackupKey, day)
	o.log.Info("daily sqlite hot backup uploaded to gcs",
		"uri", gsURI,
		"raw_bytes", len(rawDB),
		"gzip_bytes", len(gzBytes),
		"sha256", hex.EncodeToString(sum[:8]),
	)
	return gsURI, nil
}
