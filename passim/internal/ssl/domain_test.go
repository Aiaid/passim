package ssl

import (
	"fmt"
	"strings"
	"testing"
)

func TestIPToBase32_IPv4_Length(t *testing.T) {
	// IPv4: 4 bytes → 8 Base32 chars (including padding replacement)
	ips := []string{"203.0.113.10", "127.0.0.1", "0.0.0.0", "255.255.255.255"}
	for _, ip := range ips {
		t.Run(ip, func(t *testing.T) {
			got, err := IPToBase32(ip)
			if err != nil {
				t.Fatalf("error: %v", err)
			}
			if len(got) != 8 {
				t.Errorf("IPv4 Base32 length = %d, want 8: %q", len(got), got)
			}
			if got != strings.ToLower(got) {
				t.Errorf("should be lowercase: %q", got)
			}
			if strings.Contains(got, "=") {
				t.Errorf("should not contain '=': %q", got)
			}
		})
	}
}

func TestIPToBase32_IPv6_Length(t *testing.T) {
	// IPv6: 16 bytes → 32 Base32 chars (including padding replacement)
	got, err := IPToBase32("2001:db8::1")
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if len(got) != 32 {
		t.Errorf("IPv6 Base32 length = %d, want 32: %q", len(got), got)
	}
}

func TestIPToBase32_Invalid(t *testing.T) {
	_, err := IPToBase32("not-an-ip")
	if err == nil {
		t.Error("should error for invalid IP")
	}
}

func TestIPToBase32_Deterministic(t *testing.T) {
	// Same IP should always produce same encoding
	a, _ := IPToBase32("203.0.113.10")
	b, _ := IPToBase32("203.0.113.10")
	if a != b {
		t.Errorf("not deterministic: %q != %q", a, b)
	}
}

func TestIPToBase32_Different(t *testing.T) {
	// Different IPs should produce different encodings
	a, _ := IPToBase32("10.0.0.1")
	b, _ := IPToBase32("10.0.0.2")
	if a == b {
		t.Errorf("different IPs same encoding: %q", a)
	}
}

func TestIPToBase32_DNSSafe(t *testing.T) {
	// Output should be valid as a DNS label (lowercase alphanumeric + digits)
	got, _ := IPToBase32("192.168.1.1")
	for _, c := range got {
		valid := (c >= 'a' && c <= 'z') || (c >= '2' && c <= '8')
		if !valid {
			t.Errorf("invalid DNS label char %c in %q", c, got)
		}
	}
}

// TestIPToBase32_PinnedVectors freezes the exact encoding for specific IPs so that
// known vectors. Include octets > 127 to catch byte/character encoding mixups.
func TestIPToBase32_PinnedVectors(t *testing.T) {
	cases := []struct {
		ip, want string
	}{
		{"203.0.113.10", "zmahccq8"},
		{"154.26.190.34", "tinl4iq8"},
		{"198.51.100.200", "yyzwjsa8"},
		{"255.255.255.255", "777777y8"}, // trailing '8' is the replacement for a single '=' pad
	}
	for _, tc := range cases {
		got, err := IPToBase32(tc.ip)
		if err != nil {
			t.Fatalf("IPToBase32(%q) error: %v", tc.ip, err)
		}
		if got != tc.want {
			t.Errorf("IPToBase32(%q) = %q, want %q", tc.ip, got, tc.want)
		}
	}
}

func TestDiscoverReflectorDomain(t *testing.T) {
	discover4 := func() (string, error) { return "203.0.113.10", nil }
	for _, tc := range []struct {
		name     string
		ipv6     string
		probeErr error
		want     string
	}{
		{"dual", "2001:db8::1", nil, "zmahccq8eaaq3oaaaaaaaaaaaaaaaaaaae888888.dns.passim.io"},
		{"no IPv6", "", fmt.Errorf("no route"), "zmahccq8.dns.passim.io"},
		{"IPv4-mapped", "::ffff:203.0.113.10", nil, "zmahccq8.dns.passim.io"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			domain, err := discoverDomain("DNS.Passim.IO.", discover4, func() (string, error) { return tc.ipv6, tc.probeErr })
			if err != nil || domain != tc.want {
				t.Fatalf("domain = %q, %v; want %q", domain, err, tc.want)
			}
		})
	}
	if domain, err := discoverDomain("dns.passim.io", discover4, nil); err != nil || domain != "zmahccq8.dns.passim.io" {
		t.Fatalf("IPv4-only domain = %q, %v", domain, err)
	}
}

func TestNormalizeDomain(t *testing.T) {
	if got, err := NormalizeDomain(" Management.Example.NET. "); err != nil || got != "management.example.net" {
		t.Fatalf("hostname = %q, %v", got, err)
	}
	for _, invalid := range []string{"https://example.net", "example.net:8443", "example.net/path", "*.example.net", "192.0.2.1", "2001:db8::1", "a..example.net", "-a.example.net"} {
		if _, err := NormalizeDomain(invalid); err == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
}
