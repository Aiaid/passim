package hy2probe

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/passim/passim/internal/ssl"
)

func TestSelectAddresses(t *testing.T) {
	v4, v6 := netip.MustParseAddr("127.0.0.1"), netip.IPv6Loopback()
	mapped := netip.MustParseAddr("::ffff:127.0.0.1")
	for _, tt := range []struct {
		name string
		in   []netip.Addr
		dual bool
		want []netip.Addr
	}{
		{"legacy IPv4", []netip.Addr{v6, mapped}, false, []netip.Addr{v4}},
		{"separate families", []netip.Addr{v6, mapped, v6}, true, []netip.Addr{v4, v6}},
		{"IPv4 cannot count as IPv6", []netip.Addr{v4, mapped}, true, nil},
		{"IPv6 alone", []netip.Addr{v6}, true, nil},
		{"wildcard", []netip.Addr{netip.IPv4Unspecified()}, false, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := selectAddresses(tt.in, tt.dual)
			if (err != nil) != (tt.want == nil) || !slices.Equal(got, tt.want) {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}

func TestRejectInvalidTCPResponse(t *testing.T) {
	for _, wire := range [][]byte{nil, {1}, {0, 4, 'x'}, {0, 0, 0x7f, 0xff}} {
		if err := readTCPResponse(bufio.NewReader(bytes.NewReader(wire))); err == nil {
			t.Fatal("unexpected TCP response acceptance")
		}
	}
}

// The optional upstream executable acts as a real server. All listeners,
// credentials, certificates and HTTP-auth callbacks are local to this test.
func TestProbeOfficialServer(t *testing.T) {
	binary, err := exec.LookPath("hysteria")
	if err != nil {
		t.Skip("install upstream hysteria v2 CLI to run the loopback interoperability test")
	}
	dir := t.TempDir()
	certPath, keyPath, err := ssl.GenerateSelfSigned(dir)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(certPEM)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	base := Config{ServerName: "localhost", Leaf: leaf, SelfSigned: true,
		Username: "lab-hy2-user", Password: "synthetic-password", StatsSecret: "synthetic-stats"}
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Auth string }
		json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": req.Auth == base.Username+":"+base.Password, "id": base.Username})
	}))
	defer auth.Close()
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base.Port = udp.LocalAddr().(*net.UDPAddr).AddrPort().Port()
	udp.Close()
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stats := tcp.Addr().String()
	_, statsPort, _ := net.SplitHostPort(stats)
	tcp.Close()
	var v6Process *os.Process
	for _, host := range []string{"127.0.0.1", "::1"} {
		// Two native loopback listeners share the published port. Keep each
		// server's statistics local to that process without a wildcard bind.
		server := map[string]any{
			"listen":       net.JoinHostPort(host, strconv.Itoa(int(base.Port))),
			"tls":          map[string]string{"cert": certPath, "key": keyPath},
			"auth":         map[string]any{"type": "http", "http": map[string]string{"url": auth.URL}},
			"trafficStats": map[string]string{"listen": net.JoinHostPort(host, statsPort), "secret": base.StatsSecret},
		}
		if host == "::1" {
			server["acl"] = map[string]any{"inline": []string{"direct(127.0.0.1, tcp/" + statsPort + ", ::1)"}}
		}
		config, _ := json.Marshal(server)
		configPath := filepath.Join(t.TempDir(), "server.json")
		if err := os.WriteFile(configPath, config, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, "--disable-update-check", "-c", configPath, "server")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		if host == "::1" {
			v6Process = cmd.Process
		}
		t.Run(host, func(t *testing.T) {
			cfg := base
			cfg.Host = host
			addr := netip.MustParseAddr(host)
			check := func(cfg Config) error {
				// The bare loopback fixture can also drop a handshake.
				// Retry that transport failure, not a TLS or auth rejection.
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				for {
					attempt, stop := context.WithTimeout(ctx, 5*time.Second)
					var err error
					if addr.Is4() {
						err = cfg.check(attempt, stats)
					} else {
						err = cfg.checkAddress(attempt, netip.AddrPortFrom(addr, cfg.Port), stats)
					}
					stop()
					if !errors.Is(err, ErrHandshakeTimeout) || ctx.Err() != nil {
						return err
					}
				}
			}
			if err := check(cfg); err != nil {
				t.Fatal(err)
			}
			for _, tt := range []struct {
				name string
				edit func(*Config)
				want string
			}{
				{"bad auth", func(c *Config) { c.Password = "unusable" }, "rejected probe credentials"},
				{"bad stats", func(c *Config) { c.StatsSecret = "unusable" }, "did not confirm"},
				{"bad TLS identity", func(c *Config) { c.ServerName = "wrong.invalid" }, "certificate"},
			} {
				t.Run(tt.name, func(t *testing.T) {
					changed := cfg
					tt.edit(&changed)
					err := check(changed)
					if err == nil || !strings.Contains(err.Error(), tt.want) {
						t.Fatalf("expected probe failure, got %v", err)
					}
					for _, secret := range []string{changed.StatsSecret, changed.Password, changed.Username + ":", "hysteria2://"} {
						if strings.Contains(err.Error(), secret) {
							t.Fatal("probe error included credentials")
						}
					}
				})
			}
			if !addr.Is4() {
				return
			}
			cfg.DualStack = true
			if err := check(cfg); err == nil || !strings.Contains(err.Error(), "no IPv6") {
				t.Fatal("single-family instance accepted for dual-stack")
			}
		})
	}
	t.Run("dual-stack through one advertised hostname and UDP port", func(t *testing.T) {
		cfg := base
		cfg.Host, cfg.DualStack = "localhost", true
		if err := cfg.check(context.Background(), stats); err != nil {
			t.Fatal(err)
		}
		if err := v6Process.Kill(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := cfg.check(ctx, stats); err == nil || !strings.Contains(err.Error(), "IPv6 Hysteria probe") {
			t.Fatalf("expected IPv6 outage despite working IPv4, got %v", err)
		}
	})
}
