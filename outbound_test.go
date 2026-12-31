package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestDestinationPolicy(t *testing.T) {
	t.Setenv("API_PLAYGROUND_LOCAL_ENDPOINTS", "")
	for _, s := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.100.100.200", "fd00::1", "fe80::1", "::", "0.0.0.0", "224.0.0.1", "64:ff9b::7f00:1"} {
		if allowedDestination(netip.MustParseAddr(s), "80") {
			t.Errorf("allowed %s", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "2606:4700:4700::1111"} {
		if !allowedDestination(netip.MustParseAddr(s), "443") {
			t.Errorf("blocked %s", s)
		}
	}
	for _, s := range []string{"ftp://example.org", "https:///path", "https://user@example.org"} {
		if u, err := url.Parse(s); err == nil && validateDestination(u) == nil {
			t.Errorf("allowed %s", s)
		}
	}
}

func TestRedirectToBlockedEndpoint(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("blocked endpoint reached") }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, http.StatusFound) }))
	defer source.Close()
	t.Setenv("API_PLAYGROUND_LOCAL_ENDPOINTS", source.Listener.Addr().String())
	client := outboundClient(3 * time.Second)
	for _, dest := range []string{target.URL, source.URL} {
		resp, err := client.Get(dest)
		if resp != nil {
			resp.Body.Close()
		}
		if err == nil || !strings.Contains(err.Error(), target.Listener.Addr().String()) || !strings.Contains(err.Error(), "destination blocked") {
			t.Errorf("GET %s: %v", dest, err)
		}
	}
}
