package ssl

import (
	"context"
	"encoding/base32"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// NormalizeDomain accepts a DNS hostname, with an optional trailing root dot.
func NormalizeDomain(domain string) (string, error) {
	domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if len(domain) > 253 || net.ParseIP(domain) != nil {
		return "", fmt.Errorf("expected a DNS hostname, got %q", domain)
	}
	for _, label := range strings.Split(domain, ".") {
		if !dnsLabel.MatchString(label) {
			return "", fmt.Errorf("expected a DNS hostname, got %q", domain)
		}
	}
	return domain, nil
}

// DiscoverDomain constructs a domain name using the DNS reflector.
// It discovers the public IP, Base32-encodes it, and appends the base domain.
// Example: IP 203.0.113.10 → Base32 "ywahcia8" → "ywahcia8.dns.passim.io"
func DiscoverDomain(baseDomain string) (string, error) {
	return discoverDomain(baseDomain, DiscoverPublicIP, nil)
}

// DiscoverDualStackDomain adds an AAAA record when public IPv6 is available.
func DiscoverDualStackDomain(baseDomain string) (string, error) {
	return discoverDomain(baseDomain, DiscoverPublicIP, DiscoverPublicIPv6)
}

func discoverDomain(baseDomain string, discover4, discover6 func() (string, error)) (string, error) {
	baseDomain, err := NormalizeDomain(baseDomain)
	if err != nil {
		return "", err
	}
	ip, err := discover4()
	if err != nil {
		return "", fmt.Errorf("discover public IPv4: %w", err)
	}
	if net.ParseIP(ip).To4() == nil {
		return "", fmt.Errorf("invalid public IPv4: %q", ip)
	}
	encoded, _ := IPToBase32(ip)
	if discover6 != nil {
		ip6, err := discover6()
		ip := net.ParseIP(ip6)
		if err == nil && ip != nil && ip.To4() == nil {
			encoded6, _ := IPToBase32(ip6)
			encoded += encoded6
		}
	}
	return NormalizeDomain(encoded + "." + baseDomain)
}

// IPToBase32 encodes an IP address to a DNS-safe Base32 string.
// IPv4 → 8 chars, IPv6 → 32 chars. Uses '8' instead of '=' for padding.
func IPToBase32(ipStr string) (string, error) {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return "", fmt.Errorf("invalid IP: %s", ipStr)
	}

	var raw []byte
	if v4 := ip.To4(); v4 != nil {
		raw = v4
	} else {
		raw = ip.To16()
	}

	encoded := base32.StdEncoding.EncodeToString(raw)
	encoded = strings.ReplaceAll(encoded, "=", "8")
	return strings.ToLower(encoded), nil
}

// DiscoverPublicIP returns the node's public IPv4 address.
func DiscoverPublicIP() (string, error) {
	return DiscoverPublicIPContext(context.Background())
}

func DiscoverPublicIPContext(ctx context.Context) (string, error) {
	return discoverIP(ctx, "tcp4", []string{
		"https://api4.ipify.org",
		"https://ipv4.icanhazip.com",
		"https://ifconfig.me/ip",
	})
}

// DiscoverPublicIPv6 returns the node's public IPv6 address.
func DiscoverPublicIPv6() (string, error) {
	return discoverIP(context.Background(), "tcp6", []string{
		"https://api6.ipify.org",
		"https://ipv6.icanhazip.com",
	})
}

func discoverIP(ctx context.Context, family string, services []string) (string, error) {
	// Discover this container's egress address over the requested family.
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, family, addr)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: 5 * time.Second, Transport: transport}

	for _, url := range services {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 128))
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			continue
		}

		ip := strings.TrimSpace(string(body))
		if parsed := net.ParseIP(ip); parsed != nil && parsed.IsGlobalUnicast() && !parsed.IsPrivate() && (parsed.To4() != nil) == (family == "tcp4") {
			return ip, nil
		}
	}

	return "", fmt.Errorf("could not discover public IP from any service")
}
