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
	"strings"
	"time"
)

var (
	errDestinationNotAllowed = errors.New("delivery: destination refused by network policy")
	cgnatPrefix              = netip.MustParsePrefix("100.64.0.0/10")
	limitedBroadcast         = netip.MustParseAddr("255.255.255.255")
)

type endpointPolicy struct {
	allowPrivate bool
	hostPatterns []string
	addresses    []net.IP
	networks     []*net.IPNet
	lookupIP     func(ctx context.Context, host string) ([]net.IP, error)
	dialIP       func(ctx context.Context, network, address string) (net.Conn, error)
}

func newEndpointPolicy(allowed []string, allowPrivate bool) (*endpointPolicy, error) {
	p := &endpointPolicy{allowPrivate: allowPrivate}
	for _, raw := range allowed {
		entry := strings.ToLower(strings.TrimSpace(raw))
		if entry == "" {
			return nil, fmt.Errorf("delivery: allowed endpoint must not be blank")
		}
		if ip := net.ParseIP(entry); ip != nil {
			p.addresses = append(p.addresses, ip)
			continue
		}
		if _, network, err := net.ParseCIDR(entry); err == nil {
			p.networks = append(p.networks, network)
			continue
		}
		if !validHostPattern(entry) {
			return nil, fmt.Errorf("delivery: invalid allowed endpoint %q", entry)
		}
		p.hostPatterns = append(p.hostPatterns, entry)
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	p.lookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		ips := make([]net.IP, 0, len(addresses))
		for _, address := range addresses {
			ips = append(ips, address.IP)
		}
		return ips, nil
	}
	p.dialIP = dialer.DialContext
	return p, nil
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
	ipHost := strings.TrimSuffix(host, ".")
	if zone := strings.LastIndex(ipHost, "%"); zone >= 0 {
		ipHost = ipHost[:zone]
	}
	if ip := net.ParseIP(ipHost); ip != nil {
		if !p.allowResolved(false, ip) {
			return nil, fmt.Errorf("%w: %s", errDestinationNotAllowed, ipHost)
		}
		return p.dialIP(ctx, network, address)
	}

	host = normalizeHost(host)
	ips, err := p.lookupIP(ctx, host)
	if err != nil {
		return nil, err
	}
	hostAllowed := p.allowedHost(host)
	var dialErrors []error
	for _, ip := range ips {
		if !p.allowResolved(hostAllowed, ip) {
			continue
		}
		conn, err := p.dialIP(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		dialErrors = append(dialErrors, err)
	}
	if len(dialErrors) > 0 {
		return nil, errors.Join(dialErrors...)
	}
	return nil, fmt.Errorf("%w: %s", errDestinationNotAllowed, host)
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

func (p *endpointPolicy) ipInAllowlist(ip net.IP) bool {
	for _, allowed := range p.addresses {
		if ip.Equal(allowed) {
			return true
		}
	}
	for _, network := range p.networks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// allowResolved enforces both the destination allowlist and private-network
// isolation so a host pattern cannot bypass private-IP checks via DNS rebinding.
func (p *endpointPolicy) allowResolved(hostAllowed bool, ip net.IP) bool {
	ipAllowed := p.ipInAllowlist(ip)
	if p.hasAllowlist() && !hostAllowed && !ipAllowed {
		return false
	}
	if p.allowPrivate || ipAllowed {
		return true
	}
	return isPublicIP(ip)
}

func isPublicIP(ip net.IP) bool {
	address, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	address = address.Unmap()
	return address.IsGlobalUnicast() && !address.IsPrivate() && !address.IsLoopback() &&
		!address.IsLinkLocalUnicast() && !address.IsLinkLocalMulticast() && !address.IsUnspecified() &&
		!address.IsMulticast() && !cgnatPrefix.Contains(address) && address != limitedBroadcast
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
