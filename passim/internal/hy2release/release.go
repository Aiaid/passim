// Package hy2release resolves upstream Hysteria 2 application releases to
// immutable references in the upstream project's Docker Hub repository.
package hy2release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const Repository = "tobyxdd/hysteria"

var (
	versionRE = regexp.MustCompile(`^v2\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)
	digestRE  = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

func IsPinned(ref string) bool {
	digest, ok := strings.CutPrefix(ref, Repository+"@")
	return ok && digestRE.MatchString(digest)
}

// Compare orders exact upstream stable v2 versions, including the v prefix.
func Compare(a, b string) (int, error) {
	left, right := versionRE.FindStringSubmatch(a), versionRE.FindStringSubmatch(b)
	if left == nil || right == nil {
		return 0, errors.New("unknown stable Hysteria version")
	}
	for i := 1; i < len(left); i++ {
		x, _ := strconv.Atoi(left[i])
		y, _ := strconv.Atoi(right[i])
		if x < y {
			return -1, nil
		}
		if x > y {
			return 1, nil
		}
	}
	return 0, nil
}

func Resolve(ctx context.Context) (version, pinnedRef string, err error) {
	client := &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	return resolve(ctx, client)
}

func resolve(ctx context.Context, client *http.Client) (string, string, error) {
	var release struct {
		Tag        string `json:"tag_name"`
		Draft      *bool  `json:"draft"`
		Prerelease *bool  `json:"prerelease"`
	}
	if err := readJSON(ctx, client, "https://api.github.com/repos/HyNetworkS/hysteria/releases/latest", &release); err != nil {
		return "", "", fmt.Errorf("check upstream release: %w", err)
	}
	version, app := strings.CutPrefix(release.Tag, "app/")
	if !app || !versionRE.MatchString(version) || release.Draft == nil || *release.Draft || release.Prerelease == nil || *release.Prerelease {
		return "", "", errors.New("upstream release is not a stable Hysteria 2 application release")
	}
	var tag struct{ Name, Digest string }
	if err := readJSON(ctx, client, "https://hub.docker.com/v2/namespaces/tobyxdd/repositories/hysteria/tags/"+version, &tag); err != nil {
		return "", "", fmt.Errorf("resolve stable image: %w", err)
	}
	if tag.Name != version || !digestRE.MatchString(tag.Digest) {
		return "", "", errors.New("registry returned an invalid stable tag or digest")
	}
	return version, Repository + "@" + tag.Digest, nil
}

func readJSON(ctx context.Context, client *http.Client, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("upstream unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("upstream HTTP %d", resp.StatusCode)
	}
	const maxBody = 4 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(b) > maxBody || json.Unmarshal(b, out) != nil {
		return errors.New("invalid upstream response")
	}
	return nil
}
