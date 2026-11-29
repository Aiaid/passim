package docker

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
	"github.com/docker/go-connections/nat"
)

// ExecSession represents an interactive exec session attached to a container.
type ExecSession struct {
	ID   string                 // exec ID (for resize)
	Conn types.HijackedResponse // bidirectional stream
}

// DockerClient is the interface for interacting with Docker.
// It can be mocked for testing.
type DockerClient interface {
	ListContainers(ctx context.Context) ([]container.Summary, error)
	StartContainer(ctx context.Context, id string) error
	StopContainer(ctx context.Context, id string) error
	RestartContainer(ctx context.Context, id string) error
	RemoveContainer(ctx context.Context, id string) error
	InspectContainer(ctx context.Context, id string) (types.ContainerJSON, error)
	ContainerLogs(ctx context.Context, id string, lines int) (io.ReadCloser, error)
	ContainerLogsFollow(ctx context.Context, id string, lines int) (io.ReadCloser, error)
	PullImage(ctx context.Context, ref string) (io.ReadCloser, error)
	CreateAndStartContainer(ctx context.Context, cfg *ContainerConfig) (string, error)
	RenameContainer(ctx context.Context, id string, newName string) error
	ExecContainer(ctx context.Context, id string, cmd []string) (string, error)
	ExecInteractive(ctx context.Context, id string, cmd []string) (*ExecSession, error)
	ResizeExec(ctx context.Context, execID string, height, width uint) error
	EnsureNetwork(ctx context.Context, name string) error
	ConnectNetwork(ctx context.Context, networkName, containerID string, aliases []string) error
	Ping(ctx context.Context) error
	Close() error

	// Stack-oriented primitives (Phase 2+). Shaped so callers can do their
	// own idempotency and rollback: Create* errors if the resource exists,
	// Exists() probes without side effects, Remove* tears down.
	CreateNetwork(ctx context.Context, name string, opts NetworkCreateOpts) error
	NetworkExists(ctx context.Context, name string) (bool, error)
	RemoveNetwork(ctx context.Context, name string) error
	CreateVolume(ctx context.Context, name string, opts VolumeCreateOpts) error
	VolumeExists(ctx context.Context, name string) (bool, error)
	RemoveVolume(ctx context.Context, name string) error
	// Label-filtered lookups so tear-down can sweep resources the stack
	// created even when the YAML has since changed (e.g. PUT rewrite
	// removed a network).
	ListNetworksByLabel(ctx context.Context, key, value string) ([]string, error)
	ListVolumesByLabel(ctx context.Context, key, value string) ([]string, error)
}

// NetworkCreateOpts is the subset of docker network create we need for stacks.
// Driver defaults to "bridge" when empty.
type NetworkCreateOpts struct {
	Driver     string
	Labels     map[string]string
	Internal   bool
	Attachable bool
}

// VolumeCreateOpts is the subset of docker volume create we need for stacks.
// Driver defaults to "local" when empty.
type VolumeCreateOpts struct {
	Driver     string
	Labels     map[string]string
	DriverOpts map[string]string
}

// ContainerConfig holds the configuration for creating a new container.
type ContainerConfig struct {
	Name             string
	Image            string
	Env              []string
	Ports            []string // "host:container[/proto]" format
	Volumes          []string // "host:container[:ro]" format
	Labels           map[string]string
	CapAdd           []string
	CapDrop          []string
	Sysctls          map[string]string
	Cmd              []string
	Entrypoint       []string
	ExtraHosts       []string
	NetworkName      string // Docker network to connect the container to (e.g. "passim")
	NetworkMode      string // Raw Docker network mode: "host", "none", "container:<id>". Skips NetworkName when non-empty.
	NetworkEndpoints map[string]*network.EndpointSettings
	PortBindings     nat.PortMap   // Explicit bindings take precedence over Ports.
	Mounts           []mount.Mount // Docker mounts copied when replacing a container.
	RestartPolicy    string
	AutoRemove       bool

	// Phase-3 extensions, drawn to cover common compose-spec fields.
	Healthcheck *HealthcheckConfig
	Tmpfs       map[string]string // "target" → "options" (e.g. "size=64m,noexec")
	Privileged  bool
	ReadOnly    bool
	User        string
	WorkingDir  string
	Hostname    string
	Domainname  string
	Tty         bool
	StdinOpen   bool
	Init        *bool
	PidMode     string
	IpcMode     string
	UTSMode     string
	ShmSize     int64
	MemLimit    int64
	NanoCPUs    int64 // CPU limit in nano CPUs (1 cpu = 1e9)
	DNS         []string
	DNSSearch   []string
	StopSignal  string
	StopTimeout *int
	SecurityOpt []string

	// DataDir is the data directory path inside the Passim container (e.g. "/data").
	// Used to identify which volume specs should be converted to named volume mounts.
	DataDir string
	// DataVolume is the Docker named volume backing DataDir (e.g. "passim_passim-data").
	// When set, volume specs with host paths under DataDir are converted to
	// volume mounts with Subpath instead of bind mounts, solving Docker-in-Docker
	// path visibility issues.
	DataVolume string
	// DataHostPath is the host-side bind mount source for DataDir (e.g. "/opt/passim/data").
	// When DataVolume is empty but DataHostPath is set, volume specs under DataDir
	// are rewritten to use the host path instead (bind mount Docker-in-Docker mode).
	DataHostPath string
}

