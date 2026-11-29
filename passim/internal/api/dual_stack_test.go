package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/passim/passim/internal/auth"
	"github.com/passim/passim/internal/clientcfg"
	"github.com/passim/passim/internal/db"
	"github.com/passim/passim/internal/docker"
	"github.com/passim/passim/internal/ssl"
	tmpl "github.com/passim/passim/internal/template"
)

func TestHysteriaDualStackRebuildKeepsSubscriptionAndCredentials(t *testing.T) {
	reg := tmpl.NewRegistry()
	if err := reg.LoadDir("../../templates"); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	mock := &docker.MockClient{PullReader: io.NopCloser(strings.NewReader("")), CreateID: "replacement"}
	_, database, apiKey, _ := testServerWithDeps(t, mock)
	manager := ssl.NewSSLManager(ssl.SSLManagerConfig{Mode: "auto", Domain: "management.example.net", DataDir: dataDir})
	if err := manager.Init(); err != nil {
		t.Fatal(err)
	}
	// A pre-upgrade row has neither dual_stack nor client_hostname.
	app := &db.App{
		ID: "00000000-0000-0000-0000-000000000001", Template: "hysteria", ContainerID: "original", Status: "running",
		Settings:  `{"port":41443,"password":"existing-test-password","masquerade_url":"https://example.org/"}`,
		Generated: `{"stats_secret":"existing-test-stats-secret"}`,
	}
	if err := db.CreateApp(database, app); err != nil {
		t.Fatal(err)
	}
	hysteria, _ := reg.Get("hysteria")
	var oldSettings map[string]interface{}
	if err := json.Unmarshal([]byte(app.Settings), &oldSettings); err != nil {
		t.Fatal(err)
	}
	oldConfig, err := clientcfg.Resolve(templateToClientsDef(hysteria), clientcfg.AppContext{Settings: oldSettings}, clientcfg.NodeContext{PublicIP: "203.0.113.10", Domain: manager.GetDomain(), Hostname: "legacy"})
	if err != nil || len(oldConfig.URLs) != 1 || !strings.Contains(oldConfig.URLs[0].URI, "@203.0.113.10:41443/") {
		t.Fatalf("old settings failed to resolve an IPv4 URI: %+v, %v", oldConfig, err)
	}
	// Stub cert export for this test by using the custom mode with a local
	// certificate. No ACME request is needed for the API or Docker settings.
	selfSigned := ssl.NewSSLManager(ssl.SSLManagerConfig{Mode: "self-signed", Domain: manager.GetDomain(), DataDir: t.TempDir()})
	if err := selfSigned.Init(); err != nil {
		t.Fatal(err)
	}
	cert, key, err := selfSigned.ExportCertPEM()
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.SetCustomCert([]byte(cert), []byte(key)); err != nil {
		t.Fatal(err)
	}
	deps := Deps{DB: database, JWT: auth.NewJWTManager("test-secret", time.Hour), Docker: mock, Templates: reg,
		SSL: manager, DataDir: dataDir, DualStackNetwork: "lab-dual", AppNetwork: "lab-apps",
		DualStackBindIPv4: "127.0.0.1", DualStackBindIPv6: "::1"}
	router := NewRouter(deps)
	token := getToken(t, router, apiKey)
	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "https://management.example.net:8443"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		return res
	}
	appPath := "/api/apps/" + app.ID
	share := call(http.MethodPost, appPath+"/share", `{}`)
	var link createShareResponse
	if err := json.Unmarshal(share.Body.Bytes(), &link); err != nil || link.Token == "" {
		t.Fatalf("create share: %d %s", share.Code, share.Body)
	}
	if res := call(http.MethodPatch, appPath, `{"settings":{"dual_stack":true,"client_hostname":"https://wrong.invalid"}}`); res.Code != http.StatusBadRequest {
		t.Fatalf("invalid host: %d %s", res.Code, res.Body)
	}
	if res := call(http.MethodPatch, appPath, `{"settings":{"dual_stack":true,"client_hostname":"Proxy.Example.NET."}}`); res.Code != http.StatusOK {
		t.Fatalf("rebuild: %d %s", res.Code, res.Body)
	}
	stored, err := db.GetApp(database, app.ID)
	if err != nil || stored.ContainerID != "replacement" || stored.Generated != app.Generated || !strings.Contains(stored.Settings, "existing-test-password") {
		t.Fatalf("unexpected rebuilt app: %+v, %v", stored, err)
	}
	var cfg *docker.ContainerConfig
	for _, call := range mock.GetCalls() {
		if call.Method == "CreateAndStartContainer" {
			cfg = call.Args[0].(*docker.ContainerConfig)
		}
	}
	if cfg == nil || strings.Join(cfg.Ports, ",") != "127.0.0.1:41443:443/udp,[::1]:41443:443/udp" || cfg.NetworkMode != "lab-dual" || cfg.NetworkEndpoints["lab-dual"].GwPriority != 1 || cfg.NetworkEndpoints["lab-apps"] == nil {
		t.Fatalf("unexpected Docker settings: %+v", cfg)
	}
	appCtx, nodeCtx := buildContexts(deps, stored, nil)
	if appCtx.Settings["port"] != float64(41443) || nodeCtx.Endpoint != "proxy.example.net" {
		t.Fatalf("unexpected client settings: %+v %+v", appCtx, nodeCtx)
	}
	sub := call(http.MethodGet, "/api/s/"+link.Token+"/subscribe", "")
	for _, text := range []string{`server: "proxy.example.net"`, `sni: "management.example.net"`, `port: 41443`, `password: "admin:existing-test-password"`} {
		if sub.Code != http.StatusOK || !strings.Contains(sub.Body.String(), text) || strings.Contains(sub.Body.String(), "skip-cert-verify") {
			t.Fatalf("subscription missing %s or bypassing TLS: %d %s", text, sub.Code, sub.Body)
		}
	}
}
