package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/errdefs"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/docker/go-connections/nat"
	"github.com/passim/passim/internal/hy2release"
)

type Hy2Image struct {
	Ref     string
	ID      string
	Version string
	Digests []string
}

const (
	attemptLabel  = "io.passim.hy2.attempt"
	previousLabel = "io.passim.hy2.previous"
)

var (
	componentRE     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
	containerIDRE   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	binaryVersionRE = regexp.MustCompile(`(?m)^Version:[ \t]*(v2\.[0-9]+\.[0-9]+)[ \t]*\r?$`)
)

func hy2Name(appID string) string { return "passim-hysteria-" + appID[:8] }

func trustedHy2Image(ref string) bool {
	named, err := reference.ParseNormalizedNamed(ref)
	return err == nil && named.Name() == "docker.io/"+hy2release.Repository
}

// Require exact immutable container IDs, Passim's deploy labels and no Compose
// owner. A stale DB row or a recycled name must not authorize Docker operations.
func (c *Client) ownedHy2(ctx context.Context, appID, id string) (container.InspectResponse, error) {
	if len(appID) < 8 || !componentRE.MatchString(appID) || !containerIDRE.MatchString(id) {
		return container.InspectResponse{}, errors.New("invalid managed Hysteria instance identity")
	}
	info, err := c.cli.ContainerInspect(ctx, id)
	if err != nil {
		return info, err
	}
	if info.ContainerJSONBase == nil || info.ID != id || info.Config == nil || info.State == nil || info.HostConfig == nil || !trustedHy2Image(info.Config.Image) {
		return info, errors.New("invalid managed Hysteria container")
	}
	labels := info.Config.Labels
	if labels["io.passim.managed"] != "true" || labels["io.passim.app.template"] != "hysteria" || labels["io.passim.app.id"] != appID {
		return info, errors.New("container is not managed by this Passim Hysteria instance")
	}
	for key := range labels {
		if strings.HasPrefix(key, "com.docker.compose.") {
			return info, errors.New("Compose containers do not support Passim Hysteria image maintenance")
		}
	}
	return info, nil
}

func (c *Client) activeHy2(ctx context.Context, appID, containerID string) (container.InspectResponse, error) {
	info, err := c.ownedHy2(ctx, appID, containerID)
	if err != nil || info.Name != "/"+hy2Name(appID) || info.State.Status != "running" || !info.State.Running || info.State.Paused || info.State.Restarting {
		return info, errors.New("cannot identify active managed Hysteria container")
	}
	return info, nil
}

// Hy2Inspect reports the old binary's real version, including installations
// made from a mutable tag. The Docker tag or a local alias cannot prove it.
func (c *Client) Hy2Inspect(ctx context.Context, appID, containerID string) (Hy2Image, error) {
	info, err := c.activeHy2(ctx, appID, containerID)
	if err != nil {
		return Hy2Image{}, err
	}
	im, err := c.cli.ImageInspect(ctx, info.Image)
	if err != nil || im.ID != info.Image {
		return Hy2Image{}, errors.New("cannot identify managed Hysteria image")
	}
	result := Hy2Image{Ref: info.Config.Image, ID: im.ID}
	for _, ref := range im.RepoDigests {
		ref = strings.TrimPrefix(ref, "docker.io/")
		if hy2release.IsPinned(ref) {
			result.Digests = append(result.Digests, ref)
		}
	}
	result.Version = c.hy2Version(ctx, info.ID)
	return result, nil
}

