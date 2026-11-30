package docker

import (
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
)

func TestValidateHy2Pull(t *testing.T) {
	for _, tc := range []struct {
		name, stream string
		ok           bool
	}{
		{"complete", "{\"status\":\"Pulling\"}\n{\"status\":\"Downloaded\"}\n", true},
		{"error after progress", "{\"status\":\"Pulling\"}\n{\"error\":\"private detail\"}\n", false},
		{"error detail", `{"status":"progress","errorDetail":{"message":"private detail"}}`, false},
		{"truncated", `{"status":"ok"}{"status":`, false},
		{"empty", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateHy2Pull(strings.NewReader(tc.stream))
			if (err == nil) != tc.ok || err != nil && strings.Contains(err.Error(), "private detail") {
				t.Fatalf("pull returned %v", err)
			}
		})
	}
}

func TestHy2CandidateCopiesRuntime(t *testing.T) {
	ports := nat.PortMap{"443/udp": {{HostIP: "0.0.0.0", HostPort: "41443"}, {HostIP: "::", HostPort: "41443"}}}
	old := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: strings.Repeat("1", 64), HostConfig: &container.HostConfig{Binds: []string{"/synthetic/configs:/etc/hysteria", "/synthetic/ssl:/etc/passim-ssl:ro"}, ExtraHosts: []string{"callback:host-gateway"}}},
		Config:            &container.Config{Labels: map[string]string{"io.passim.managed": "true"}, Cmd: []string{"server", "-c", "/etc/hysteria/config.yaml"}},
		NetworkSettings: &container.NetworkSettings{NetworkSettingsBase: container.NetworkSettingsBase{Ports: ports}, Networks: map[string]*network.EndpointSettings{
			"dual":     {GwPriority: 1, Gateway: "10.0.0.1", IPAddress: "10.0.0.2", EndpointID: "old", Aliases: []string{"hy2-test"}},
			"callback": {},
		}},
	}
	ref := "tobyxdd/hysteria@sha256:" + strings.Repeat("b", 64)
	old.HostConfig.PortBindings = ports
	cfg, host, nets, err := hy2CandidateConfig(old, ref, "my-attempt")
	if err != nil || cfg.Image != ref || cfg.Labels[previousLabel] != old.ID || old.Config.Labels[previousLabel] != "" ||
		host.PortBindings["443/udp"][1].HostIP != "::" || host.PortBindings["443/udp"][1].HostPort != "41443" ||
		len(host.Binds) != 2 || len(nets.EndpointsConfig) != 2 || nets.EndpointsConfig["dual"].GwPriority != 1 || nets.EndpointsConfig["dual"].EndpointID != "" {
		t.Fatalf("candidate did not preserve runtime: %v", err)
	}
	old.HostConfig.AutoRemove = true
	if _, _, _, err := hy2CandidateConfig(old, ref, "my-attempt"); err == nil {
		t.Fatal("accepted auto-remove container")
	}
}
