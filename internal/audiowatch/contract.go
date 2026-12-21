package audiowatch

import "time"

const (
	DecisionUpload  = "upload"
	DecisionPending = "pending"
	DecisionIgnore  = "ignore"

	ModeMeeting    = "meeting"
	ModeQuarantine = "quarantine"

	HeaderAudioSHA256  = "X-Audio-SHA256"
	HeaderUploadSHA256 = "X-Upload-SHA256"
	HeaderAudioMode    = "X-Audio-Mode"
	HeaderMeetingUID   = "X-Meeting-UID"
	HeaderDevice       = "X-Device"
	HeaderTitle        = "X-Title"
	HeaderManual       = "X-Manual-Upload"
	HeaderDurationSec  = "X-Duration-Sec"

	MaxUploadBytes = 96 << 20 // 96 MiB (~6.5 hours at 32 kbps mono MP3)
)

// CheckRequest carries metadata only from a dumb local audio watcher to POST /api/audio/check.
// Zero audio bytes, filenames, or transcript text leave the host during this check.
type CheckRequest struct {
	SHA256      string    `json:"sha256"`
	StartUTC    time.Time `json:"start_utc"`
	EndUTC      time.Time `json:"end_utc"`
	DurationSec int       `json:"duration_sec"`
	Device      string    `json:"device"`
}

// CheckResponse carries GhostTeam's authoritative server-side routing decision back to the watcher.
type CheckResponse struct {
	Decision      string `json:"decision"` // "upload" | "pending" | "ignore"
	Mode          string `json:"mode,omitempty"`
	MeetingUID    string `json:"meeting_uid,omitempty"`
	Reason        string `json:"reason"`
	RetryAfterSec int    `json:"retry_after_sec,omitempty"`
}

// UploadResponse acknowledges receipt of a streamed MP3 upload at POST /api/audio/upload.
type UploadResponse struct {
	Status     string `json:"status"` // "accepted" | "processed" | "purged"
	SHA256     string `json:"sha256"`
	Mode       string `json:"mode"`
	MeetingUID string `json:"meeting_uid,omitempty"`
	Reason     string `json:"reason,omitempty"`
}
