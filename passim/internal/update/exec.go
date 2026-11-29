package update

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/passim/passim/internal/docker"
)

// ExecSwitch is called by the helper container ("passim update-exec").
// It stops the old container, recreates it with the new image, and starts it.
// On failure, it attempts to rollback.
func ExecSwitch(ctx context.Context, dockerClient docker.DockerClient, targetID, name, encodedConfig string) error {
	cfg, err := DecodeSwitchConfig(encodedConfig)
	if err != nil {
		return fmt.Errorf("decode config: %w", err)
	}

	log.Printf("update-exec: stopping container %s (%s)", name, targetID)
	if err := dockerClient.StopContainer(ctx, targetID); err != nil {
		return fmt.Errorf("stop old container: %w", err)
	}

	// Rename old container so we can reuse the name.
	// Remove any leftover "-old" container from a previous update first.
	oldName := name + "-old"
	if existing, inspErr := dockerClient.InspectContainer(ctx, oldName); inspErr == nil {
		log.Printf("update-exec: removing leftover %s (%s)", oldName, existing.ID[:12])
		dockerClient.StopContainer(ctx, existing.ID)
		dockerClient.RemoveContainer(ctx, existing.ID)
	}
	log.Printf("update-exec: renaming %s → %s", name, oldName)
	if err := dockerClient.RenameContainer(ctx, targetID, oldName); err != nil {
		// Try to restart old container if rename fails
		log.Printf("update-exec: rename failed, restarting old container: %v", err)
		dockerClient.StartContainer(ctx, targetID)
		return fmt.Errorf("rename old container: %w", err)
	}

	// Build port mappings for the new container
	var ports []string
	for containerPort, hostPort := range cfg.PortBindings {
		// containerPort is like "8443/tcp", we need "hostPort:containerPort"
		port := strings.Split(containerPort, "/")[0]
		proto := "tcp"
		if parts := strings.Split(containerPort, "/"); len(parts) > 1 {
			proto = parts[1]
		}
		ports = append(ports, fmt.Sprintf("%s:%s/%s", hostPort, port, proto))
	}

	newCfg := &docker.ContainerConfig{
		Name:             name,
		Image:            cfg.Image,
		Env:              cfg.Env,
		Volumes:          cfg.Binds,
		Mounts:           cfg.Mounts,
		Ports:            ports,
		PortBindings:     cfg.PublishedPorts,
		NetworkMode:      cfg.NetworkMode,
		NetworkEndpoints: cfg.NetworkEndpoints,
		Labels:           cfg.Labels,
		CapAdd:           cfg.CapAdd,
		RestartPolicy:    cfg.RestartPolicy,
	}

	log.Printf("update-exec: creating new container %s with image %s", name, cfg.Image)
	newID, err := dockerClient.CreateAndStartContainer(ctx, newCfg)
	if err != nil {
		log.Printf("update-exec: create failed, rolling back: %v", err)
		return rollback(ctx, dockerClient, targetID, oldName, name, err)
	}

	// Health check — wait for the new container to respond.
	// Use container IP because default bridge doesn't support name DNS.
	containerIP := ""
	if info, inspErr := dockerClient.InspectContainer(ctx, newID); inspErr == nil && info.NetworkSettings != nil {
		primary := cfg.NetworkMode
		if primary == "" || primary == "default" {
			primary = "bridge"
		}
		if endpoint := info.NetworkSettings.Networks[primary]; endpoint != nil {
			containerIP = endpoint.IPAddress
			if containerIP == "" {
				containerIP = endpoint.GlobalIPv6Address
			}
		}
	}
	healthTarget := containerIP
	if healthTarget == "" {
		healthTarget = name // fallback to name (works on user-defined networks)
	}
	log.Printf("update-exec: health checking new container %s (ip=%s)", newID, healthTarget)
	if err := waitForHealthy(ctx, healthTarget, 180*time.Second); err != nil {
		log.Printf("update-exec: health check failed, rolling back: %v", err)
		// Stop and remove the unhealthy new container
		dockerClient.StopContainer(ctx, newID)
		dockerClient.RemoveContainer(ctx, newID)
		return rollback(ctx, dockerClient, targetID, oldName, name, err)
	}

	// Success — remove old container.
	// Use a fresh context because the parent context may be close to its timeout
	// after the health check.
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cleanupCancel()
	log.Printf("update-exec: update successful, removing old container %s", oldName)
	if err := dockerClient.RemoveContainer(cleanupCtx, targetID); err != nil {
		log.Printf("update-exec: WARNING: failed to remove old container %s: %v", oldName, err)
	}

	return nil
}

// rollback restores the old container after a failed update.
func rollback(ctx context.Context, dockerClient docker.DockerClient, oldID, oldName, originalName string, originalErr error) error {
	log.Printf("update-exec: rolling back to %s", oldName)

	// Rename old container back to original name
	if err := dockerClient.RenameContainer(ctx, oldID, originalName); err != nil {
		return fmt.Errorf("rollback rename failed: %w (original error: %v)", err, originalErr)
	}

	// Start old container
	if err := dockerClient.StartContainer(ctx, oldID); err != nil {
		return fmt.Errorf("rollback start failed: %w (original error: %v)", err, originalErr)
	}

	return fmt.Errorf("update failed (rolled back successfully): %w", originalErr)
}

// waitForHealthy polls the container's health endpoint until it responds.
// host is the container IP or name.
func waitForHealthy(ctx context.Context, host string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // health check against local container
		},
	}

	// Try both HTTPS and HTTP — passim may run with SSL off
	urls := []string{
		"https://" + net.JoinHostPort(host, "8443") + "/api/version",
		"http://" + net.JoinHostPort(host, "8443") + "/api/version",
	}

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		var errors []string
		for _, url := range urls {
			resp, err := client.Get(url)
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return nil
				}
				errors = append(errors, fmt.Sprintf("%s returned %d", url, resp.StatusCode))
			} else {
				errors = append(errors, fmt.Sprintf("%s: %v", url, err))
			}
		}
		log.Printf("update-exec: health check attempt: %s", strings.Join(errors, " | "))

		time.Sleep(2 * time.Second)
	}

	return fmt.Errorf("health check timed out after %s", timeout)
}