func (c *Client) hy2Version(parent context.Context, id string) string {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	run, err := c.cli.ContainerExecCreate(ctx, id, container.ExecOptions{Cmd: []string{"/usr/local/bin/hysteria", "version"}, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return ""
	}
	conn, err := c.cli.ContainerExecAttach(ctx, run.ID, container.ExecAttachOptions{})
	if err != nil {
		return ""
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.Conn.SetDeadline(deadline); err != nil {
		return ""
	}
	var stdout bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, io.Discard, io.LimitReader(conn.Reader, 32<<10)); err != nil {
		return ""
	}
	status, err := c.cli.ContainerExecInspect(ctx, run.ID)
	if err != nil || status.Running || status.ExitCode != 0 {
		return ""
	}
	m := binaryVersionRE.FindSubmatch(stdout.Bytes())
	if m == nil {
		return ""
	}
	return string(m[1])
}

// Docker may return HTTP 200 for a pull that fails later in the JSON stream.
func validateHy2Pull(r io.Reader) error {
	dec := json.NewDecoder(r)
	seen := false
	for {
		var msg struct {
			Status      string
			Error       string
			ErrorDetail json.RawMessage
		}
		err := dec.Decode(&msg)
		if err == io.EOF && seen {
			return nil
		}
		if err != nil || msg.Error != "" || (len(msg.ErrorDetail) > 0 && string(msg.ErrorDetail) != "null") {
			return errors.New("Hysteria image pull failed")
		}
		seen = seen || msg.Status != ""
	}
}

func hy2RetainableRuntime(old container.InspectResponse) error {
	host := old.HostConfig
	if host.AutoRemove || host.PublishAllPorts || (host.RestartPolicy.Name != "" && host.RestartPolicy.Name != container.RestartPolicyDisabled && host.RestartPolicy.Name != container.RestartPolicyUnlessStopped) {
		return errors.New("container retention requires fixed ports and a compatible restart policy")
	}
	if old.NetworkSettings == nil || len(old.NetworkSettings.Networks) == 0 || len(old.NetworkSettings.Ports["443/udp"]) == 0 || len(host.PortBindings["443/udp"]) == 0 {
		return errors.New("cannot preserve Hysteria networks and published UDP port")
	}
	for _, e := range old.NetworkSettings.Networks {
		if e == nil {
			return errors.New("cannot preserve Hysteria network endpoint")
		}
	}
	// A retained old container configured for ephemeral ports could receive
	// new ones at rollback. Passim deploys fixed ports. Fail before stopping
	// an instance whose original port assignments cannot survive a restart.
	matchesPort := func(configured, active nat.PortBinding) bool {
		return configured.HostPort == active.HostPort && (configured.HostIP == active.HostIP || (configured.HostIP == "" && (active.HostIP == "0.0.0.0" || active.HostIP == "::")))
	}
	for port, bindings := range host.PortBindings {
		for _, binding := range bindings {
			n, err := strconv.Atoi(binding.HostPort)
			if err != nil || n < 1 || n > 65535 {
				return errors.New("invalid published Hysteria port")
			}
			if !slices.ContainsFunc(old.NetworkSettings.Ports[port], func(active nat.PortBinding) bool { return matchesPort(binding, active) }) {
				return errors.New("the configured Hysteria port is not published as expected")
			}
		}
	}
	for port, bindings := range old.NetworkSettings.Ports {
		for _, active := range bindings {
			if !slices.ContainsFunc(host.PortBindings[port], func(binding nat.PortBinding) bool { return matchesPort(binding, active) }) {
				return errors.New("the published Hysteria port cannot be reproduced")
			}
		}
	}
	return nil
}

// Hy2RollbackReady only inspects the local engine. Never try a pull by the
// original tag: that tag may now identify a different image.
func (c *Client) Hy2RollbackReady(ctx context.Context, appID, oldID, expectedImageID string) error {
	old, err := c.activeHy2(ctx, appID, oldID)
	if err != nil {
		return err
	}
	digest, ok := strings.CutPrefix(expectedImageID, "sha256:")
	if !ok || !containerIDRE.MatchString(digest) || old.Image != expectedImageID {
		return errors.New("the original container image ID does not match the recorded rollback image")
	}
	im, err := c.cli.ImageInspect(ctx, expectedImageID)
	if err != nil || im.ID != expectedImageID {
		return errors.New("the exact rollback image is unavailable locally")
	}
	if err = hy2RetainableRuntime(old); err != nil {
		return err
	}
	for _, target := range []string{"/etc/hysteria", "/etc/passim-ssl"} {
		persistent := slices.ContainsFunc(old.Mounts, func(m container.MountPoint) bool {
			return m.Destination == target && ((m.Type == mount.TypeBind && m.Source != "") || (m.Type == mount.TypeVolume && m.Name != ""))
		})
		configured := slices.ContainsFunc(old.HostConfig.Mounts, func(m mount.Mount) bool {
			return m.Target == target && m.Source != "" && (m.Type == mount.TypeBind || m.Type == mount.TypeVolume)
		}) || slices.ContainsFunc(old.HostConfig.Binds, func(spec string) bool {
			parts := strings.SplitN(spec, ":", 3)
			return len(parts) >= 2 && parts[0] != "" && parts[1] == target
		})
		if !persistent || !configured {
			return errors.New("the original configuration and certificate mounts are not persistent")
		}
	}
	// HEAD the template's files, without copying contents or executing a
	// command. A server may still be running with previously loaded files.
	for _, path := range []string{"/etc/hysteria/config.yaml", "/etc/passim-ssl/cert.pem", "/etc/passim-ssl/key.pem"} {
		st, err := c.cli.ContainerStatPath(ctx, oldID, path)
		if err != nil || !st.Mode.IsRegular() || st.Size < 1 {
			return errors.New("a rollback configuration or certificate file is unavailable")
		}
	}
	return nil
}

func hy2CandidateConfig(old container.InspectResponse, pinned, attempt string) (*container.Config, *container.HostConfig, *network.NetworkingConfig, error) {
	if err := hy2RetainableRuntime(old); err != nil {
		return nil, nil, nil, err
	}
	cfg, host := *old.Config, *old.HostConfig
	// Pin the candidate to the active bindings, including both address families.
	host.PortBindings = old.NetworkSettings.Ports
	cfg.Image = pinned
	cfg.Labels = maps.Clone(cfg.Labels)
	cfg.Labels[attemptLabel] = attempt
	cfg.Labels[previousLabel] = old.ID
	endpoints := make(map[string]*network.EndpointSettings, len(old.NetworkSettings.Networks))
	for name, e := range old.NetworkSettings.Networks {
		// Leave engine-assigned IPs, MACs, endpoint IDs and DNSNames to Docker.
		endpoints[name] = &network.EndpointSettings{IPAMConfig: e.IPAMConfig, Aliases: e.Aliases, Links: e.Links, DriverOpts: e.DriverOpts, GwPriority: e.GwPriority}
	}
	return &cfg, &host, &network.NetworkingConfig{EndpointsConfig: endpoints}, nil
}

func (c *Client) Hy2Prepare(ctx context.Context, appID, oldID, pinnedRef, attemptID string) (string, error) {
	if !hy2release.IsPinned(pinnedRef) || !componentRE.MatchString(attemptID) {
		return "", errors.New("invalid pinned Hysteria target or update ID")
	}
	old, err := c.activeHy2(ctx, appID, oldID)
	if err != nil {
		return "", err
	}
	cfg, host, nets, err := hy2CandidateConfig(old, pinnedRef, attemptID)
	if err != nil {
		return "", err
	}
	stream, err := c.PullImage(ctx, pinnedRef)
	if err != nil {
		return "", errors.New("could not pull pinned Hysteria image")
	}
	defer stream.Close()
	if err := validateHy2Pull(stream); err != nil {
		return "", err
	}
	im, err := c.cli.ImageInspect(ctx, pinnedRef)
	if err != nil || im.ID == "" || !(slices.Contains(im.RepoDigests, pinnedRef) || slices.Contains(im.RepoDigests, "docker.io/"+pinnedRef)) {
		return "", errors.New("pulled Hysteria image digest did not verify")
	}
	candidate, err := c.cli.ContainerCreate(ctx, cfg, host, nets, nil, hy2Name(appID)+"-candidate-"+attemptID)
	if err != nil {
		return "", errors.New("could not create stopped Hysteria candidate")
	}
	staged, err := c.ownedHy2(ctx, appID, candidate.ID)
	if err != nil || staged.Image != im.ID || staged.Config.Image != pinnedRef || staged.State.Status != "created" || staged.Config.Labels[attemptLabel] != attemptID || staged.Config.Labels[previousLabel] != oldID {
		// This ID was returned by our own ContainerCreate. Never force a
		// removal if another operator has started the candidate.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := c.cli.ContainerRemove(cleanup, candidate.ID, container.RemoveOptions{}); err != nil {
			return candidate.ID, errors.New("unverified Hysteria candidate needs inspection")
		}
		return "", errors.New("staged Hysteria candidate identity did not verify")
	}
	return candidate.ID, nil
}

