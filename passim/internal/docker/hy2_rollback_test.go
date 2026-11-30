package docker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/go-connections/nat"
)

type rollbackInspector func(*http.Request) (*http.Response, error)

func (fn rollbackInspector) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// Use an in-memory transport: any Docker operation other than these metadata
// reads (including starting an exec or pulling an absent image) fails the test.
func TestHy2RollbackReady(t *testing.T) {
	appID := "abcdefgh-instance"
	oldID := strings.Repeat("a", 64)
	imageID := "sha256:" + strings.Repeat("b", 64)
	for _, tc := range []struct{ scenario, wantError string }{
		{"legacy floating tag", ""},
		{"missing old container", "active managed"},
		{"external compose", "active managed"},
		{"stopped", "active managed"},
		{"different image", "does not match"},
		{"deleted local image", "unavailable locally"},
		{"local ID mismatch", "unavailable locally"},
		{"auto-remove", "retention"},
		{"random port", "invalid published"},
		{"changed binding", "not published as expected"},
		{"missing network", "cannot preserve"},
		{"temporary certificate mount", "not persistent"},
		{"unconfigured data mount", "not persistent"},
		{"deleted config file", "file is unavailable"},
		{"empty private key", "file is unavailable"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			binding := nat.PortBinding{HostIP: "127.0.0.1", HostPort: "41443"}
			info := container.InspectResponse{
				ContainerJSONBase: &container.ContainerJSONBase{ID: oldID, Image: imageID, Name: "/" + hy2Name(appID), State: &container.State{Status: "running", Running: true},
					HostConfig: &container.HostConfig{PortBindings: nat.PortMap{"443/udp": {binding}}, Binds: []string{"/synthetic/certs:/etc/passim-ssl:ro"},
						Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "synthetic", Target: "/etc/hysteria", VolumeOptions: &mount.VolumeOptions{Subpath: "app/configs"}}}}},
				Config:          &container.Config{Image: "tobyxdd/hysteria", Labels: map[string]string{"io.passim.app.id": appID, "io.passim.app.template": "hysteria", "io.passim.managed": "true"}},
				NetworkSettings: &container.NetworkSettings{NetworkSettingsBase: container.NetworkSettingsBase{Ports: nat.PortMap{"443/udp": {binding}}}, Networks: map[string]*network.EndpointSettings{"test": {}}},
				Mounts:          []container.MountPoint{{Type: mount.TypeVolume, Name: "synthetic", Destination: "/etc/hysteria"}, {Type: mount.TypeBind, Source: "/synthetic/certs", Destination: "/etc/passim-ssl"}},
			}
			switch tc.scenario {
			case "external compose":
				info.Config.Labels["com.docker.compose.project"] = "elsewhere"
			case "stopped":
				info.State.Running = false
			case "different image":
				info.Image = "sha256:" + strings.Repeat("c", 64)
			case "auto-remove":
				info.HostConfig.AutoRemove = true
			case "random port":
				info.HostConfig.PortBindings["443/udp"][0].HostPort = ""
			case "changed binding":
				info.NetworkSettings.Ports["443/udp"][0].HostPort = "40443"
			case "missing network":
				info.NetworkSettings.Networks = nil
			case "temporary certificate mount":
				info.Mounts[1].Type = mount.TypeTmpfs
			case "unconfigured data mount":
				info.HostConfig.Mounts = nil
			}

			var files []string
			transport := rollbackInspector(func(req *http.Request) (*http.Response, error) {
				path := strings.TrimPrefix(req.URL.Path, "/v1.48")
				resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: http.NoBody}
				body := func(v any) {
					b, err := json.Marshal(v)
					if err != nil {
						t.Fatal(err)
					}
					resp.Body = io.NopCloser(bytes.NewReader(b))
					resp.Header.Set("Content-Type", "application/json")
				}
				switch {
				case req.Method == "GET" && path == "/containers/"+oldID+"/json":
					if tc.scenario == "missing old container" {
						resp.StatusCode = 404
						break
					}
					body(info)
				case req.Method == "GET" && path == "/images/"+imageID+"/json":
					if tc.scenario == "deleted local image" {
						resp.StatusCode = 404
						break
					}
					id := imageID
					if tc.scenario == "local ID mismatch" {
						id = "sha256:" + strings.Repeat("d", 64)
					}
					body(map[string]string{"Id": id})
				case req.Method == "HEAD" && path == "/containers/"+oldID+"/archive":
					file := req.URL.Query().Get("path")
					files = append(files, file)
					if tc.scenario == "deleted config file" && file == "/etc/hysteria/config.yaml" {
						resp.StatusCode = 404
						break
					}
					stat := container.PathStat{Size: 100, Mode: 0600}
					if tc.scenario == "empty private key" && file == "/etc/passim-ssl/key.pem" {
						stat.Size = 0
					}
					b, err := json.Marshal(stat)
					if err != nil {
						t.Fatal(err)
					}
					resp.Header.Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(b))
				default:
					t.Fatalf("unexpected Docker request %s %s", req.Method, path)
				}
				return resp, nil
			})
			cli, err := client.NewClientWithOpts(client.WithVersion("1.48"), client.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			err = (&Client{cli: cli}).Hy2RollbackReady(context.Background(), appID, oldID, imageID)
			if tc.wantError == "" {
				if err != nil || strings.Join(files, ",") != "/etc/hysteria/config.yaml,/etc/passim-ssl/cert.pem,/etc/passim-ssl/key.pem" {
					t.Fatalf("incomplete rollback inspection, %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("expected %q, got %v", tc.wantError, err)
			}
		})
	}
}
