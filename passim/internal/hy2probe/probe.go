// Package hy2probe checks the authenticated TCP proxy path of a Passim Hysteria
// instance using the Hysteria 2 wire protocol over QUIC and HTTP/3.
package hy2probe

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/quicvarint"
	"golang.org/x/net/http/httpguts"
)

// ErrHandshakeTimeout indicates that the peer did not complete the QUIC handshake.
var ErrHandshakeTimeout = errors.New("Hysteria QUIC handshake timed out")

type Config struct {
	Host, ServerName string
	Port             uint16
	DualStack        bool
	Leaf             *x509.Certificate // certificate mounted into this instance
	Intermediates    *x509.CertPool
	SelfSigned       bool
	Username         string
	Password         string
	StatsSecret      string
}

// ValidateLocal allows a cold single-stack node to discover its advertised
// IPv4 later, when the live probe is invoked.
func (c Config) ValidateLocal() error {
	if c.Port == 0 || (c.DualStack && (c.Host == "" || c.ServerName == "")) {
		return errors.New("published Hysteria endpoint or TLS name is unavailable")
	}
	if c.Leaf == nil || (c.ServerName != "" && c.Leaf.VerifyHostname(c.ServerName) != nil) {
		return errors.New("shared Hysteria certificate is missing or does not match the TLS name")
	}
	if _, err := c.Leaf.Verify(x509.VerifyOptions{DNSName: c.ServerName, Roots: c.roots(), Intermediates: c.Intermediates}); err != nil {
		return errors.New("shared Hysteria certificate chain is expired or not trusted")
	}
	if c.Username == "" || strings.Contains(c.Username, ":") || c.Password == "" ||
		!httpguts.ValidHeaderFieldValue(c.Username+":"+c.Password) {
		return errors.New("Hysteria probe account is unavailable or unsuitable for HTTP authentication")
	}
	if c.StatsSecret == "" || !httpguts.ValidHeaderFieldValue(c.StatsSecret) {
		return errors.New("Hysteria instance statistics credential is unavailable")
	}
	return nil
}

func (c Config) roots() *x509.CertPool {
	if !c.SelfSigned {
		return nil // use system roots
	}
	roots := x509.NewCertPool()
	roots.AddCert(c.Leaf)
	return roots
}

func (c Config) Check(ctx context.Context) error {
	return c.check(ctx, "127.0.0.1:9999")
}

func (c Config) check(ctx context.Context, statsAddr string) error {
	if c.Host == "" || c.ServerName == "" {
		return errors.New("published Hysteria endpoint or TLS name is unavailable")
	}
	if err := c.ValidateLocal(); err != nil {
		return err
	}
	resolveCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	addrs, err := net.DefaultResolver.LookupNetIP(resolveCtx, "ip", c.Host)
	cancel()
	if err != nil {
		return errors.New("cannot resolve published Hysteria endpoint")
	}
	targets, err := selectAddresses(addrs, c.DualStack)
	if err != nil {
		return err
	}
	for _, addr := range targets {
		family := "IPv4"
		if addr.Is6() {
			family = "IPv6"
		}
		probeCtx, cancel := context.WithTimeout(ctx, 7*time.Second)
		err := c.checkAddress(probeCtx, netip.AddrPortFrom(addr, c.Port), statsAddr)
		cancel()
		if err != nil {
			return fmt.Errorf("%s Hysteria probe: %w", family, err)
		}
	}
	return nil
}

func selectAddresses(addrs []netip.Addr, dual bool) ([]netip.Addr, error) {
	var v4, v6 netip.Addr
	for _, addr := range addrs {
		addr = addr.Unmap()
		if !addr.IsValid() || addr.IsMulticast() || addr.IsUnspecified() {
			continue
		}
		if addr.Is4() && !v4.IsValid() {
			v4 = addr
		}
		if addr.Is6() && !v6.IsValid() {
			v6 = addr
		}
	}
	if !v4.IsValid() {
		return nil, errors.New("published Hysteria endpoint has no IPv4 address")
	}
	if !dual {
		return []netip.Addr{v4}, nil
	}
	if !v6.IsValid() {
		return nil, errors.New("dual-stack Hysteria endpoint has no IPv6 address")
	}
	return []netip.Addr{v4, v6}, nil
}

