//go:build dockertest

package docker

import (
	"context"
	"net"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/errdefs"
	"github.com/docker/go-connections/nat"
	"github.com/google/uuid"
)

// This exercises Docker's real port reservation, renaming, digest matching,
// dual network attachment, and restart behavior. Connectivity is tested at
// the application layer separately.
func TestHy2DockerLifecycle(t *testing.T) {
	if !strings.HasPrefix(os.Getenv("DOCKER_HOST"), "unix://") {
		t.Skip("requires an explicit local Docker socket")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, err := NewClient()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	appID := uuid.NewString()
	name := hy2Name(appID)
	getNetwork := func(suffix string, ipv6 bool) string {
		n := name + "-" + suffix
		resp, err := c.cli.NetworkCreate(ctx, n, network.CreateOptions{Driver: "bridge", EnableIPv6: &ipv6})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := c.cli.NetworkRemove(context.Background(), resp.ID); err != nil {
				t.Error(err)
			}
		})
		return n
	}
	dual := getNetwork("dual", true)
	callback := getNetwork("callback", false)
	const oldRef = "tobyxdd/hysteria@sha256:92b06917b2abb940e90ea6dc9215c1b1ceea69fa7edc1374daf3cde36e422740"
	const newRef = "tobyxdd/hysteria@sha256:b15cedc3de200ae7a4f177908a83ef23ed3de2935458b22b7d46a7a8697038a9"
	freePort := func() string {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		return strconv.Itoa(conn.LocalAddr().(*net.UDPAddr).Port)
	}
	port := freePort()
	// Sleep holds the socket bindings, and the official binary in each image
	// provides the version check. All mounts/addresses belong to this test.
	cfg := &container.Config{Image: oldRef, Entrypoint: []string{"/bin/sleep"}, Cmd: []string{"180"},
		Labels: map[string]string{"io.passim.managed": "true", "io.passim.app.template": "hysteria", "io.passim.app.id": appID}, ExposedPorts: nat.PortSet{"443/udp": {}}}
	host := &container.HostConfig{Binds: []string{t.TempDir() + ":/etc/passim-ssl:ro", t.TempDir() + ":/etc/hysteria"},
		NetworkMode: container.NetworkMode(dual), RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		PortBindings: nat.PortMap{"443/udp": {{HostIP: "127.0.0.1", HostPort: port}, {HostIP: "::1", HostPort: port}}}}
	nets := &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{dual: {GwPriority: 1}, callback: {}}}
	created, err := c.cli.ContainerCreate(ctx, cfg, host, nets, nil, name)
	if err != nil {
		t.Fatal(err)
	}
	cleanup := func(id string) {
		t.Cleanup(func() {
			if err := c.RemoveContainer(context.Background(), id); err != nil && !errdefs.IsNotFound(err) {
				t.Error(err)
			}
		})
	}
	old := created.ID
	cleanup(old)
	if err := c.StartContainer(ctx, old); err != nil {
		t.Fatal(err)
	}
	check := func(id, version string) {
		t.Helper()
		im, err := c.Hy2Inspect(ctx, appID, id)
		if err != nil || im.Version != version {
			t.Fatalf("expected running %s, got %+v (%v)", version, im, err)
		}
	}
	check(old, "v2.13.0")
	initial, err := c.InspectContainer(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	attempt := uuid.NewString()
	// A well-formed nonexistent official digest must not stop the old app.
	if _, err := c.Hy2Prepare(ctx, appID, old, "tobyxdd/hysteria@sha256:"+strings.Repeat("0", 64), attempt); err == nil {
		t.Fatal("missing digest accepted")
	}
	check(old, "v2.13.0")
	next, err := c.Hy2Prepare(ctx, appID, old, newRef, attempt)
	if err != nil {
		t.Fatal(err)
	}
	cleanup(next)
	check(old, "v2.13.0")
	candidate, err := c.InspectContainer(ctx, next)
	if err != nil || candidate.State.Status != "created" || candidate.Image == initial.Image {
		t.Fatal("candidate staging failed")
	}
	if err := c.Hy2Switch(ctx, appID, old, next, uuid.NewString()); err == nil {
		t.Fatal("different attempt accepted")
	}
	if err := c.Hy2Restore(ctx, appID, old, next, attempt); err != nil {
		t.Fatalf("restore before switch: %v", err)
	}
	if err := c.Hy2Switch(ctx, appID, old, next, attempt); err != nil {
		t.Fatal(err)
	}
	check(next, "v2.14.0")
	current, err := c.InspectContainer(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	checkPorts := func(info container.InspectResponse) {
		t.Helper()
		bindings := info.NetworkSettings.Ports["443/udp"]
		if len(bindings) != 2 || !slices.Contains(bindings, nat.PortBinding{HostIP: "127.0.0.1", HostPort: port}) || !slices.Contains(bindings, nat.PortBinding{HostIP: "::1", HostPort: port}) {
			t.Fatalf("UDP bindings changed: %+v", bindings)
		}
	}
	checkPorts(current)
	if !reflect.DeepEqual(current.HostConfig.Binds, initial.HostConfig.Binds) {
		t.Fatal("candidate mounts changed")
	}
	if len(current.NetworkSettings.Networks) != 2 || current.NetworkSettings.Networks[dual].GlobalIPv6Address == "" || current.NetworkSettings.Networks[dual].GwPriority != 1 {
		t.Fatal("candidate network configuration changed")
	}
	if err := c.Hy2Switch(ctx, appID, old, next, attempt); err == nil {
		t.Fatal("duplicate switch accepted")
	}
	if err := c.Hy2Restore(ctx, appID, old, next, attempt); err != nil {
		t.Fatal(err)
	}
	check(old, "v2.13.0")
	restored, err := c.InspectContainer(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	checkPorts(restored)
	if err := c.Hy2Restore(ctx, appID, old, next, attempt); err != nil {
		t.Fatalf("repeated restore: %v", err)
	}
	failed, err := c.InspectContainer(ctx, next)
	if err != nil || failed.State.Running || failed.HostConfig.RestartPolicy.Name != container.RestartPolicyDisabled {
		t.Fatal("retired candidate can restart")
	}

	// Simulate interference at the rollback rename boundary. Never take
	// over the name from another container, even if it has copied app labels.
	if err := c.StopContainer(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := c.RenameContainer(ctx, old, name+"-previous-"+attempt); err != nil {
		t.Fatal(err)
	}
	cfg.Labels["com.docker.compose.project"] = "synthetic"
	blocker, err := c.cli.ContainerCreate(ctx, cfg, nil, nil, nil, name)
	if err != nil {
		t.Fatal(err)
	}
	cleanup(blocker.ID)
	if _, err := c.ownedHy2(ctx, appID, blocker.ID); err == nil {
		t.Fatal("accepted external Compose container")
	}
	if err := c.Hy2Restore(ctx, appID, old, next, attempt); err == nil {
		t.Fatal("name conflict reported as restored")
	}
	if err := c.RenameContainer(ctx, blocker.ID, name+"-test-blocker"); err != nil {
		t.Fatal(err)
	}
	if err := c.Hy2Restore(ctx, appID, old, next, attempt); err != nil {
		t.Fatal(err)
	}
	check(old, "v2.13.0")
	if err := c.Hy2RemoveRetained(ctx, appID, attempt, old, blocker.ID, old); err == nil {
		t.Fatal("accepted unrelated retained candidate ID")
	}
	// Simulate a crash before checkpointing the candidate ID. Only the
	// deterministic name and both attempt ownership labels authorize cleanup.
	if err := c.Hy2RemoveRetained(ctx, appID, attempt, old, "", old); err != nil {
		t.Fatal(err)
	}
	if _, err := c.InspectContainer(ctx, next); !errdefs.IsNotFound(err) {
		t.Fatal("retired candidate was not removed")
	}
	check(old, "v2.13.0")
	lastAttempt := uuid.NewString()
	final, err := c.Hy2Prepare(ctx, appID, old, newRef, lastAttempt)
	if err != nil {
		t.Fatal(err)
	}
	cleanup(final)
	if err := c.Hy2Switch(ctx, appID, old, final, lastAttempt); err != nil {
		t.Fatal(err)
	}
	// The exact old ID belongs to the most recent attempt's backup now.
	if err := c.Hy2RemoveRetained(ctx, appID, attempt, old, next, final); err != nil {
		t.Fatal(err)
	}
	if _, err := c.InspectContainer(ctx, old); err != nil {
		t.Fatal("different attempt removed a backup")
	}
	if err := c.Hy2RemoveRetained(ctx, appID, lastAttempt, old, final, final); err != nil {
		t.Fatal(err)
	}
	if _, err := c.InspectContainer(ctx, old); !errdefs.IsNotFound(err) {
		t.Fatal("retained previous container was not removed")
	}
	check(final, "v2.14.0")

	// Existing single-stack deployments create on Docker's default bridge
	// then join the Passim callback network before first start.
	legacyID, legacyAttempt := uuid.NewString(), uuid.NewString()
	legacy, err := c.CreateAndStartContainer(ctx, &ContainerConfig{
		Name: hy2Name(legacyID), Image: oldRef, Entrypoint: []string{"/bin/sleep"}, Cmd: []string{"180"},
		Labels:      map[string]string{"io.passim.managed": "true", "io.passim.app.id": legacyID, "io.passim.app.template": "hysteria"},
		NetworkName: callback, Ports: []string{"127.0.0.1:" + freePort() + ":443/udp"}, RestartPolicy: "unless-stopped",
	})
	if err != nil {
		t.Fatal(err)
	}
	cleanup(legacy)
	before, err := c.InspectContainer(ctx, legacy)
	if err != nil || before.NetworkSettings.Networks[callback] == nil {
		t.Fatal("cannot establish original single-stack network configuration")
	}
	upgrade, err := c.Hy2Prepare(ctx, legacyID, legacy, newRef, legacyAttempt)
	if err != nil {
		t.Fatal(err)
	}
	cleanup(upgrade)
	if err := c.Hy2Switch(ctx, legacyID, legacy, upgrade, legacyAttempt); err != nil {
		t.Fatal(err)
	}
	after, err := c.InspectContainer(ctx, upgrade)
	if err != nil || len(before.NetworkSettings.Networks) != len(after.NetworkSettings.Networks) {
		t.Fatal("single-stack network membership changed")
	}
	for n := range before.NetworkSettings.Networks {
		if after.NetworkSettings.Networks[n] == nil {
			t.Fatal("missing original single-stack network")
		}
	}
	if err := c.Hy2Restore(ctx, legacyID, legacy, upgrade, legacyAttempt); err != nil {
		t.Fatal(err)
	}
}