// HealthcheckConfig mirrors compose healthcheck + Docker's HEALTHCHECK.
//
// Test conventions:
//   - ["NONE"] disables the image's healthcheck.
//   - ["CMD", "arg1", "arg2", ...] exec form.
//   - ["CMD-SHELL", "some shell string"] shell form.
//   - nil / empty → leave the image's HEALTHCHECK intact.
type HealthcheckConfig struct {
	Test        []string
	Interval    time.Duration
	Timeout     time.Duration
	Retries     int
	StartPeriod time.Duration
}

// Client wraps the Docker SDK client and implements DockerClient.
type Client struct {
	cli *client.Client
}

func NewClient() (*Client, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	return &Client{cli: cli}, nil
}

func (c *Client) Close() error {
	return c.cli.Close()
}

func (c *Client) ListContainers(ctx context.Context) ([]container.Summary, error) {
	return c.cli.ContainerList(ctx, container.ListOptions{All: true})
}

func (c *Client) StartContainer(ctx context.Context, id string) error {
	return c.cli.ContainerStart(ctx, id, container.StartOptions{})
}

func (c *Client) StopContainer(ctx context.Context, id string) error {
	return c.cli.ContainerStop(ctx, id, container.StopOptions{})
}

func (c *Client) RestartContainer(ctx context.Context, id string) error {
	return c.cli.ContainerRestart(ctx, id, container.StopOptions{})
}

func (c *Client) RemoveContainer(ctx context.Context, id string) error {
	return c.cli.ContainerRemove(ctx, id, container.RemoveOptions{Force: true})
}

func (c *Client) InspectContainer(ctx context.Context, id string) (types.ContainerJSON, error) {
	return c.cli.ContainerInspect(ctx, id)
}

func (c *Client) ContainerLogs(ctx context.Context, id string, lines int) (io.ReadCloser, error) {
	tail := fmt.Sprintf("%d", lines)
	return c.cli.ContainerLogs(ctx, id, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       tail,
	})
}

func (c *Client) ContainerLogsFollow(ctx context.Context, id string, lines int) (io.ReadCloser, error) {
	tail := fmt.Sprintf("%d", lines)
	return c.cli.ContainerLogs(ctx, id, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       tail,
		Follow:     true,
	})
}

func (c *Client) PullImage(ctx context.Context, ref string) (io.ReadCloser, error) {
	return c.cli.ImagePull(ctx, ref, image.PullOptions{})
}

