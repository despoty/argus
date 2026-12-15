package main

import (
	"os"
	"testing"
)

func TestGeoSkipsNonPublic(t *testing.T) {
	g := &GeoDB{}
	for _, ip := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.1", "::1", "fd00::1", "fe80::1", "not-an-ip"} {
		if _, ok := g.lookup(ip); ok {
			t.Errorf("lookup(%q) should be skipped", ip)
		}
	}
}

// Set ARGUS_TEST_GEODB to a DB-IP / GeoLite2 city .mmdb to run real lookups.
func TestGeoLookup(t *testing.T) {
	path := os.Getenv("ARGUS_TEST_GEODB")
	if path == "" {
		t.Skip("ARGUS_TEST_GEODB not set")
	}
	g := &GeoDB{path: path}
	if err := g.reload(); err != nil {
		t.Fatal(err)
	}
	for ip, want := range map[string]string{"8.8.8.8": "us", "1.1.1.1": "", "223.5.5.5": "cn", "::ffff:8.8.8.8": "us"} {
		r, ok := g.lookup(ip)
		if !ok {
			t.Errorf("lookup(%s) failed", ip)
			continue
		}
		if want != "" && r.Country != want {
			t.Errorf("lookup(%s) = %q, want %q", ip, r.Country, want)
		}
		t.Logf("%s -> %+v", ip, r)
	}
}
