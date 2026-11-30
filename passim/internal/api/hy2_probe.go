package api

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/passim/passim/internal/db"
	"github.com/passim/passim/internal/hy2probe"
	"github.com/passim/passim/internal/ssl"
)

// hy2ProbeReady checks local prerequisites without contacting the instance.
// Every actual cutover still requires a successful authenticated baseline.
func hy2ProbeReady(deps Deps, app *db.App) error {
	_, err := hy2ProbeConfig(deps, app)
	return err
}

func probeHy2(ctx context.Context, deps Deps, app *db.App) error {
	cfg, err := hy2ProbeConfig(deps, app)
	if err != nil {
		return err
	}
	if cfg.Host == "" {
		if err := discoverHy2IPv4(ctx, &cfg, ssl.DiscoverPublicIPContext); err != nil {
			return err
		}
	}
	return cfg.Check(ctx)
}

func discoverHy2IPv4(ctx context.Context, cfg *hy2probe.Config, discover func(context.Context) (string, error)) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	host, err := discover(ctx)
	ip, parseErr := netip.ParseAddr(host)
	if err != nil || parseErr != nil || !ip.Unmap().Is4() || ip.Unmap().IsUnspecified() {
		return errors.New("cannot discover the advertised IPv4 address for the Hysteria probe")
	}
	geoMu.Lock()
	if geoData.ip == "" {
		geoData.ip = ip.Unmap().String()
	}
	cfg.Host = geoData.ip
	geoMu.Unlock()
	if cfg.ServerName == "" {
		cfg.ServerName = cfg.Host
	}
	return nil
}

func hy2ProbeConfig(deps Deps, app *db.App) (hy2probe.Config, error) {
	var cfg hy2probe.Config
	if app == nil || app.Template != "hysteria" || deps.SSL == nil || deps.DB == nil {
		return cfg, errors.New("managed Hysteria instance, database, and shared TLS certificate are required")
	}
	var settings struct {
		Port           json.Number `json:"port"`
		DualStack      bool        `json:"dual_stack"`
		ClientHostname string      `json:"client_hostname"`
	}
	var generated struct {
		StatsSecret string `json:"stats_secret"`
	}
	if json.Unmarshal([]byte(app.Settings), &settings) != nil || json.Unmarshal([]byte(app.Generated), &generated) != nil {
		return cfg, errors.New("cannot read Hysteria instance settings or statistics credential")
	}
	port, err := strconv.ParseUint(settings.Port.String(), 10, 16)
	if err != nil || port == 0 {
		return cfg, errors.New("Hysteria instance has no valid published UDP port")
	}
	cfg.Port, cfg.DualStack, cfg.StatsSecret = uint16(port), settings.DualStack, generated.StatsSecret
	cfg.ServerName = deps.SSL.GetDomain()
	cfg.SelfSigned = deps.SSL.GetMode() == "self-signed"
	if cfg.DualStack {
		if deps.DualStackNetwork == "" || cfg.SelfSigned {
			return cfg, errors.New("dual-stack Hysteria requires a dual-stack node and trusted TLS certificate")
		}
		host := settings.ClientHostname
		if host == "" {
			host = cfg.ServerName
		}
		cfg.Host, err = ssl.NormalizeDomain(host)
		if err != nil {
			return cfg, errors.New("invalid Hysteria client hostname")
		}
	} else {
		// Single-stack subscriptions use the node's public IPv4. After a
		// restart, the live probe populates the same cache as the dashboard.
		cfg.Host, _, _, _, _ = readGeo()
		if cfg.Host != "" {
			ip, err := netip.ParseAddr(cfg.Host)
			if err != nil || !ip.Unmap().Is4() || ip.Unmap().IsUnspecified() {
				return cfg, errors.New("node does not advertise a valid IPv4 address")
			}
		}
		if cfg.ServerName == "" {
			cfg.ServerName = cfg.Host
		}
	}
	b, err := os.ReadFile(filepath.Join(deps.SSL.SharedCertDir(), "cert.pem"))
	if err != nil {
		return cfg, errors.New("cannot read shared Hysteria certificate")
	}
	block, rest := pem.Decode(b)
	if block == nil || block.Type != "CERTIFICATE" {
		return cfg, errors.New("invalid shared Hysteria certificate")
	}
	cfg.Leaf, err = x509.ParseCertificate(block.Bytes)
	if err != nil {
		return cfg, errors.New("invalid shared Hysteria certificate")
	}
	cfg.Intermediates = x509.NewCertPool()
	cfg.Intermediates.AppendCertsFromPEM(rest)
	// Use the account actually checked by the Passim HTTP-auth callback.
	// Password changes in app_users do not update the deployment settings.
	user, err := db.GetAppUserByUsername(deps.DB, app.ID, "admin")
	if err != nil || user == nil || !user.Enabled {
		return cfg, errors.New("Hysteria probe requires the enabled instance admin account")
	}
	if user.QuotaBytes > 0 {
		used, err := db.GetTotalTrafficByUser(deps.DB, app.ID, user.Username)
		if err != nil || used >= user.QuotaBytes {
			return cfg, errors.New("Hysteria probe account quota is exhausted or unavailable")
		}
	}
	cfg.Username, cfg.Password = user.Username, user.Password
	return cfg, cfg.ValidateLocal()
}