func (c *Client) CreateAndStartContainer(ctx context.Context, cfg *ContainerConfig) (string, error) {
	exposedPorts, portBindings, err := ParsePortMappings(cfg.Ports)
	if err != nil {
		return "", fmt.Errorf("parse ports: %w", err)
	}
	if cfg.PortBindings != nil {
		portBindings = cfg.PortBindings
		for port := range portBindings {
			exposedPorts[port] = struct{}{}
		}
	}

	binds, mounts := splitVolumes(cfg.Volumes, cfg.DataDir, cfg.DataVolume, cfg.DataHostPath)

	containerCfg := &container.Config{
		Image:        cfg.Image,
		Env:          cfg.Env,
		Labels:       cfg.Labels,
		ExposedPorts: exposedPorts,
		Cmd:          cfg.Cmd,
		Entrypoint:   cfg.Entrypoint,
		User:         cfg.User,
		WorkingDir:   cfg.WorkingDir,
		Hostname:     cfg.Hostname,
		Domainname:   cfg.Domainname,
		Tty:          cfg.Tty,
		OpenStdin:    cfg.StdinOpen,
		StdinOnce:    cfg.StdinOpen,
		StopSignal:   cfg.StopSignal,
		StopTimeout:  cfg.StopTimeout,
		Healthcheck:  translateHealthcheck(cfg.Healthcheck),
	}

	hostCfg := &container.HostConfig{
		Binds:          binds,
		Mounts:         append(mounts, cfg.Mounts...),
		CapAdd:         cfg.CapAdd,
		CapDrop:        cfg.CapDrop,
		PortBindings:   portBindings,
		Sysctls:        cfg.Sysctls,
		ExtraHosts:     cfg.ExtraHosts,
		NetworkMode:    container.NetworkMode(cfg.NetworkMode),
		Tmpfs:          cfg.Tmpfs,
		Privileged:     cfg.Privileged,
		ReadonlyRootfs: cfg.ReadOnly,
		Init:           cfg.Init,
		PidMode:        container.PidMode(cfg.PidMode),
		IpcMode:        container.IpcMode(cfg.IpcMode),
		UTSMode:        container.UTSMode(cfg.UTSMode),
		ShmSize:        cfg.ShmSize,
		DNS:            cfg.DNS,
		DNSSearch:      cfg.DNSSearch,
		SecurityOpt:    cfg.SecurityOpt,
		Resources: container.Resources{
			Memory:   cfg.MemLimit,
			NanoCPUs: cfg.NanoCPUs,
		},
	}

	if cfg.RestartPolicy != "" {
		hostCfg.RestartPolicy = container.RestartPolicy{Name: container.RestartPolicyMode(cfg.RestartPolicy)}
	}
	if cfg.AutoRemove {
		hostCfg.AutoRemove = true
	}

	var networking *network.NetworkingConfig
	if len(cfg.NetworkEndpoints) > 0 {
		networking = &network.NetworkingConfig{EndpointsConfig: cfg.NetworkEndpoints}
	}
	resp, err := c.cli.ContainerCreate(ctx, containerCfg, hostCfg, networking, nil, cfg.Name)
	if err != nil {
		return "", fmt.Errorf("create container: %w", err)
	}
	// Connect to named network before starting (for Docker DNS resolution)
	if cfg.NetworkName != "" {
		if err := c.cli.NetworkConnect(ctx, cfg.NetworkName, resp.ID, nil); err != nil {
			fmt.Printf("warning: failed to connect container %s to network %s: %v\n", cfg.Name, cfg.NetworkName, err)
		}
	}

	if err := c.cli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		// Clean up the created container so it doesn't become an orphan
		_ = c.cli.ContainerRemove(ctx, resp.ID, container.RemoveOptions{Force: true})
		return "", fmt.Errorf("start container: %w", err)
	}
	return resp.ID, nil
}

// translateHealthcheck adapts Passim's HealthcheckConfig to Docker's
// container.HealthConfig. Returns nil when the user didn't specify one so
// the image's own HEALTHCHECK is preserved.
func translateHealthcheck(h *HealthcheckConfig) *container.HealthConfig {
	if h == nil || len(h.Test) == 0 {
		return nil
	}
	return &container.HealthConfig{
		Test:        h.Test,
		Interval:    h.Interval,
		Timeout:     h.Timeout,
		Retries:     h.Retries,
		StartPeriod: h.StartPeriod,
	}
}

