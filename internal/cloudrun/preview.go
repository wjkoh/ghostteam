package cloudrun

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var nonRevisionCharRe = regexp.MustCompile(`[^a-z0-9-]+`)

// PRPreviewRequest describes an ephemeral per-PR tagged Cloud Run preview deployment.
type PRPreviewRequest struct {
	Repo            string
	PRNumber        int
	Branch          string
	HeadSHA         string
	CloudRunService string
	GCPProject      string
	Region          string
	ArtifactRepo    string
	Public          bool
	ContainerPort   int
	ContainerArgs   []string
}

// PRPreviewResult captures the deployed Cloud Run tagged revision and its live HTTPS URL.
type PRPreviewResult struct {
	Tag          string `json:"tag"`
	RevisionName string `json:"revision_name"`
	Image        string `json:"image"`
	URL          string `json:"url"`
}

// PRPreviewCleanupRequest identifies a PR traffic tag to remove when a PR closes or merges.
type PRPreviewCleanupRequest struct {
	PRNumber        int
	CloudRunService string
	GCPProject      string
	Region          string
}

// PreviewTagName returns the canonical Cloud Run traffic tag for a pull request number.
func PreviewTagName(prNumber int) string {
	return fmt.Sprintf("pr-%d", prNumber)
}

func sanitizeRevisionName(service string, prNumber int, headSHA string) string {
	short := strings.ToLower(strings.TrimSpace(headSHA))
	if len(short) > 7 {
		short = short[:7]
	}
	if short == "" {
		short = "head"
	}
	raw := strings.ToLower(fmt.Sprintf("%s-pr-%d-%s", strings.TrimSpace(service), prNumber, short))
	clean := strings.Trim(nonRevisionCharRe.ReplaceAllString(raw, "-"), "-")
	if len(clean) > 63 {
		clean = strings.TrimRight(clean[:63], "-")
	}
	return clean
}

func (c *Client) cloudBuildBaseURL() string {
	if c.cfg.BaseURL != "" && c.cfg.BaseURL != "https://run.googleapis.com" {
		// Hermetic test override routes all GCP REST calls to the same mock httptest server.
		return c.cfg.BaseURL
	}
	return "https://cloudbuild.googleapis.com"
}

