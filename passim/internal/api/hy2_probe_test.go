package api

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/passim/passim/internal/db"
	"github.com/passim/passim/internal/ssl"
)

func TestHy2ProbeReadiness(t *testing.T) {
	dir := t.TempDir()
	database, err := db.Open(filepath.Join(dir, "probe.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := db.Migrate(database); err != nil {
		t.Fatal(err)
	}
	mgr := ssl.NewSSLManager(ssl.SSLManagerConfig{Mode: "self-signed", Domain: "localhost", DataDir: dir})
	if err := mgr.Init(); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ExportToShared(); err != nil {
		t.Fatal(err)
	}
	geoMu.Lock()
	oldIP := geoData.ip
	geoData.ip = "127.0.0.1"
	geoMu.Unlock()
	t.Cleanup(func() {
		geoMu.Lock()
		geoData.ip = oldIP
		geoMu.Unlock()
	})
	app := &db.App{ID: "lab-instance", Template: "hysteria", Status: "image_updating",
		Settings: `{"port":4443,"password":"legacy-synthetic"}`, Generated: `{"stats_secret":"stats-synthetic"}`}
	if err := db.CreateApp(database, app); err != nil {
		t.Fatal(err)
	}
	deps := Deps{DB: database, SSL: mgr}
	if err := hy2ProbeReady(deps, app); err == nil {
		t.Fatal("missing callback account accepted")
	}
	user := &db.AppUser{ID: "lab-user", AppID: app.ID, Username: "admin", Password: "current-synthetic", Enabled: true}
	if err := db.CreateAppUser(database, user); err != nil {
		t.Fatal(err)
	}
	cfg, err := hy2ProbeConfig(deps, app)
	if err != nil || cfg.DualStack || cfg.Host != "127.0.0.1" || cfg.ServerName != "localhost" ||
		cfg.Password != user.Password || cfg.Port != 4443 || cfg.StatsSecret != "stats-synthetic" {
		t.Fatalf("legacy instance did not select its current credentials, endpoint, and port: %v", err)
	}
	geoMu.Lock()
	geoData.ip = ""
	geoMu.Unlock()
	cfg, err = hy2ProbeConfig(deps, app)
	if err != nil || cfg.Host != "" {
		t.Fatal("a cold IPv4 cache prevented local readiness")
	}
	discover := func(ctx context.Context) (string, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("IPv4 discovery is missing its deadline")
		}
		return "127.0.0.1", nil
	}
	if err := discoverHy2IPv4(context.Background(), &cfg, discover); err != nil {
		t.Fatal(err)
	}
	cached, _, _, _, _ := readGeo()
	if cached != cfg.Host || cfg.Host != "127.0.0.1" {
		t.Fatal("the live probe and subscription did not share the discovered address")
	}
	app.Settings = `{"port":"4443","dual_stack":true,"client_hostname":"proxy.example.test"}`
	if err := hy2ProbeReady(deps, app); err == nil {
		t.Fatal("dual stack on an incompatible node accepted")
	}
	cert, key, err := mgr.ExportCertPEM()
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.SetCustomCert([]byte(cert), []byte(key)); err != nil {
		t.Fatal(err)
	}
	deps.DualStackNetwork = "synthetic-bridge"
	cfg, err = hy2ProbeConfig(deps, app)
	if err == nil || !strings.Contains(err.Error(), "not trusted") || !cfg.DualStack || cfg.Host != "proxy.example.test" || cfg.ServerName != "localhost" {
		t.Fatalf("expected dual-stack endpoint and TLS name with an untrusted local issuer: %v", err)
	}
	if err := db.UpdateAppUser(database, user.ID, map[string]interface{}{"enabled": false}); err != nil {
		t.Fatal(err)
	}
	if err := hy2ProbeReady(deps, app); err == nil || !strings.Contains(err.Error(), "enabled") {
		t.Fatal("disabled account accepted")
	}
}
