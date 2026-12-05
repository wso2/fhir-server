// Copyright (c) 2026, WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied. See the License for the
// specific language governing permissions and limitations
// under the License.

package delivery

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	errDestinationNotAllowed = errors.New("delivery: destination refused by network policy")
	nonPublicPrefixes        = []netip.Prefix{
		// IPv4 special-purpose ranges not excluded by netip.Addr helpers (RFC 6890).
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("192.88.99.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
		// IPv6 transition and special-purpose ranges (RFC 6890, RFC 8215, RFC 9637).
		netip.MustParsePrefix("::/96"),
		netip.MustParsePrefix("::ffff:0:0:0/96"),
		netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("100::/64"),
		netip.MustParsePrefix("2001::/23"),
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("3fff::/20"),
		netip.MustParsePrefix("5f00::/16"),
		netip.MustParsePrefix("fec0::/10"),
	}
)

type endpointPolicy struct {
	allowPrivate bool
	hostPatterns []string
	addresses    []netip.Addr
	networks     []netip.Prefix
	proxyURL     *url.URL
	proxyHost    string
	proxyIP      netip.Addr
	proxyPort    string
	lookupIP     func(ctx context.Context, host string) ([]netip.Addr, error)
	dialIP       func(ctx context.Context, network, address string) (net.Conn, error)
}

func newEndpointPolicy(allowed []string, allowPrivate bool, rawProxy string) (*endpointPolicy, error) {
	proxyURL, err := parseProxyURL(rawProxy)
	if err != nil {
		return nil, err
	}
	p := &endpointPolicy{allowPrivate: allowPrivate, proxyURL: proxyURL}
	if proxyURL != nil {
		p.proxyPort = proxyURL.Port()
		if p.proxyPort == "" {
			if proxyURL.Scheme == "https" {
				p.proxyPort = "443"
			} else {
				p.proxyPort = "80"
			}
		}
		host := proxyURL.Hostname()
		if addr, err := netip.ParseAddr(host); err == nil {
			p.proxyIP = addr.Unmap()
		} else {
			p.proxyHost = strings.ToLower(host)
		}
	}
	for _, raw := range allowed {
		entry := strings.ToLower(strings.TrimSpace(raw))
		if entry == "" {
			return nil, fmt.Errorf("delivery: allowed endpoint must not be blank")
		}
		if addr, err := netip.ParseAddr(entry); err == nil && addr.Zone() == "" {
			p.addresses = append(p.addresses, addr.Unmap())
			continue
		}
		if network, err := netip.ParsePrefix(entry); err == nil {
			if network.Addr().Is4In6() && network.Bits() >= 96 {
				network = netip.PrefixFrom(network.Addr().Unmap(), network.Bits()-96)
			}
			p.networks = append(p.networks, network)
			continue
		}
		if !validHostPattern(entry) {
			return nil, fmt.Errorf("delivery: invalid allowed endpoint %q", entry)
		}
		p.hostPatterns = append(p.hostPatterns, entry)
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	p.lookupIP = func(ctx context.Context, host string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}
	p.dialIP = dialer.DialContext
	return p, nil
}

func parseProxyURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	// Never echo the raw URL or url.Parse error because proxy URLs may carry credentials.
	if strings.TrimSpace(raw) != raw {
		return nil, errors.New("delivery: invalid proxy URL: must be an http or https URL with a host")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.Hostname() == "" {
		return nil, errors.New("delivery: invalid proxy URL: must be an http or https URL with a host")
	}
	if strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("delivery: invalid proxy URL: invalid port")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, errors.New("delivery: invalid proxy URL: invalid port")
		}
	}
	return u, nil
}

func (p *endpointPolicy) hasProxy() bool {
	return p.proxyURL != nil
}

func (p *endpointPolicy) isProxyIP(addr netip.Addr, port string) bool {
	return p.proxyURL != nil && p.proxyIP.IsValid() && port == p.proxyPort && addr.Unmap() == p.proxyIP
}

func (p *endpointPolicy) isProxyHost(host, port string) bool {
	return p.proxyURL != nil && p.proxyHost != "" && port == p.proxyPort && strings.ToLower(host) == p.proxyHost
}

// checkDestination enforces the destination policy before proxying; the proxy
// resolves again and owns final egress policy (DNS rebinding between checks is a known limit).
func (p *endpointPolicy) checkDestination(ctx context.Context, host string) error {
	if host == "" {
		return fmt.Errorf("%w: empty host", errDestinationNotAllowed)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		checkAddr := addr.WithZone("").Unmap()
		if !p.allowResolved(false, checkAddr) {
			return fmt.Errorf("%w: %s", errDestinationNotAllowed, checkAddr)
		}
		return nil
	}
	normalized := normalizeHost(host)
	hostAllowed := p.allowedHost(normalized)
	if p.hasAllowlist() && !hostAllowed && len(p.addresses) == 0 && len(p.networks) == 0 {
		return fmt.Errorf("%w: %s", errDestinationNotAllowed, normalized)
	}
	if p.allowPrivate && (!p.hasAllowlist() || hostAllowed) {
		return nil
	}
	addrs, err := p.lookupIP(ctx, host)
	if err != nil {
		return err
	}
	if len(addrs) == 0 {
		return fmt.Errorf("%w: %s", errDestinationNotAllowed, normalized)
	}
	for _, addr := range addrs {
		if !addr.IsValid() {
			return fmt.Errorf("%w: %s", errDestinationNotAllowed, normalized)
		}
		checkAddr := addr.WithZone("").Unmap()
		if !p.allowResolved(hostAllowed, checkAddr) {
			return fmt.Errorf("%w: %s", errDestinationNotAllowed, checkAddr)
		}
	}
	return nil
}