// Both containers must belong to this app and this specific attempt before
// any mutation. Inspect by ID and only accept names produced by this workflow.
func (c *Client) hy2Pair(ctx context.Context, appID, oldID, newID, attempt string, restore bool) (container.InspectResponse, container.InspectResponse, error) {
	var candidate container.InspectResponse
	old, err := c.ownedHy2(ctx, appID, oldID)
	if err != nil || !componentRE.MatchString(attempt) || oldID == newID {
		return old, candidate, errors.New("cannot identify previous Hysteria container")
	}
	name := "/" + hy2Name(appID)
	if old.Name != name && old.Name != name+"-previous-"+attempt {
		return old, candidate, errors.New("unexpected previous Hysteria container name")
	}
	candidate, err = c.ownedHy2(ctx, appID, newID)
	if restore && errdefs.IsNotFound(err) {
		return old, container.InspectResponse{}, nil
	}
	if err != nil || candidate.Config.Labels[attemptLabel] != attempt || candidate.Config.Labels[previousLabel] != oldID || !hy2release.IsPinned(candidate.Config.Image) || (candidate.Name != name+"-candidate-"+attempt && candidate.Name != name) {
		return old, candidate, errors.New("cannot identify Hysteria update candidate")
	}
	return old, candidate, nil
}

