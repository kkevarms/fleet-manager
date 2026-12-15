package minerconfig

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type githubRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

type AvailableUpdate struct {
	Version     string
	DownloadURL string
}

// CheckGithubUpdate hits GitHub's own "latest release" endpoint for the
// profile's repo and resolves the asset for osKey ("linux","windows",...)
// by substituting {version} into that OS's AssetPattern. GitHub publishes
// no checksum on a plain release asset, so this only tells you a newer
// tag+file exist — it doesn't verify the download; that still needs a
// checksum published elsewhere (e.g. a .sha256 asset) to be trustworthy.
func CheckGithubUpdate(p MinerProfile, osKey, currentVersion string) (*AvailableUpdate, error) {
	if p.Update == nil || p.Update.Source != "github_releases" {
		return nil, fmt.Errorf("profile %s has no github_releases update source", p.ID)
	}
	pattern, ok := p.Update.AssetPattern[osKey]
	if !ok {
		return nil, fmt.Errorf("profile %s: no asset pattern for os %q", p.ID, osKey)
	}

	url := "https://api.github.com/repos/" + p.Update.Repo + "/releases/latest"
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github releases/latest for %s: HTTP %d", p.Update.Repo, resp.StatusCode)
	}

	var rel githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, err
	}
	if rel.TagName == currentVersion {
		return nil, nil // already current
	}

	wantName := strings.ReplaceAll(pattern, "{version}", rel.TagName)
	for _, a := range rel.Assets {
		if a.Name == wantName {
			return &AvailableUpdate{Version: rel.TagName, DownloadURL: a.BrowserDownloadURL}, nil
		}
	}
	return nil, fmt.Errorf("release %s found but no asset named %q (release may not have published an os-specific build this time)", rel.TagName, wantName)
}