// splitVolumes separates volume specs into bind mounts and named volume mounts.
// Paths under dataDir are converted to named volume mounts with Subpath when
// dataVolume is set (Docker-in-Docker mode). When only dataHostPath is set
// (bind mount mode), paths under dataDir are rewritten to use the host path.
// Other paths remain as bind mounts unchanged.
func splitVolumes(volumes []string, dataDir, dataVolume, dataHostPath string) ([]string, []mount.Mount) {
	if dataDir == "" || (dataVolume == "" && dataHostPath == "") {
		return volumes, nil
	}

	prefix := strings.TrimSuffix(dataDir, "/") + "/"
	var binds []string
	var mounts []mount.Mount

	for _, v := range volumes {
		hostPath, target, readOnly := parseVolumeSpec(v)

		if strings.HasPrefix(hostPath, prefix) || hostPath == strings.TrimSuffix(dataDir, "/") {
			if dataVolume != "" {
				// Named volume mode: use volume mount with Subpath
				subpath := strings.TrimPrefix(hostPath, prefix)
				m := mount.Mount{
					Type:     mount.TypeVolume,
					Source:   dataVolume,
					Target:   target,
					ReadOnly: readOnly,
					VolumeOptions: &mount.VolumeOptions{
						Subpath: subpath,
					},
				}
				mounts = append(mounts, m)
			} else {
				// Bind mount mode: rewrite container path to host path
				hostPathRewritten := strings.Replace(hostPath, strings.TrimSuffix(dataDir, "/"), strings.TrimSuffix(dataHostPath, "/"), 1)
				spec := hostPathRewritten + ":" + target
				if readOnly {
					spec += ":ro"
				}
				binds = append(binds, spec)
			}
		} else {
			binds = append(binds, v)
		}
	}

	return binds, mounts
}

// parseVolumeSpec splits "host:container[:ro]" into components.
func parseVolumeSpec(spec string) (hostPath, target string, readOnly bool) {
	parts := strings.SplitN(spec, ":", 3)
	switch len(parts) {
	case 1:
		return parts[0], parts[0], false
	case 2:
		return parts[0], parts[1], false
	default: // 3+
		return parts[0], parts[1], parts[2] == "ro"
	}
}

func (c *Client) RenameContainer(ctx context.Context, id string, newName string) error {
	return c.cli.ContainerRename(ctx, id, newName)
}

func (c *Client) ExecContainer(ctx context.Context, id string, cmd []string) (string, error) {
	execCfg := container.ExecOptions{
		Cmd:          cmd,
		AttachStdout: true,
		AttachStderr: true,
	}
	execResp, err := c.cli.ContainerExecCreate(ctx, id, execCfg)
	if err != nil {
		return "", fmt.Errorf("exec create: %w", err)
	}
	attachResp, err := c.cli.ContainerExecAttach(ctx, execResp.ID, container.ExecAttachOptions{})
	if err != nil {
		return "", fmt.Errorf("exec attach: %w", err)
	}
	defer attachResp.Close()
	output, err := io.ReadAll(attachResp.Reader)
	if err != nil {
		return "", fmt.Errorf("exec read: %w", err)
	}
	return string(output), nil
}

func (c *Client) ExecInteractive(ctx context.Context, id string, cmd []string) (*ExecSession, error) {
	execCfg := container.ExecOptions{
		Cmd:          cmd,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          true,
	}
	execResp, err := c.cli.ContainerExecCreate(ctx, id, execCfg)
	if err != nil {
		return nil, fmt.Errorf("exec create: %w", err)
	}
	attachResp, err := c.cli.ContainerExecAttach(ctx, execResp.ID, container.ExecAttachOptions{Tty: true})
	if err != nil {
		return nil, fmt.Errorf("exec attach: %w", err)
	}
	return &ExecSession{ID: execResp.ID, Conn: attachResp}, nil
}

func (c *Client) ResizeExec(ctx context.Context, execID string, height, width uint) error {
	return c.cli.ContainerExecResize(ctx, execID, container.ResizeOptions{
		Height: height,
		Width:  width,
	})
}

func (c *Client) EnsureNetwork(ctx context.Context, name string) error {
	// Check if network already exists
	networks, err := c.cli.NetworkList(ctx, network.ListOptions{})
	if err != nil {
		return fmt.Errorf("list networks: %w", err)
	}
	for _, n := range networks {
		if n.Name == name {
			return nil // already exists
		}
	}
	_, err = c.cli.NetworkCreate(ctx, name, network.CreateOptions{
		Driver: "bridge",
	})
	if err != nil {
		return fmt.Errorf("create network %s: %w", name, err)
	}
	return nil
}

func (c *Client) ConnectNetwork(ctx context.Context, networkName, containerID string, aliases []string) error {
	return c.cli.NetworkConnect(ctx, networkName, containerID, &network.EndpointSettings{
		Aliases: aliases,
	})
}

// CreateNetwork errors if the network already exists. Callers that want
// upsert semantics can check NetworkExists first.
func (c *Client) CreateNetwork(ctx context.Context, name string, opts NetworkCreateOpts) error {
	driver := opts.Driver
	if driver == "" {
		driver = "bridge"
	}
	_, err := c.cli.NetworkCreate(ctx, name, network.CreateOptions{
		Driver:     driver,
		Labels:     opts.Labels,
		Internal:   opts.Internal,
		Attachable: opts.Attachable,
	})
	if err != nil {
		return fmt.Errorf("create network %s: %w", name, err)
	}
	return nil
}