func (c *Client) Hy2Switch(ctx context.Context, appID, oldID, newID, attempt string) error {
	old, candidate, err := c.hy2Pair(ctx, appID, oldID, newID, attempt, false)
	if err != nil {
		return err
	}
	name := hy2Name(appID)
	if old.Name != "/"+name || old.State.Status != "running" || candidate.Name != "/"+name+"-candidate-"+attempt || candidate.State.Status != "created" {
		return errors.New("Hysteria update containers changed before switch")
	}
	if err := c.StopContainer(ctx, oldID); err != nil {
		return errors.New("could not stop previous Hysteria container")
	}
	if err := c.RenameContainer(ctx, oldID, name+"-previous-"+attempt); err != nil {
		return errors.New("could not retain previous Hysteria container")
	}
	if err := c.RenameContainer(ctx, newID, name); err != nil {
		return errors.New("could not promote Hysteria candidate")
	}
	if err := c.StartContainer(ctx, newID); err != nil {
		return errors.New("could not start Hysteria candidate")
	}
	return nil
}

// Restore is idempotent across every boundary in Switch. Retain a stopped
// candidate under its attempt name for inspection. Neither image is removed.
func (c *Client) Hy2Restore(ctx context.Context, appID, oldID, newID, attempt string) error {
	old, candidate, err := c.hy2Pair(ctx, appID, oldID, newID, attempt, true)
	if err != nil {
		return err
	}
	name := hy2Name(appID)
	if candidate.ContainerJSONBase != nil {
		// A candidate that has crashed on its own can still be restarted by
		// Docker on daemon startup. Disable that policy before restoring the
		// previous container to its ports.
		if candidate.State.Status != "created" && candidate.HostConfig.RestartPolicy.Name == container.RestartPolicyUnlessStopped {
			policy := container.UpdateConfig{RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled}}
			if _, err := c.cli.ContainerUpdate(ctx, newID, policy); err != nil {
				return errors.New("could not disable restart of failed Hysteria candidate")
			}
		}
		if candidate.State.Running {
			if err := c.StopContainer(ctx, newID); err != nil {
				return errors.New("could not stop failed Hysteria candidate")
			}
		}
		if candidate.Name == "/"+name {
			if err := c.RenameContainer(ctx, newID, name+"-candidate-"+attempt); err != nil {
				return errors.New("could not release Hysteria instance name")
			}
		}
	}
	if old.Name != "/"+name {
		if err := c.RenameContainer(ctx, oldID, name); err != nil {
			return errors.New("could not restore previous Hysteria instance name")
		}
	}
	if !old.State.Running {
		if err := c.StartContainer(ctx, oldID); err != nil {
			return errors.New("could not restart previous Hysteria container")
		}
	}
	return nil
}

