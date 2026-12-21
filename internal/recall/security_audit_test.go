package recall

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSecurityAuditRecallWebhookFailClosedAndSSRFGuard(t *testing.T) {
	// Empty webhook secret must fail closed.
	cli := NewClient(Config{APIKey: "rk_test", WebhookSecret: ""})
	if err := cli.VerifyWebhook(http.Header{}, []byte(`{}`)); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature when webhook secret is empty, got %v", err)
	}

	// Redirect to unsafe internal metadata host must be blocked.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/computeMetadata/v1/", http.StatusFound)
	}))
	defer redirSrv.Close()

	cli2 := NewClient(Config{APIKey: "rk_test", BaseURL: redirSrv.URL})
	cli2.SetHTTPClient(redirSrv.Client())
	if _, err := cli2.DownloadMedia(context.Background(), redirSrv.URL+"/redirect", 1024); err == nil {
		t.Fatal("expected redirect to metadata IP to be rejected")
	}

	// Prefix-spoofed host and private IPs must be rejected.
	for _, bad := range []string{
		redirSrv.URL + ".evil.com/audio.mp3",
		"https://169.254.169.254/computeMetadata/v1/",
		"https://10.0.0.1/audio.mp3",
		"https://localhost/audio.mp3",
		"http://cdn.example.com/audio.mp3",
	} {
		if _, err := cli2.DownloadMedia(context.Background(), bad, 1024); err == nil {
			t.Fatalf("expected unsafe media URL %q to be rejected", bad)
		}
	}
}