func validHostPattern(pattern string) bool {
	host := strings.TrimPrefix(pattern, "*.")
	if host == "" || len(host) > 253 || strings.Contains(host, "*") || strings.ContainsAny(host, ":/@") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if r != '-' && (r < 'a' || r > 'z') && (r < '0' || r > '9') {
				return false
			}
		}
	}
	return true
}

func (p *endpointPolicy) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("delivery: invalid dial address: %w", err)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if p.isProxyIP(addr, port) {
			return p.dialIP(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
		}
		checkAddr := addr.WithZone("").Unmap()
		if !p.allowResolved(false, checkAddr) {
			return nil, fmt.Errorf("%w: %s", errDestinationNotAllowed, checkAddr)
		}
		return p.dialIP(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
	}

	// Keep the original host (including any trailing dot) for DNS lookup so
	// absolute names are not subject to search-suffix expansion.
	addrs, err := p.lookupIP(ctx, host)
	if err != nil {
		return nil, err
	}
	if p.isProxyHost(host, port) {
		var dialErrors []error
		for _, addr := range addrs {
			if !addr.IsValid() {
				continue
			}
			conn, err := p.dialIP(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
			if err == nil {
				return conn, nil
			}
			dialErrors = append(dialErrors, err)
		}
		if len(dialErrors) > 0 {
			return nil, errors.Join(dialErrors...)
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	normalized := normalizeHost(host)
	hostAllowed := p.allowedHost(normalized)
	var dialErrors []error
	for _, addr := range addrs {
		if !addr.IsValid() {
			continue
		}
		checkAddr := addr.WithZone("").Unmap()
		if !p.allowResolved(hostAllowed, checkAddr) {
			continue
		}
		conn, err := p.dialIP(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		dialErrors = append(dialErrors, err)
	}
	if len(dialErrors) > 0 {
		return nil, errors.Join(dialErrors...)
	}
	return nil, fmt.Errorf("%w: %s", errDestinationNotAllowed, normalized)
}

func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

func (p *endpointPolicy) hasAllowlist() bool {
	return len(p.hostPatterns)+len(p.addresses)+len(p.networks) > 0
}

func (p *endpointPolicy) allowedHost(host string) bool {
	for _, pattern := range p.hostPatterns {
		if strings.HasPrefix(pattern, "*.") {
			suffix := strings.TrimPrefix(pattern, "*.")
			if host != suffix && strings.HasSuffix(host, "."+suffix) {
				return true
			}
			continue
		}
		if host == pattern {
			return true
		}
	}
	return false
}

func (p *endpointPolicy) ipInAllowlist(addr netip.Addr) bool {
	for _, allowed := range p.addresses {
		if addr == allowed {
			return true
		}
	}
	for _, network := range p.networks {
		if network.Contains(addr) {
			return true
		}
	}
	return false
}

// allowResolved enforces both the destination allowlist and private-network
// isolation so a host pattern cannot bypass private-IP checks via DNS rebinding.
func (p *endpointPolicy) allowResolved(hostAllowed bool, addr netip.Addr) bool {
	ipAllowed := p.ipInAllowlist(addr)
	if p.hasAllowlist() && !hostAllowed && !ipAllowed {
		return false
	}
	if p.allowPrivate || ipAllowed {
		return true
	}
	return isPublicAddr(addr)
}

func isPublicAddr(address netip.Addr) bool {
	if !address.IsValid() {
		return false
	}
	address = address.WithZone("").Unmap()
	if !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() ||
		address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast() ||
		address.IsInterfaceLocalMulticast() || address.IsUnspecified() || address.IsMulticast() {
		return false
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

func secureHTTPClient(client *http.Client, policy *endpointPolicy) (*http.Client, error) {
	if client == nil {
		client = &http.Client{}
	}
	clone := *client
	var transport *http.Transport
	switch current := client.Transport.(type) {
	case nil:
		transport = http.DefaultTransport.(*http.Transport).Clone()
	case *http.Transport:
		transport = current.Clone()
	default:
		return nil, fmt.Errorf("delivery: client transport must be *http.Transport")
	}
	if policy.proxyURL != nil {
		transport.Proxy = http.ProxyURL(policy.proxyURL)
	} else {
		// Ignore process proxy env vars so only an explicit proxy config can route delivery.
		transport.Proxy = nil
	}
	transport.Dial = nil //nolint:staticcheck // Clear deprecated hook so DialContext always runs.
	transport.DialContext = policy.dialContext
	transport.DialTLS = nil //nolint:staticcheck // Clear deprecated hook so DialContext always runs.
	transport.DialTLSContext = nil
	clone.Transport = transport
	clone.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &clone, nil
}
