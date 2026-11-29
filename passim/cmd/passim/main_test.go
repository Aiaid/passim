package main

import (
	"path/filepath"
	"testing"

	"github.com/passim/passim/internal/db"
)

func TestReflectorDomainKeepsExistingConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "passim.db")
	database, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(database); err != nil {
		t.Fatal(err)
	}
	if err := db.SetConfig(database, "node_name", "existing-node"); err != nil {
		t.Fatal(err)
	}
	remote := db.RemoteNode{ID: "remote-node", Name: "existing peer", Address: "original.example.net:8443", APIKey: "fixture", Status: "disconnected"}
	if err := db.CreateRemoteNode(database, &remote); err != nil {
		t.Fatal(err)
	}
	const fallback = "zmahccq8.dns.passim.io"
	got, err := loadReflectorDomain(database, "DNS.Passim.IO.", func(base string) (string, error) {
		if base != "dns.passim.io" {
			t.Fatalf("base domain = %q", base)
		}
		return fallback, nil
	})
	if got != fallback || err != nil {
		t.Fatalf("first startup domain = %q, %v", got, err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database, err = db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	got, err = loadReflectorDomain(database, "dns.passim.io", func(string) (string, error) {
		t.Fatal("a restart must reuse the existing RP ID")
		return "", nil
	})
	if got != fallback || err != nil {
		t.Fatalf("restart domain = %q, %v", got, err)
	}
	if name, err := db.GetConfig(database, "node_name"); name != "existing-node" || err != nil {
		t.Fatalf("existing node name = %q, %v", name, err)
	}
	if node, err := db.GetRemoteNode(database, remote.ID); err != nil || node == nil || node.Address != remote.Address {
		t.Fatalf("existing peer address was not preserved: %v", err)
	}
	if origin := managementURL("https", got, "9443"); origin != "https://zmahccq8.dns.passim.io:9443" {
		t.Fatalf("external WebAuthn origin = %q", origin)
	}
}
