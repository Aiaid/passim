package hy2release

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestResolve(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	release := `{"tag_name":"app/v2.14.0","draft":false,"prerelease":false}`
	registry := fmt.Sprintf(`{"name":"v2.14.0","digest":"%s"}`, digest)
	for _, tc := range []struct {
		name, release, registry string
		good                    bool
	}{
		{"stable", release, registry, true},
		{"prerelease", strings.Replace(release, "false}", "true}", 1), registry, false},
		{"draft", strings.Replace(release, "false", "true", 1), registry, false},
		{"absent flags", `{"tag_name":"app/v2.14.0"}`, registry, false},
		{"prerelease tag", strings.Replace(release, "2.14.0", "2.14.0-rc.2", 1), registry, false},
		{"different module", strings.Replace(release, "app/", "core/", 1), registry, false},
		{"floating tag", strings.Replace(release, "v2.14.0", "latest", 1), registry, false},
		{"wrong registry tag", release, strings.Replace(registry, "v2.14.0", "latest", 1), false},
		{"invalid digest", release, strings.Replace(registry, "sha256:", "sha1:", 1), false},
		{"upstream error", release, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
				var body string
				switch r.URL.String() {
				case "https://api.github.com/repos/HyNetworkS/hysteria/releases/latest":
					body = tc.release
				case "https://hub.docker.com/v2/namespaces/tobyxdd/repositories/hysteria/tags/v2.14.0":
					body = tc.registry
				default:
					t.Fatalf("unexpected URL %s", r.URL)
				}
				status := 200
				if body == "" {
					status = 503
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			v, ref, err := resolve(context.Background(), client)
			if (err == nil) != tc.good || tc.good && (v != "v2.14.0" || ref != Repository+"@"+digest) {
				t.Fatalf("%q %q %v", v, ref, err)
			}
		})
	}
}

func TestCompare(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{{"v2.9.10", "v2.10.0", -1}, {"v2.11.0", "v2.11.0", 0}, {"v2.11.1", "v2.11.0", 1}} {
		got, err := Compare(tc.a, tc.b)
		if err != nil || got != tc.want {
			t.Fatalf("%s %s = %d, %v", tc.a, tc.b, got, err)
		}
	}
	for _, version := range []string{"2.11.0", "v2", "v2.01.0", "v2.0.1-alpha", "v3.0.1", "latest"} {
		if _, err := Compare(version, "v2.11.0"); err == nil {
			t.Errorf("accepted %s", version)
		}
	}
}