func (c *Client) doGCPJSON(ctx context.Context, method, endpoint string, body any) (int, []byte, error) {
	tok, err := c.tokens.Token(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("cloudrun preview auth: %w", err)
	}
	var reader io.Reader
	if body != nil {
		raw, mErr := json.Marshal(body)
		if mErr != nil {
			return 0, nil, fmt.Errorf("marshal request: %w", mErr)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, rawResp, nil
}

// DeployPRPreview builds a container image from a public repository's PR branch via Cloud Build
// and deploys an isolated scale-to-zero Cloud Run tagged revision (`pr-<N>`).
func (c *Client) DeployPRPreview(ctx context.Context, req PRPreviewRequest) (PRPreviewResult, error) {
	if c == nil {
		return PRPreviewResult{}, ErrNotConfigured
	}
	project := strings.TrimSpace(req.GCPProject)
	if project == "" {
		project = c.cfg.Project
	}
	region := strings.TrimSpace(req.Region)
	if region == "" {
		region = c.cfg.Region
	}
	service := strings.TrimSpace(req.CloudRunService)
	repo := strings.TrimSpace(req.Repo)
	branch := strings.TrimSpace(req.Branch)
	artifactRepo := strings.TrimRight(strings.TrimSpace(req.ArtifactRepo), "/")
	if project == "" || region == "" || service == "" || repo == "" || branch == "" || artifactRepo == "" || req.PRNumber <= 0 {
		return PRPreviewResult{}, fmt.Errorf("cloudrun preview: missing required fields")
	}
	port := req.ContainerPort
	if port <= 0 {
		port = 8090
	}
	shortSHA := strings.ToLower(strings.TrimSpace(req.HeadSHA))
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}
	if shortSHA == "" {
		shortSHA = "head"
	}
	tag := PreviewTagName(req.PRNumber)
	revName := sanitizeRevisionName(service, req.PRNumber, shortSHA)
	image := fmt.Sprintf("%s/%s:%s-%s", artifactRepo, service, tag, shortSHA)

	if !isSafeGitHubSlug(repo) {
		return PRPreviewResult{}, fmt.Errorf("cloudrun: unsafe repo slug %q", repo)
	}
	if !isSafeGitBranch(branch) {
		return PRPreviewResult{}, fmt.Errorf("cloudrun: unsafe git branch %q", branch)
	}
	// 1. Trigger Cloud Build to clone the PR branch and build + push the container image.
	buildEndpoint := fmt.Sprintf("%s/v1/projects/%s/locations/%s/builds",
		c.cloudBuildBaseURL(), url.PathEscape(project), url.PathEscape(region))
	buildReq := map[string]any{
		"steps": []map[string]any{
			{
				"name": "gcr.io/cloud-builders/git",
				"args": []string{"clone", "--depth", "1", "--branch", branch, "--", "https://github.com/" + repo + ".git", "."},
			},
			{
				"name": "gcr.io/cloud-builders/docker",
				"env":  []string{"DOCKER_BUILDKIT=1"},
				"args": []string{"build", "--build-arg", "VERSION=" + tag + "-" + shortSHA, "-t", image, "."},
			},
		},
		"images":  []string{image},
		"timeout": "600s",
	}
	status, raw, err := c.doGCPJSON(ctx, http.MethodPost, buildEndpoint, buildReq)
	if err != nil {
		return PRPreviewResult{}, fmt.Errorf("cloudbuild submit: %w", err)
	}
	if status < 200 || status >= 300 {
		return PRPreviewResult{}, fmt.Errorf("cloudbuild submit HTTP %d: %s", status, strings.TrimSpace(string(raw)))
	}
	var buildOp struct {
		Metadata struct {
			Build struct {
				ID string `json:"id"`
			} `json:"build"`
		} `json:"metadata"`
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &buildOp)
	buildID := strings.TrimSpace(buildOp.Metadata.Build.ID)
	if buildID == "" {
		buildID = strings.TrimSpace(buildOp.ID)
	}
	if buildID == "" {
		return PRPreviewResult{}, fmt.Errorf("cloudbuild submit returned empty build id")
	}

	// Poll Cloud Build until terminal status.
	pollBuildURL := fmt.Sprintf("%s/v1/projects/%s/locations/%s/builds/%s",
		c.cloudBuildBaseURL(), url.PathEscape(project), url.PathEscape(region), url.PathEscape(buildID))
	pollInterval := 4 * time.Second
	if c.cfg.BaseURL != "https://run.googleapis.com" {
		pollInterval = 5 * time.Millisecond
	}
	deadline := time.Now().Add(10 * time.Minute)
	for {
		bStatus, bRaw, bErr := c.doGCPJSON(ctx, http.MethodGet, pollBuildURL, nil)
		if bErr != nil {
			return PRPreviewResult{}, fmt.Errorf("cloudbuild poll: %w", bErr)
		}
		if bStatus < 200 || bStatus >= 300 {
			return PRPreviewResult{}, fmt.Errorf("cloudbuild poll HTTP %d: %s", bStatus, strings.TrimSpace(string(bRaw)))
		}
		var bState struct {
			Status string `json:"status"`
			LogURL string `json:"logUrl"`
		}
		_ = json.Unmarshal(bRaw, &bState)
		switch strings.ToUpper(strings.TrimSpace(bState.Status)) {
		case "SUCCESS":
			goto buildDone
		case "FAILURE", "INTERNAL_ERROR", "TIMEOUT", "CANCELLED", "EXPIRED":
			return PRPreviewResult{}, fmt.Errorf("cloudbuild %s failed with status %s (%s)", buildID, bState.Status, bState.LogURL)
		}
		if time.Now().After(deadline) {
			return PRPreviewResult{}, fmt.Errorf("cloudbuild %s timed out waiting for completion", buildID)
		}
		select {
		case <-ctx.Done():
			return PRPreviewResult{}, ctx.Err()
		case <-time.After(pollInterval):
		}
	}

buildDone:
	// 2. Fetch existing Cloud Run v2 service (if any) to preserve sibling PR traffic tags.
	svcURL := fmt.Sprintf("%s/v2/projects/%s/locations/%s/services/%s",
		c.cfg.BaseURL, url.PathEscape(project), url.PathEscape(region), url.PathEscape(service))
	getStatus, getRaw, err := c.doGCPJSON(ctx, http.MethodGet, svcURL, nil)
	if err != nil {
		return PRPreviewResult{}, fmt.Errorf("cloudrun get service: %w", err)
	}
	serviceExists := getStatus >= 200 && getStatus < 300
	if !serviceExists && getStatus != http.StatusNotFound {
		return PRPreviewResult{}, fmt.Errorf("cloudrun get service HTTP %d: %s", getStatus, strings.TrimSpace(string(getRaw)))
	}

	type trafficTarget struct {
		Type     string `json:"type"`
		Revision string `json:"revision,omitempty"`
		Percent  int    `json:"percent,omitempty"`
		Tag      string `json:"tag,omitempty"`
	}
	var traffic []trafficTarget
	hasLatest := false
	if serviceExists {
		var existing struct {
			Traffic []trafficTarget `json:"traffic"`
		}
		_ = json.Unmarshal(getRaw, &existing)
		for _, tr := range existing.Traffic {
			if strings.EqualFold(tr.Tag, tag) {
				continue
			}
			if tr.Type == "TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST" && tr.Tag == "" {
				hasLatest = true
			}
			traffic = append(traffic, tr)
		}
	}
	if !hasLatest {
		traffic = append(traffic, trafficTarget{
			Type:    "TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST",
			Percent: 100,
		})
	}
	traffic = append(traffic, trafficTarget{
		Type:     "TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION",
		Revision: revName,
		Percent:  0,
		Tag:      tag,
	})

	container := map[string]any{
		"image": image,
		"ports": []map[string]any{{"containerPort": port}},
		"resources": map[string]any{
			"limits": map[string]string{
				"cpu":    "1",
				"memory": "256Mi",
			},
			"cpuIdle": true,
		},
	}
	if len(req.ContainerArgs) > 0 {
		container["args"] = req.ContainerArgs
	}
	svcBody := map[string]any{
		"ingress": "INGRESS_TRAFFIC_ALL",
		"template": map[string]any{
			"revision": revName,
			"scaling": map[string]int{
				"minInstanceCount": 0,
				"maxInstanceCount": 2,
			},
			"containers": []map[string]any{container},
		},
		"traffic": traffic,
	}

	var opStatus int
	var opRaw []byte
	if serviceExists {
		opStatus, opRaw, err = c.doGCPJSON(ctx, http.MethodPatch, svcURL, svcBody)
	} else {
		createURL := fmt.Sprintf("%s/v2/projects/%s/locations/%s/services?serviceId=%s",
			c.cfg.BaseURL, url.PathEscape(project), url.PathEscape(region), url.QueryEscape(service))
		opStatus, opRaw, err = c.doGCPJSON(ctx, http.MethodPost, createURL, svcBody)
	}
	if err != nil {
		return PRPreviewResult{}, fmt.Errorf("cloudrun deploy preview: %w", err)
	}
	if opStatus < 200 || opStatus >= 300 {
		return PRPreviewResult{}, fmt.Errorf("cloudrun deploy preview HTTP %d: %s", opStatus, strings.TrimSpace(string(opRaw)))
	}

	// Poll Cloud Run LRO if returned.
	var lro struct {
		Name string `json:"name"`
		Done bool   `json:"done"`
	}
	_ = json.Unmarshal(opRaw, &lro)
	if strings.TrimSpace(lro.Name) != "" && !lro.Done {
		opURL := fmt.Sprintf("%s/v2/%s", c.cfg.BaseURL, strings.TrimLeft(lro.Name, "/"))
		opDeadline := time.Now().Add(5 * time.Minute)
		for {
			oStatus, oRaw, oErr := c.doGCPJSON(ctx, http.MethodGet, opURL, nil)
			if oErr != nil {
				return PRPreviewResult{}, fmt.Errorf("cloudrun poll op: %w", oErr)
			}
			if oStatus < 200 || oStatus >= 300 {
				return PRPreviewResult{}, fmt.Errorf("cloudrun poll op HTTP %d: %s", oStatus, strings.TrimSpace(string(oRaw)))
			}
			var opState struct {
				Done  bool `json:"done"`
				Error *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal(oRaw, &opState)
			if opState.Done {
				if opState.Error != nil && opState.Error.Message != "" {
					return PRPreviewResult{}, fmt.Errorf("cloudrun preview op failed: %s", opState.Error.Message)
				}
				break
			}
			if time.Now().After(opDeadline) {
				return PRPreviewResult{}, fmt.Errorf("cloudrun preview op timed out")
			}
			select {
			case <-ctx.Done():
				return PRPreviewResult{}, ctx.Err()
			case <-time.After(pollInterval):
			}
		}
	}

	// Set public invoker binding on newly created public demo preview services.
	if !serviceExists && req.Public {
		iamURL := svcURL + ":setIamPolicy"
		_, _, _ = c.doGCPJSON(ctx, http.MethodPost, iamURL, map[string]any{
			"policy": map[string]any{
				"bindings": []map[string]any{
					{
						"role":    "roles/run.invoker",
						"members": []string{"allUsers"},
					},
				},
			},
		})
	}

	// Read back the exact tagged HTTPS URL from trafficStatuses.
	finalStatus, finalRaw, err := c.doGCPJSON(ctx, http.MethodGet, svcURL, nil)
	if err != nil {
		return PRPreviewResult{}, fmt.Errorf("cloudrun read preview url: %w", err)
	}
	if finalStatus < 200 || finalStatus >= 300 {
		return PRPreviewResult{}, fmt.Errorf("cloudrun read preview url HTTP %d: %s", finalStatus, strings.TrimSpace(string(finalRaw)))
	}
	var finalSvc struct {
		URI             string `json:"uri"`
		TrafficStatuses []struct {
			Tag string `json:"tag"`
			URI string `json:"uri"`
		} `json:"trafficStatuses"`
	}
	_ = json.Unmarshal(finalRaw, &finalSvc)
	previewURL := ""
	for _, ts := range finalSvc.TrafficStatuses {
		if strings.EqualFold(ts.Tag, tag) && strings.TrimSpace(ts.URI) != "" {
			previewURL = strings.TrimRight(strings.TrimSpace(ts.URI), "/")
			break
		}
	}
	if previewURL == "" {
		previewURL = strings.TrimRight(strings.TrimSpace(finalSvc.URI), "/")
	}
	return PRPreviewResult{
		Tag:          tag,
		RevisionName: revName,
		Image:        image,
		URL:          previewURL,
	}, nil
}

// RemovePRPreviewTag removes a PR's traffic tag (`pr-<N>`) from the shared Cloud Run preview service.
func (c *Client) RemovePRPreviewTag(ctx context.Context, req PRPreviewCleanupRequest) error {
	if c == nil || req.PRNumber <= 0 {
		return nil
	}
	project := strings.TrimSpace(req.GCPProject)
	if project == "" {
		project = c.cfg.Project
	}
	region := strings.TrimSpace(req.Region)
	if region == "" {
		region = c.cfg.Region
	}
	service := strings.TrimSpace(req.CloudRunService)
	if project == "" || region == "" || service == "" {
		return nil
	}
	svcURL := fmt.Sprintf("%s/v2/projects/%s/locations/%s/services/%s",
		c.cfg.BaseURL, url.PathEscape(project), url.PathEscape(region), url.PathEscape(service))
	getStatus, getRaw, err := c.doGCPJSON(ctx, http.MethodGet, svcURL, nil)
	if err != nil {
		return fmt.Errorf("cloudrun get service for cleanup: %w", err)
	}
	if getStatus == http.StatusNotFound {
		return nil
	}
	if getStatus < 200 || getStatus >= 300 {
		return fmt.Errorf("cloudrun get service for cleanup HTTP %d: %s", getStatus, strings.TrimSpace(string(getRaw)))
	}

	var existing struct {
		Traffic []map[string]any `json:"traffic"`
	}
	if err := json.Unmarshal(getRaw, &existing); err != nil {
		return err
	}
	tag := PreviewTagName(req.PRNumber)
	var kept []map[string]any
	removed := false
	for _, tr := range existing.Traffic {
		if t, _ := tr["tag"].(string); strings.EqualFold(strings.TrimSpace(t), tag) {
			removed = true
			continue
		}
		kept = append(kept, tr)
	}
	if !removed {
		return nil
	}
	patchURL := svcURL + "?updateMask=traffic"
	pStatus, pRaw, err := c.doGCPJSON(ctx, http.MethodPatch, patchURL, map[string]any{"traffic": kept})
	if err != nil {
		return fmt.Errorf("cloudrun cleanup tag %s: %w", tag, err)
	}
	if pStatus < 200 || pStatus >= 300 {
		return fmt.Errorf("cloudrun cleanup tag %s HTTP %d: %s", tag, pStatus, strings.TrimSpace(string(pRaw)))
	}
	return nil
}

func isSafeGitHubSlug(slug string) bool {
	parts := strings.Split(slug, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	for _, p := range parts {
		if strings.HasPrefix(p, "-") || strings.Contains(p, "..") {
			return false
		}
		for _, r := range p {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
				return false
			}
		}
	}
	return true
}

func isSafeGitBranch(branch string) bool {
	if branch == "" || len(branch) > 200 || strings.HasPrefix(branch, "-") || strings.Contains(branch, "..") {
		return false
	}
	for _, r := range branch {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '/') {
			return false
		}
	}
	return true
}