// Hy2RemoveRetained releases artifacts during explicit instance removal. Search
// by the two attempt-specific names: a candidate may now be the active app or
// another attempt's backup. Only the attempt currently holding a backup name
// may remove it. Docker's non-force remove is the final guard against a restart.
func (c *Client) Hy2RemoveRetained(ctx context.Context, appID, attempt, oldID, candidateID, activeID string) error {
	if len(appID) < 8 || !componentRE.MatchString(appID) || !componentRE.MatchString(attempt) {
		return errors.New("invalid Hysteria update identity")
	}
	name := hy2Name(appID)
	var retained []string
	for _, artifact := range []struct {
		name, id  string
		candidate bool
	}{
		{name + "-previous-" + attempt, oldID, false},
		{name + "-candidate-" + attempt, candidateID, true},
	} {
		info, err := c.cli.ContainerInspect(ctx, artifact.name)
		if errdefs.IsNotFound(err) {
			if artifact.id != "" {
				known, err := c.ownedHy2(ctx, appID, artifact.id)
				if errdefs.IsNotFound(err) {
					continue
				}
				if err != nil {
					return errors.New("cannot verify recorded Hysteria container")
				}
				if known.ID == activeID && known.Name == "/"+name {
					continue
				}
				other, backup := strings.CutPrefix(known.Name, "/"+name+"-previous-")
				if known.ID != activeID && backup && other != attempt && componentRE.MatchString(other) && !known.State.Running {
					continue
				}
				return errors.New("recorded Hysteria container has an unexpected name")
			}
			continue
		}
		if err != nil || info.ContainerJSONBase == nil {
			return errors.New("could not inspect retained Hysteria container")
		}
		if !containerIDRE.MatchString(oldID) || info.ID == activeID || (artifact.id != "" && info.ID != artifact.id) {
			return errors.New("retained Hysteria container identity does not match the attempt")
		}
		owned, err := c.ownedHy2(ctx, appID, info.ID)
		if err != nil || owned.Name != "/"+artifact.name || owned.State.Running || (owned.State.Status != "created" && owned.State.Status != "exited") {
			return errors.New("retained Hysteria container is not a stopped instance artifact")
		}
		if artifact.candidate && (owned.Config.Labels[attemptLabel] != attempt || owned.Config.Labels[previousLabel] != oldID || !hy2release.IsPinned(owned.Config.Image)) {
			return errors.New("retained Hysteria candidate ownership did not verify")
		}
		retained = append(retained, owned.ID)
	}
	for _, id := range retained {
		if err := c.cli.ContainerRemove(ctx, id, container.RemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
			return errors.New("could not remove retained Hysteria container")
		}
	}
	return nil
}
