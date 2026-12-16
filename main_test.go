package main

import (
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestClientIP(t *testing.T) {
	trusted := parseTrustedProxies(defaultTrustedProxies)
	cases := []struct {
		name, remote, xff, want string
	}{
		{"direct client", "198.51.100.4:5555", "", "198.51.100.4"},
		{"proxy adds the hop", "172.17.0.1:5555", "203.0.113.9", "203.0.113.9"},
		// The client's own X-Forwarded-For is still in front of ours; only the
		// last hop is appended by the proxy, so the first one is ignored.
		{"client-supplied hop ignored", "172.17.0.1:5555", "1.2.3.4, 203.0.113.9", "203.0.113.9"},
		{"loopback peer", "127.0.0.1:5555", "203.0.113.9", "203.0.113.9"},
		// A public peer is not the proxy, so its header is not trusted.
		{"public peer keeps its address", "198.51.100.4:5555", "203.0.113.9", "198.51.100.4"},
		{"junk header", "172.17.0.1:5555", "not-an-ip", "172.17.0.1"},
		{"ipv6 peer", "[fd00::1]:5555", "2001:db8::5", "2001:db8::5"},
		{"ipv4-mapped peer", "[::ffff:172.17.0.1]:5555", "203.0.113.9", "203.0.113.9"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := clientIP(r, trusted); got != c.want {
			t.Errorf("%s: clientIP = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestClientIPNarrowAllowlist(t *testing.T) {
	// The default covers the private ranges; naming one host must stop a
	// private peer outside it from having its header believed.
	trusted := parseTrustedProxies("127.0.0.1")
	if len(trusted) != 1 {
		t.Fatalf("prefixes = %v", trusted)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "172.17.0.1:5555"
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got := clientIP(r, trusted); got != "172.17.0.1" {
		t.Fatalf("clientIP = %q, want the peer", got)
	}
}

func TestParseTrustedProxies(t *testing.T) {
	got := parseTrustedProxies(" 10.0.0.0/8 , 2001:db8::1 ,, nonsense ")
	want := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("2001:db8::1/128"),
	}
	if len(got) != len(want) {
		t.Fatalf("prefixes = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("prefix %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestAppVersion(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })
	version = "abc1234"

	t.Setenv("APP_VERSION", "")
	if got := appVersion(); got != "abc1234" {
		t.Errorf("without APP_VERSION: got %q, want the build version", got)
	}
	// A release image sets APP_VERSION on top of the commit's build.
	t.Setenv("APP_VERSION", " 1.2.3\n")
	if got := appVersion(); got != "1.2.3" {
		t.Errorf("with APP_VERSION: got %q, want 1.2.3", got)
	}
}
