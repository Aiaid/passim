//go:build localdocker

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/passim/passim/internal/db"
	"github.com/passim/passim/internal/docker"
	"github.com/passim/passim/internal/ssl"
	"github.com/passim/passim/internal/task"
	"github.com/passim/passim/internal/template"
)

// TestHy2LocalDocker uses two immutable upstream releases and a synthetic
// instance on a private test bridge, reachable only through a loopback UDP
// binding. Its resolver fixture keeps this regression independent of new releases.
func TestHy2LocalDocker(t *testing.T) {
	if !strings.HasPrefix(os.Getenv("DOCKER_HOST"), "unix:///") {
		t.Fatal("set DOCKER_HOST to the local Docker Unix socket for this opt-in test")
	}
	const oldRef = "tobyxdd/hysteria@sha256:92b06917b2abb940e90ea6dc9215c1b1ceea69fa7edc1374daf3cde36e422740"
	const newRef = "tobyxdd/hysteria@sha256:b15cedc3de200ae7a4f177908a83ef23ed3de2935458b22b7d46a7a8697038a9"
	for _, mode := range []string{"installed", "restored", "rollback_failed", "automatic"} {
		t.Run(mode, func(t *testing.T) {
			client, err := docker.NewClient()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { client.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			id := uuid.NewString()
			bridge := "hy2-test-" + id
			if err := client.CreateNetwork(ctx, bridge, docker.NetworkCreateOpts{Driver: "bridge"}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				clean, done := context.WithTimeout(context.Background(), 30*time.Second)
				defer done()
				containers, err := client.ListContainers(clean)
				if err != nil {
					t.Error(err)
					return
				}
				for _, c := range containers {
					if c.Labels["io.passim.app.id"] == id {
						if err := client.RemoveContainer(clean, c.ID); err != nil {
							t.Error(err)
						}
					}
				}
				if err := client.RemoveNetwork(clean, bridge); err != nil {
					t.Error(err)
				}
			})
			// A Mac Docker Desktop bind mount needs a shared temporary directory.
			dir, err := os.MkdirTemp("/tmp", "passim-hy2-lab-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(dir) })
			mgr := ssl.NewSSLManager(ssl.SSLManagerConfig{DataDir: dir, Mode: "self-signed", Domain: "localhost"})
			if err := mgr.Init(); err != nil {
				t.Fatal(err)
			}
			if _, err := mgr.ExportToShared(); err != nil {
				t.Fatal(err)
			}
			cfgDir := filepath.Join(dir, "configs")
			if err := os.Mkdir(cfgDir, 0700); err != nil {
				t.Fatal(err)
			}
			password := uuid.NewString()
			stats := uuid.NewString()
			config := fmt.Sprintf("listen: :443\ntls:\n  cert: /etc/passim-ssl/cert.pem\n  key: /etc/passim-ssl/key.pem\nauth:\n  type: userpass\n  userpass:\n    admin: %s\ntrafficStats:\n  listen: 127.0.0.1:9999\n  secret: %s\n", password, stats)
			if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			port := socket.LocalAddr().(*net.UDPAddr).Port
			socket.Close()
			oldID, err := client.CreateAndStartContainer(ctx, &docker.ContainerConfig{
				Name: "passim-hysteria-" + id[:8], Image: oldRef, Cmd: []string{"server", "-c", "/etc/hysteria/config.yaml"},
				NetworkMode: bridge, Ports: []string{"127.0.0.1:" + strconv.Itoa(port) + ":443/udp"},
				RestartPolicy: "unless-stopped", Volumes: []string{cfgDir + ":/etc/hysteria", mgr.SharedCertDir() + ":/etc/passim-ssl:ro"},
				Labels: map[string]string{"io.passim.managed": "true", "io.passim.app.template": "hysteria", "io.passim.app.id": id, "io.passim": "vpn", "io.passim.app": "hysteria"},
			})
			if err != nil {
				t.Fatal(err)
			}
			database := openDB(t)
			jwt := initAuth(t, database)
			settings, _ := json.Marshal(map[string]any{"port": port, "password": password})
			generated, _ := json.Marshal(map[string]string{"stats_secret": stats})
			app := &db.App{ID: id, Template: "hysteria", Status: "running", ContainerID: oldID, Settings: string(settings), Generated: string(generated)}
			if err := db.CreateApp(database, app); err != nil {
				t.Fatal(err)
			}
			if err := db.CreateAppUser(database, &db.AppUser{ID: uuid.NewString(), AppID: id, Username: "admin", Password: password, Enabled: true}); err != nil {
				t.Fatal(err)
			}
			geoMu.Lock()
			previousIP := geoData.ip
			geoData.ip = "127.0.0.1"
			geoMu.Unlock()
			t.Cleanup(func() { geoMu.Lock(); geoData.ip = previousIP; geoMu.Unlock() })
			q := task.NewQueue(database, 4)
			m := NewHy2Maintenance(client)
			m.resolve = func(context.Context) (string, string, error) { return "v2.14.0", newRef, nil }
			if mode == "restored" || mode == "rollback_failed" {
				m.probe = func(ctx context.Context, d Deps, a *db.App) error {
					cfg, err := hy2ProbeConfig(d, a)
					if err != nil {
						return err
					}
					var phase string
					if err = d.DB.QueryRow("SELECT status FROM hy2_maintenance WHERE app_id=?", id).Scan(&phase); err != nil {
						return err
					}
					if phase == "verifying" || (phase == "rolling_back" && mode == "rollback_failed") {
						cfg.Password = "synthetic-rejected"
					}
					return cfg.Check(ctx)
				}
			}
			reg := template.NewRegistry()
			if err := reg.LoadDir("../../templates"); err != nil {
				t.Fatal(err)
			}
			geoOnce.Do(func() {}) // published endpoint is our loopback fixture
			deps := Deps{DB: database, JWT: jwt, Docker: client, SSL: mgr, Tasks: q, Hy2: m, Templates: reg, DataDir: dir}
			// The feature starts from an existing, working installation. Wait
			// for the newly created lab fixture and Desktop UDP forwarding first.
			startup, stopStartup := context.WithTimeout(ctx, 25*time.Second)
			for {
				err = probeHy2(startup, deps, app)
				if err == nil {
					break
				}
				if startup.Err() != nil {
					stopStartup()
					t.Fatalf("original lab instance was not ready: %v", err)
				}
				time.Sleep(200 * time.Millisecond)
			}
			stopStartup()
			RegisterTaskHandlers(q, deps)
			q.Start(1)
			t.Cleanup(q.Stop)
			token, _, _ := jwt.Issue(1)
			f := maintenanceFixture{deps: deps, router: NewRouter(deps), id: id, token: token}
			subscription := func() string {
				r := doRequest(f.router, "GET", "/api/apps/"+id+"/subscribe", token, nil)
				if r.Code != 200 || !strings.Contains(r.Body.String(), password) {
					t.Fatal("cannot generate fixture subscription")
				}
				return r.Body.String()
			}
			before := subscription()
			outcome := mode
			if mode == "automatic" {
				var policyRows int
				if err := database.QueryRow("SELECT count(*) FROM hy2_maintenance WHERE app_id=?", id).Scan(&policyRows); err != nil || policyRows != 0 {
					t.Fatal("expected an existing app with no maintenance state", err)
				}
				m.now = func() time.Time { return time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC) }
				m.tick(ctx, deps)
				outcome = "installed"
			} else {
				initial := f.call(t, "POST", "/check", nil, 200)
				if initial.Status != "available" || initial.RunningVersion != "v2.13.0" || initial.TargetImage != newRef || !initial.AutoInstall || len(initial.History) != 0 {
					t.Fatalf("initial check: %+v", initial)
				}
				if polled := f.call(t, "GET", "", nil, 200); len(polled.History) != 0 || polled.RunningVersion != "v2.13.0" {
					t.Fatal("checking the update or polling status changed the lab instance")
				}
				f.call(t, "POST", "/install", map[string]string{"digest": newRef}, 202)
			}
			s := f.call(t, "GET", "", nil, 200)
			if len(s.History) != 1 {
				t.Fatal("missing attempt")
			}
			waitForTask(t, database, s.History[0].ID, 90*time.Second)
			s = f.call(t, "GET", "", nil, 200)
			if subscription() != before {
				t.Fatal("subscription changed across image switch")
			}
			if s.Status != outcome || s.History[0].Automatic != (mode == "automatic") {
				t.Fatalf("outcome: %+v", s)
			}
			if mode == "automatic" && (!s.AutoInstall || s.PolicyExplicit || s.WindowHour != 3) {
				t.Fatal("scheduler did not preserve the implicit maintenance policy", s)
			}
			stored, err := db.GetApp(database, id)
			if err != nil || stored.Settings != app.Settings || stored.Generated != app.Generated {
				t.Fatal("persisted configuration changed")
			}
			if outcome == "installed" {
				if f.call(t, "POST", "/check", nil, 200).Status != "current" {
					t.Fatal("no-change check failed")
				}
				old, err := client.InspectContainer(ctx, oldID)
				if err != nil || old.State.Running {
					t.Fatal("original container was not retained stopped")
				}
				w := doRequest(f.router, "DELETE", "/api/apps/"+id, token, nil)
				var deletion struct {
					ID string `json:"task_id"`
				}
				if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &deletion) != nil || deletion.ID == "" {
					t.Fatal("cannot undeploy test instance")
				}
				if result := waitForTask(t, database, deletion.ID, 20*time.Second); result.Status != task.StatusCompleted {
					t.Fatal("explicit undeploy failed")
				}
				containers, err := client.ListContainers(ctx)
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range containers {
					if c.Labels["io.passim.app.id"] == id {
						t.Fatal("explicit undeploy left a retained container")
					}
				}
			} else if stored.ContainerID != oldID {
				t.Fatal("wrong recovery container ID")
			}
		})
	}
}