func (c *Client) NetworkExists(ctx context.Context, name string) (bool, error) {
	_, err := c.cli.NetworkInspect(ctx, name, network.InspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("inspect network %s: %w", name, err)
	}
	return true, nil
}

func (c *Client) RemoveNetwork(ctx context.Context, name string) error {
	err := c.cli.NetworkRemove(ctx, name)
	if err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("remove network %s: %w", name, err)
	}
	return nil
}

// CreateVolume errors if the volume already exists under the same name.
func (c *Client) CreateVolume(ctx context.Context, name string, opts VolumeCreateOpts) error {
	driver := opts.Driver
	if driver == "" {
		driver = "local"
	}
	_, err := c.cli.VolumeCreate(ctx, volume.CreateOptions{
		Name:       name,
		Driver:     driver,
		Labels:     opts.Labels,
		DriverOpts: opts.DriverOpts,
	})
	if err != nil {
		return fmt.Errorf("create volume %s: %w", name, err)
	}
	return nil
}

func (c *Client) VolumeExists(ctx context.Context, name string) (bool, error) {
	_, err := c.cli.VolumeInspect(ctx, name)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("inspect volume %s: %w", name, err)
	}
	return true, nil
}

func (c *Client) RemoveVolume(ctx context.Context, name string) error {
	err := c.cli.VolumeRemove(ctx, name, false)
	if err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("remove volume %s: %w", name, err)
	}
	return nil
}

func (c *Client) ListNetworksByLabel(ctx context.Context, key, value string) ([]string, error) {
	f := filters.NewArgs(filters.Arg("label", key+"="+value))
	nets, err := c.cli.NetworkList(ctx, network.ListOptions{Filters: f})
	if err != nil {
		return nil, fmt.Errorf("list networks by label: %w", err)
	}
	out := make([]string, 0, len(nets))
	for _, n := range nets {
		out = append(out, n.Name)
	}
	return out, nil
}

func (c *Client) ListVolumesByLabel(ctx context.Context, key, value string) ([]string, error) {
	f := filters.NewArgs(filters.Arg("label", key+"="+value))
	resp, err := c.cli.VolumeList(ctx, volume.ListOptions{Filters: f})
	if err != nil {
		return nil, fmt.Errorf("list volumes by label: %w", err)
	}
	out := make([]string, 0, len(resp.Volumes))
	for _, v := range resp.Volumes {
		out = append(out, v.Name)
	}
	return out, nil
}

func (c *Client) Ping(ctx context.Context) error {
	_, err := c.cli.Ping(ctx)
	return err
}

// ParsePortMappings parses "[hostIP:]hostPort:container[/proto]" port specs.
// Host addresses default to IPv4 wildcard. IPv6 addresses require brackets.
func ParsePortMappings(ports []string) (nat.PortSet, nat.PortMap, error) {
	exposedPorts := nat.PortSet{}
	portBindings := nat.PortMap{}

	for _, p := range ports {
		proto := "tcp"
		spec := p

		// Extract protocol suffix
		if idx := strings.LastIndex(spec, "/"); idx != -1 {
			proto = spec[idx+1:]
			spec = spec[:idx]
		}

		separator := strings.LastIndexByte(spec, ':')
		if separator < 0 {
			return nil, nil, fmt.Errorf("invalid port mapping %q: expected host:container", p)
		}
		hostPort, containerPort := spec[:separator], spec[separator+1:]
		hostIP := "0.0.0.0"
		if strings.Contains(hostPort, ":") {
			var err error
			hostIP, hostPort, err = net.SplitHostPort(hostPort)
			if err != nil || net.ParseIP(hostIP) == nil {
				return nil, nil, fmt.Errorf("invalid host IP in port mapping %q", p)
			}
		}

		natPort, err := nat.NewPort(proto, containerPort)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid port %q: %w", p, err)
		}

		exposedPorts[natPort] = struct{}{}
		portBindings[natPort] = append(portBindings[natPort], nat.PortBinding{HostIP: hostIP, HostPort: hostPort})
	}

	return exposedPorts, portBindings, nil
}
