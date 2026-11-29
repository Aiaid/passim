package update

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
)

func TestEncodePreservesManagementBindings(t *testing.T) {
	ports := nat.PortMap{
		"8443/tcp": {{HostIP: "192.0.2.4", HostPort: "9443"}, {HostIP: "2001:db8::4", HostPort: "9443"}},
		"80/tcp":   {{HostIP: "0.0.0.0", HostPort: "80"}, {HostIP: "::", HostPort: "80"}},
	}
	mounts := []mount.Mount{{Type: mount.TypeVolume, Source: "passim-data", Target: "/data"}}
	info := types.ContainerJSON{
		Config: &container.Config{Env: []string{"MANAGEMENT_PORT=9443", "SSL_DOMAIN=example.net"}},
		ContainerJSONBase: &container.ContainerJSONBase{HostConfig: &container.HostConfig{
			NetworkMode: "passim-dual", PortBindings: ports, Mounts: mounts,
		}},
		NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{
			"passim-dual": {IPAddress: "172.19.0.5", GlobalIPv6Address: "fd12::5"},
			"passim":      {Aliases: []string{"passim", "example.net"}},
		}},
	}
	encoded, err := encodeContainerConfig(info, "passim:new")
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeSwitchConfig(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.PublishedPorts, ports) || !reflect.DeepEqual(decoded.Mounts, mounts) || !reflect.DeepEqual(decoded.Env, info.Config.Env) {
		t.Fatalf("recreated config lost bindings, data mount or env: %+v", decoded)
	}
	if decoded.NetworkMode != "passim-dual" || !reflect.DeepEqual(decoded.NetworkEndpoints["passim"].Aliases, []string{"passim", "example.net"}) || decoded.NetworkEndpoints["passim-dual"].IPAddress != "" {
		t.Fatalf("recreated config has incorrect endpoints: %+v", decoded.NetworkEndpoints)
	}
}

func TestEncodeDecodeSwitchConfig(t *testing.T) {
	cfg := SwitchConfig{
		Image: "ghcr.io/aiaid/passim:v1.1.0",
		Env:   []string{"PORT=8443", "SSL_MODE=off"},
		Binds: []string{"/var/run/docker.sock:/var/run/docker.sock", "passim-data:/data"},
		PortBindings: map[string]string{
			"8443/tcp": "8443",
			"80/tcp":   "80",
		},
		Labels:        map[string]string{"app": "passim"},
		CapAdd:        []string{"NET_ADMIN"},
		RestartPolicy: "unless-stopped",
	}

	encoded := encodeForTest(t, cfg)
	decoded, err := DecodeSwitchConfig(encoded)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	if decoded.Image != cfg.Image {
		t.Errorf("image: got %q, want %q", decoded.Image, cfg.Image)
	}
	if len(decoded.Env) != len(cfg.Env) {
		t.Errorf("env: got %d items, want %d", len(decoded.Env), len(cfg.Env))
	}
	if len(decoded.Binds) != len(cfg.Binds) {
		t.Errorf("binds: got %d items, want %d", len(decoded.Binds), len(cfg.Binds))
	}
	if len(decoded.PortBindings) != len(cfg.PortBindings) {
		t.Errorf("ports: got %d items, want %d", len(decoded.PortBindings), len(cfg.PortBindings))
	}
	if decoded.RestartPolicy != cfg.RestartPolicy {
		t.Errorf("restart: got %q, want %q", decoded.RestartPolicy, cfg.RestartPolicy)
	}
}

func TestDecodeSwitchConfig_InvalidBase64(t *testing.T) {
	_, err := DecodeSwitchConfig("not-valid-base64!!!")
	if err == nil {
		t.Error("expected error for invalid base64")
	}
}

func TestDecodeSwitchConfig_InvalidJSON(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("{invalid"))
	_, err := DecodeSwitchConfig(encoded)
	if err == nil {
		t.Error("expected error for invalid JSON")
	}
}

func encodeForTest(t *testing.T, cfg SwitchConfig) string {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return base64.StdEncoding.EncodeToString(data)
}
