package config

import (
	"path/filepath"
	"testing"
)

func TestDirectDNSConfig(t *testing.T) {
	for _, raw := range []string{" ", "::1", "::ffff:127.0.0.1", "fe80::10%eth0", "fd00::1", "0.0.0.0", "169.254.1.1", "100.64.0.2", "192.168.0.1", "224.1.1.1", "8.8.8.8:53", "example.org"} {
		if _, ok := ParseDNSServer(raw); ok {
			t.Fatal(raw)
		}
	}
	for _, raw := range []string{"", "1.1.1.1", "8.8.8.8", "223.5.5.5", "119.29.29.29", "2001:4860:4860::8888"} {
		if got, ok := ParseDNSServer(raw); !ok || got != raw {
			t.Fatal(raw)
		}
	}
	file := filepath.Join(t.TempDir(), "config.json")
	m := NewManager(file)
	c := m.Get()
	if c.DirectDNSServer != "" || c.DirectDNSIPv4Only {
		t.Fatal("must opt in")
	}
	c.DirectDNSServer, c.DirectDNSIPv4Only = "1.1.1.1", true
	if err := m.Commit(c); err != nil {
		t.Fatal(err)
	}
	got := NewManager(file).Get()
	if got.DirectDNSServer != c.DirectDNSServer || !got.DirectDNSIPv4Only {
		t.Fatal("restart")
	}
}
