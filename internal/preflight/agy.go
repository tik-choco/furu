package preflight

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/tik-choco/furu/internal/cli"
	"github.com/tik-choco/furu/internal/usage"
)

func (c *checker) checkAgy(options Options) string {
	path, err := c.lookPath("agy")
	if err != nil {
		c.log("agy: PATH に見つかりません")
		return ""
	}
	if !options.Versions {
		return path
	}
	version, err := c.version(path, "--version")
	if err != nil {
		c.log("agy: バージョンを取得できません: %v", err)
		return path
	}
	// agy update has no check-only option. Compare the official release
	// tag before calling it, and never update if checking the tag failed.
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	latest, err := c.agyLatest(ctx)
	if err != nil {
		c.log("agy %s: 最新版不明（更新をスキップ）: %v", version, err)
		return path
	}
	c.updateIfOld("agy", path, version, latest, "GitHub", options.Update)
	return path
}

func latestAgy(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/google-antigravity/antigravity-cli/releases/latest", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("release API: HTTP %d", resp.StatusCode)
	}
	var release struct {
		Tag string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&release); err != nil {
		return "", err
	}
	return parseVersion(release.Tag)
}

// CheckAgyLogin is used by doctor. Normal adaptive launches use their usage
// snapshot instead, avoiding a redundant agy usage query.
func CheckAgyLogin(path string, stderr io.Writer) {
	if path == "" {
		return
	}
	snap := usage.ProbeAgy(context.Background(), path, cli.Command)
	ReportAgyLogin(snap, stderr)
}

// ReportAgyLogin reuses an already queried usage snapshot (e.g. doctor).
func ReportAgyLogin(snap usage.Snapshot, stderr io.Writer) {
	c := checker{stderr: stderr}
	switch {
	case snap.Unavailable:
		c.log("agy: %s", snap.Error)
	case snap.Error != "":
		c.log("agy: 利用枠・ログイン状態を確認できません: %s", snap.Error)
	default:
		c.log("agy: ログイン済み（利用枠取得成功）")
	}
}
