package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
)

var specialNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("168.63.129.16/32"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
}

func allowedDestination(ip netip.Addr, port string) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsPrivate() {
		// Only an operator can opt in to a specific development endpoint.
		for _, entry := range strings.Split(os.Getenv("API_PLAYGROUND_LOCAL_ENDPOINTS"), ",") {
			if strings.TrimSpace(entry) == net.JoinHostPort(ip.String(), port) {
				return true
			}
		}
		return false
	}
	if !ip.IsGlobalUnicast() || (ip.Is6() && ip.As16()[0]&0xe0 != 0x20) {
		return false
	}
	for _, prefix := range specialNetworks {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

func validateDestination(u *url.URL) error {
	if (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || strings.Contains(u.Host, "%") {
		return fmt.Errorf("expected an HTTP or HTTPS URL with a host and no embedded credentials")
	}
	return nil
}

// Resolve once and dial only the checked numeric address. Keep the hostname
// in the request for TLS certificate verification and the HTTP Host header.
func dialDestination(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	var dialer net.Dialer
	last := fmt.Errorf("destination blocked by outbound network policy")
	for _, ip := range ips {
		if !allowedDestination(ip, port) {
			continue
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		last = err
	}
	return nil, last
}

// A proxy would resolve the destination independently of our checks.
var outboundTransport = &http.Transport{DialContext: dialDestination, IdleConnTimeout: 90 * time.Second, ForceAttemptHTTP2: true}

func outboundClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: outboundTransport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("too many redirects")
		}
		return validateDestination(req.URL)
	}}
}