func (c Config) checkAddress(ctx context.Context, addr netip.AddrPort, statsAddr string) error {
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{http3.NextProtoH3}, ServerName: c.ServerName, RootCAs: c.roots(),
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 || !state.PeerCertificates[0].Equal(c.Leaf) {
				return errors.New("server certificate differs from the mounted certificate")
			}
			return nil
		},
	}
	conn, err := quic.DialAddr(ctx, addr.String(), tlsConfig, &quic.Config{EnableDatagrams: true})
	if err != nil {
		var handshake *quic.HandshakeTimeoutError
		var idle *quic.IdleTimeoutError
		if errors.As(err, &handshake) || errors.As(err, &idle) || errors.Is(err, context.DeadlineExceeded) {
			return ErrHandshakeTimeout
		}
		return errors.New("QUIC connection or server certificate verification failed")
	}
	defer conn.CloseWithError(0, "")
	stop := context.AfterFunc(ctx, func() { _ = conn.CloseWithError(0, "") })
	defer stop()

	// The protocol reserves this authority and status for authentication. A
	// normal HTTP response, including a successful masquerade, must fail.
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://hysteria/auth", nil)
	req.Header.Set("Hysteria-Auth", c.Username+":"+c.Password)
	req.Header.Set("Hysteria-CC-RX", "0")
	transport := http3.Transport{EnableDatagrams: true, MaxResponseHeaderBytes: 16 << 10}
	resp, err := transport.NewClientConn(conn).RoundTrip(req)
	if err != nil {
		return errors.New("Hysteria authentication exchange failed")
	}
	resp.Body.Close()
	if resp.StatusCode != 233 {
		return errors.New("Hysteria server rejected probe credentials")
	}

	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		return errors.New("cannot open Hysteria proxy stream")
	}
	// TCPRequest (0x401), length-prefixed address, and empty optional padding.
	frame := quicvarint.Append(nil, 0x401)
	frame = quicvarint.Append(frame, uint64(len(statsAddr)))
	frame = append(frame, statsAddr...)
	frame = quicvarint.Append(frame, 0)
	if _, err := stream.Write(frame); err != nil {
		return errors.New("Hysteria proxy request failed")
	}
	// Bound the entire response, including the HTTP header and QUIC padding.
	reader := bufio.NewReader(io.LimitReader(stream, 256<<10))
	if err := readTCPResponse(reader); err != nil {
		return err
	}
	// /online is served by this Hy2 process. Looking up our own client ID
	// proves that an authenticated client exchanged application payload
	// through the tunnel. This request does not reset traffic counters.
	req, _ = http.NewRequest(http.MethodGet, "http://"+statsAddr+"/online", nil)
	req.Header.Set("Authorization", c.StatsSecret)
	if err := req.Write(stream); err != nil {
		return errors.New("cannot send statistics request through Hysteria tunnel")
	}
	stats, err := http.ReadResponse(reader, req)
	if err != nil {
		return errors.New("invalid statistics response through Hysteria tunnel")
	}
	defer stats.Body.Close()
	var online map[string]int
	if stats.StatusCode != http.StatusOK || json.NewDecoder(stats.Body).Decode(&online) != nil || online[c.Username] < 1 {
		return errors.New("tunneled statistics did not confirm the active Hysteria client")
	}
	return nil
}

func readTCPResponse(r *bufio.Reader) error {
	status, err := r.ReadByte()
	if err != nil || status != 0 {
		return errors.New("Hysteria server could not open the statistics connection")
	}
	// TCPResponse contains two length-prefixed fields: message and padding.
	for range 2 {
		size, err := quicvarint.Read(r)
		if err != nil || size > 4096 {
			return errors.New("invalid Hysteria proxy response")
		}
		if _, err := io.CopyN(io.Discard, r, int64(size)); err != nil {
			return errors.New("incomplete Hysteria proxy response")
		}
	}
	return nil
}
