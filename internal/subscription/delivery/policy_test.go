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
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/wso2/fhir-server/internal/subscription"
)

func TestPolicyRefusesNonPublicDestinationsAtDial(t *testing.T) {
	for _, ip := range []string{
		"127.0.0.1",
		"10.0.0.8",
		"169.254.169.254",
		"0.0.0.0",
		"0.1.2.3",
		"100.64.0.1",
		"192.0.0.1",
		"192.0.2.1",
		"192.88.99.1",
		"198.18.0.1",
		"198.51.100.1",
		"203.0.113.1",
		"224.0.0.1",
		"240.0.0.1",
		"255.255.255.255",
		"::1",
		"::",
		"::127.0.0.1",
		"::ffff:0:127.0.0.1",
		"::ffff:169.254.169.254",
		"::ffff:127.0.0.1",
		"::ffff:192.0.2.1",
		"64:ff9b::127.0.0.1",
		"64:ff9b:1::1",
		"100::1",
		"2001::1",
		"2001:2::1",
		"2001:db8::1",
		"2002:7f00:1::1",
		"3fff::1",
		"5f00::1",
		"fc00::1",
		"fd00::1",
		"fe80::1",
		"fec0::1",
		"ff02::1",
	} {
		t.Run(ip, func(t *testing.T) {
			policy, err := newEndpointPolicy(nil, false, "")
			if err != nil {
				t.Fatal(err)
			}
			dials := 0
			policy.dialIP = func(context.Context, string, string) (net.Conn, error) {
				dials++
				return nil, nil
			}
			_, err = policy.dialContext(context.Background(), "tcp", net.JoinHostPort(ip, "443"))
			if !errors.Is(err, errDestinationNotAllowed) || dials != 0 {
				t.Fatalf("err = %v, dials = %d", err, dials)
			}
		})
	}
}

func TestPolicyAllowsConfiguredDestinations(t *testing.T) {
	for _, tc := range []struct {
		name         string
		host         string
		resolvedIP   string
		allowed      []string
		allowPrivate bool
	}{
		{"private networks enabled", "receiver.example", "127.0.0.1", nil, true},
		{"CIDR allowlist", "receiver.example", "127.0.0.1", []string{"127.0.0.0/8"}, false},
		{"IP allowlist", "receiver.example", "127.0.0.1", []string{"127.0.0.1"}, false},
		{"host allowlist public IP", "receiver.example", "93.184.216.34", []string{"receiver.example"}, false},
		{"wildcard host allowlist public IP", "receiver.example.org", "93.184.216.34", []string{"*.example.org"}, false},
		{"host allowlist with private networks enabled", "receiver.example", "127.0.0.1", []string{"receiver.example"}, true},
		{"host and CIDR allowlist", "receiver.example.org", "127.0.0.1", []string{"*.example.org", "127.0.0.0/8"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, err := newEndpointPolicy(tc.allowed, tc.allowPrivate, "")
			if err != nil {
				t.Fatal(err)
			}
			policy.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr(tc.resolvedIP)}, nil
			}
			var dialed string
			policy.dialIP = func(_ context.Context, _, address string) (net.Conn, error) {
				dialed = address
				return nil, nil
			}
			if _, err := policy.dialContext(context.Background(), "tcp", tc.host+":80"); err != nil {
				t.Fatal(err)
			}
			if want := net.JoinHostPort(tc.resolvedIP, "80"); dialed != want {
				t.Fatalf("dialed = %q, want %s", dialed, want)
			}
		})
	}
}

func TestHostAllowlistStillBlocksDNSRebindingToPrivateIP(t *testing.T) {
	for _, tc := range []struct {
		name       string
		host       string
		resolvedIP string
		allowed    []string
	}{
		{"metadata IP on allowlisted host", "receiver.example.org", "169.254.169.254", []string{"*.example.org"}},
		{"loopback IP on allowlisted host", "receiver.example", "127.0.0.1", []string{"receiver.example"}},
		{"metadata IP with unrelated CIDR", "receiver.example.org", "169.254.169.254", []string{"*.example.org", "10.0.0.0/8"}},
		{"wildcard does not match apex", "example.org", "93.184.216.34", []string{"*.example.org"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, err := newEndpointPolicy(tc.allowed, false, "")
			if err != nil {
				t.Fatal(err)
			}
			policy.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr(tc.resolvedIP)}, nil
			}
			policy.dialIP = func(context.Context, string, string) (net.Conn, error) {
				t.Fatal("disallowed destination was dialed")
				return nil, nil
			}
			_, err = policy.dialContext(context.Background(), "tcp", tc.host+":443")
			if !errors.Is(err, errDestinationNotAllowed) {
				t.Fatalf("err = %v, want %v", err, errDestinationNotAllowed)
			}
		})
	}
}

func TestAllowlistRestrictsUnlistedPublicDestinations(t *testing.T) {
	policy, err := newEndpointPolicy([]string{"example.org"}, false, "")
	if err != nil {
		t.Fatal(err)
	}
	policy.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	policy.dialIP = func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("unlisted destination was dialed")
		return nil, nil
	}
	_, err = policy.dialContext(context.Background(), "tcp", "other.example:443")
	if !errors.Is(err, errDestinationNotAllowed) {
		t.Fatalf("err = %v", err)
	}
}

func TestDelivererRefusedPrivateIPIsTerminal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	lookup := &fakeLookup{subs: map[string]map[string]any{
		"tenant-1/sub-1": activeSub(restHookChannel("http://user:password@receiver.example/hook?token=secret", "", nil)),
	}}
	opts := testOptions()
	opts.AllowPrivateNetworks = false
	opts.AuditPath = path
	d := newTestDeliverer(t, lookup, &http.Client{Transport: &http.Transport{}}, opts)
	d.policy.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	dials := 0
	d.policy.dialIP = func(context.Context, string, string) (net.Conn, error) {
		dials++
		return nil, errors.New("unexpected dial")
	}
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, []byte(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if lookup.calls != 1 || dials != 0 {
		t.Fatalf("lookups = %d, dials = %d; want 1 and 0", lookup.calls, dials)
	}
	records := readAuditRecords(t, path)
	if len(records) != 1 || !strings.Contains(records[0].LastError, "refused by network policy") {
		t.Fatalf("audit records = %+v", records)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"password", "token=secret"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("audit contains %q: %s", secret, data)
		}
	}
}

func TestPolicyAllowsPublicIPv4AndIPv6(t *testing.T) {
	for _, ip := range []string{
		"93.184.216.34",
		"1.1.1.1",
		"2606:2800:220:1:248:1893:25c8:1946",
		"2001:4860:4860::8888",
	} {
		t.Run(ip, func(t *testing.T) {
			policy, err := newEndpointPolicy(nil, false, "")
			if err != nil {
				t.Fatal(err)
			}
			var dialed string
			policy.dialIP = func(_ context.Context, _, address string) (net.Conn, error) {
				dialed = address
				return nil, nil
			}
			if _, err := policy.dialContext(context.Background(), "tcp", net.JoinHostPort(ip, "443")); err != nil {
				t.Fatalf("dialContext(%s) = %v", ip, err)
			}
			if want := net.JoinHostPort(ip, "443"); dialed != want {
				t.Fatalf("dialed = %q, want %q", dialed, want)
			}
		})
	}
}

func TestPolicyProxyCannotBypassDialGuard(t *testing.T) {
	var proxyHits atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("HTTP_PROXY", proxy.URL)

	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: func(*http.Request) (*url.URL, error) {
				return url.Parse(os.Getenv("HTTPS_PROXY"))
			},
		},
	}

	path := filepath.Join(t.TempDir(), "audit.log")
	lookup := &fakeLookup{subs: map[string]map[string]any{
		"tenant-1/sub-1": activeSub(restHookChannel("https://169.254.169.254/latest/meta-data", "", nil)),
	}}
	opts := testOptions()
	opts.AllowedEndpoints = []string{proxyURL.Hostname()}
	opts.AllowPrivateNetworks = false
	opts.AuditPath = path
	d := newTestDeliverer(t, lookup, client, opts)
	if d.client.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("delivery transport kept Proxy function")
	}
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, []byte(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("proxy hits = %d, want 0", proxyHits.Load())
	}
	records := readAuditRecords(t, path)
	if len(records) != 1 || records[0].Attempts != 1 || !strings.Contains(records[0].LastError, "refused by network policy") {
		t.Fatalf("audit records = %+v", records)
	}

	defaultDeliverer := newTestDeliverer(t, lookup, nil, opts)
	if defaultDeliverer.client.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("default delivery transport kept ProxyFromEnvironment")
	}
}

func TestPolicyPreservesTLSSNIWithDialContext(t *testing.T) {
	var gotSNI string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			gotSNI = r.TLS.ServerName
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	lookup := &fakeLookup{subs: map[string]map[string]any{
		"tenant-1/sub-1": activeSub(restHookChannel("https://example.com:"+parsed.Port()+"/hook", "", nil)),
	}}
	opts := testOptions()
	opts.AllowPrivateNetworks = true
	d := newTestDeliverer(t, lookup, server.Client(), opts)
	d.policy.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
		if host != "example.com" {
			t.Fatalf("lookup host = %q, want example.com", host)
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, []byte(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if gotSNI != "example.com" {
		t.Fatalf("TLS SNI = %q, want example.com", gotSNI)
	}
}

func TestPolicyTrailingDotAndCheckedDialAddress(t *testing.T) {
	t.Run("trailing dot on IPv4 literal is not dialed raw", func(t *testing.T) {
		policy, err := newEndpointPolicy(nil, true, "")
		if err != nil {
			t.Fatal(err)
		}
		var lookedUp, dialed string
		policy.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
			lookedUp = host
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}
		policy.dialIP = func(_ context.Context, _, address string) (net.Conn, error) {
			dialed = address
			return nil, nil
		}
		if _, err := policy.dialContext(context.Background(), "tcp", "127.0.0.1.:443"); err != nil {
			t.Fatal(err)
		}
		if lookedUp != "127.0.0.1." {
			t.Fatalf("lookedUp = %q, want 127.0.0.1.", lookedUp)
		}
		if dialed != "127.0.0.1:443" {
			t.Fatalf("dialed = %q, want 127.0.0.1:443", dialed)
		}
	})

	t.Run("trailing dot on public IPv4 cannot bypass via DNS rebinding", func(t *testing.T) {
		policy, err := newEndpointPolicy(nil, false, "")
		if err != nil {
			t.Fatal(err)
		}
		policy.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
			if host != "93.184.216.34." {
				t.Fatalf("lookup host = %q", host)
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}
		policy.dialIP = func(context.Context, string, string) (net.Conn, error) {
			t.Fatal("disallowed destination was dialed")
			return nil, nil
		}
		_, err = policy.dialContext(context.Background(), "tcp", "93.184.216.34.:443")
		if !errors.Is(err, errDestinationNotAllowed) {
			t.Fatalf("err = %v, want %v", err, errDestinationNotAllowed)
		}
	})

	t.Run("localhost with trailing dot preserves dot for lookup", func(t *testing.T) {
		policy, err := newEndpointPolicy(nil, false, "")
		if err != nil {
			t.Fatal(err)
		}
		var lookedUp string
		policy.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
			lookedUp = host
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}
		policy.dialIP = func(context.Context, string, string) (net.Conn, error) {
			t.Fatal("loopback was dialed")
			return nil, nil
		}
		_, err = policy.dialContext(context.Background(), "tcp", "localhost.:443")
		if !errors.Is(err, errDestinationNotAllowed) {
			t.Fatalf("err = %v, want %v", err, errDestinationNotAllowed)
		}
		if lookedUp != "localhost." {
			t.Fatalf("lookedUp = %q, want localhost.", lookedUp)
		}
	})

	t.Run("hostname with trailing dot preserves dot for lookup and matches allowlist", func(t *testing.T) {
		policy, err := newEndpointPolicy([]string{"receiver.example"}, false, "")
		if err != nil {
			t.Fatal(err)
		}
		var lookedUp, dialed string
		policy.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
			lookedUp = host
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
		policy.dialIP = func(_ context.Context, _, address string) (net.Conn, error) {
			dialed = address
			return nil, nil
		}
		if _, err := policy.dialContext(context.Background(), "tcp", "Receiver.Example.:443"); err != nil {
			t.Fatal(err)
		}
		if lookedUp != "Receiver.Example." {
			t.Fatalf("lookedUp = %q, want Receiver.Example.", lookedUp)
		}
		if dialed != "93.184.216.34:443" {
			t.Fatalf("dialed = %q, want 93.184.216.34:443", dialed)
		}
	})

	t.Run("IPv4-mapped IPv6 literal dials canonical unmapped address", func(t *testing.T) {
		policy, err := newEndpointPolicy(nil, false, "")
		if err != nil {
			t.Fatal(err)
		}
		var dialed string
		policy.dialIP = func(_ context.Context, _, address string) (net.Conn, error) {
			dialed = address
			return nil, nil
		}
		if _, err := policy.dialContext(context.Background(), "tcp", "[::ffff:93.184.216.34]:443"); err != nil {
			t.Fatal(err)
		}
		if dialed != "93.184.216.34:443" {
			t.Fatalf("dialed = %q, want 93.184.216.34:443", dialed)
		}
	})
}

func TestDeliveryProxyHTTPAndHTTPSConnect(t *testing.T) {
	wantProxyAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("proxyuser:proxy-secret"))
	wantHookAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("hookuser:hook-secret"))

	t.Run("http target via authenticated private proxy", func(t *testing.T) {
		var gotHookAuth, gotProxyAuthAtTarget string
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHookAuth = r.Header.Get("Authorization")
			gotProxyAuthAtTarget = r.Header.Get("Proxy-Authorization")
			w.WriteHeader(http.StatusNoContent)
		}))
		defer target.Close()

		var gotProxyAuth, gotMethod, gotTargetHost string
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotProxyAuth = r.Header.Get("Proxy-Authorization")
			gotMethod = r.Method
			gotTargetHost = r.URL.Host
			fwd, err := http.NewRequestWithContext(r.Context(), r.Method, target.URL+r.URL.RequestURI(), r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			for k, vals := range r.Header {
				if strings.EqualFold(k, "Proxy-Authorization") || strings.EqualFold(k, "Proxy-Connection") {
					continue
				}
				for _, v := range vals {
					fwd.Header.Add(k, v)
				}
			}
			resp, err := http.DefaultTransport.RoundTrip(fwd)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			w.WriteHeader(resp.StatusCode)
		}))
		defer proxy.Close()

		proxyURL, err := url.Parse(proxy.URL)
		if err != nil {
			t.Fatal(err)
		}
		proxyURL.User = url.UserPassword("proxyuser", "proxy-secret")

		lookup := &fakeLookup{subs: map[string]map[string]any{
			"tenant-1/sub-1": activeSub(restHookChannel("http://hookuser:hook-secret@hooks.example.org/notify", "", nil)),
		}}
		opts := testOptions()
		opts.AllowPrivateNetworks = false
		opts.AllowedEndpoints = []string{"hooks.example.org"}
		opts.Proxy = proxyURL.String()
		d := newTestDeliverer(t, lookup, nil, opts)
		d.policy.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
			if host != "hooks.example.org" {
				t.Fatalf("unexpected lookup for %q", host)
			}
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}

		if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, []byte(`{}`)))); err != nil {
			t.Fatal(err)
		}
		if gotMethod != http.MethodPost || gotTargetHost != "hooks.example.org" {
			t.Fatalf("proxy saw %s %q, want POST hooks.example.org", gotMethod, gotTargetHost)
		}
		if gotProxyAuth != wantProxyAuth {
			t.Fatalf("proxy Proxy-Authorization = %q, want %q", gotProxyAuth, wantProxyAuth)
		}
		if gotHookAuth != wantHookAuth {
			t.Fatalf("target Authorization = %q, want %q", gotHookAuth, wantHookAuth)
		}
		if gotProxyAuthAtTarget != "" {
			t.Fatalf("target received Proxy-Authorization %q", gotProxyAuthAtTarget)
		}
	})

	t.Run("https target via CONNECT tunnel on private proxy", func(t *testing.T) {
		var gotSNI, gotHookAuth, gotProxyAuthAtTarget string
		target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS != nil {
				gotSNI = r.TLS.ServerName
			}
			gotHookAuth = r.Header.Get("Authorization")
			gotProxyAuthAtTarget = r.Header.Get("Proxy-Authorization")
			w.WriteHeader(http.StatusNoContent)
		}))
		defer target.Close()

		targetParsed, err := url.Parse(target.URL)
		if err != nil {
			t.Fatal(err)
		}

		var mu sync.Mutex
		var gotConnectHost, gotProxyAuth string
		var tunnelConns []net.Conn
		var wg sync.WaitGroup
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				http.Error(w, "expected CONNECT", http.StatusMethodNotAllowed)
				return
			}
			mu.Lock()
			gotConnectHost = r.Host
			gotProxyAuth = r.Header.Get("Proxy-Authorization")
			mu.Unlock()
			if r.Header.Get("Proxy-Authorization") != wantProxyAuth {
				w.WriteHeader(http.StatusProxyAuthRequired)
				return
			}
			upstream, err := net.Dial("tcp", target.Listener.Addr().String())
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				upstream.Close()
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			clientConn, _, err := hj.Hijack()
			if err != nil {
				upstream.Close()
				return
			}
			mu.Lock()
			tunnelConns = append(tunnelConns, clientConn, upstream)
			mu.Unlock()
			if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
				clientConn.Close()
				upstream.Close()
				return
			}
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = io.Copy(upstream, clientConn)
				if tc, ok := upstream.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
			}()
			go func() {
				defer wg.Done()
				_, _ = io.Copy(clientConn, upstream)
				_ = clientConn.Close()
				_ = upstream.Close()
			}()
		}))
		defer func() {
			mu.Lock()
			conns := append([]net.Conn{}, tunnelConns...)
			mu.Unlock()
			for _, c := range conns {
				_ = c.Close()
			}
			proxy.Close()
			wg.Wait()
		}()

		proxyURL, err := url.Parse(proxy.URL)
		if err != nil {
			t.Fatal(err)
		}
		proxyURL.User = url.UserPassword("proxyuser", "proxy-secret")

		endpoint := "https://hookuser:hook-secret@example.com:" + targetParsed.Port() + "/hook"
		lookup := &fakeLookup{subs: map[string]map[string]any{
			"tenant-1/sub-1": activeSub(restHookChannel(endpoint, "", nil)),
		}}
		opts := testOptions()
		opts.AllowPrivateNetworks = false
		opts.AllowedEndpoints = []string{"example.com"}
		opts.Proxy = proxyURL.String()
		d := newTestDeliverer(t, lookup, target.Client(), opts)
		d.policy.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
			if host != "example.com" {
				t.Fatalf("unexpected lookup for %q", host)
			}
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}

		if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, []byte(`{}`)))); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		connectHost, proxyAuth := gotConnectHost, gotProxyAuth
		mu.Unlock()
		if connectHost != "example.com:"+targetParsed.Port() {
			t.Fatalf("CONNECT host = %q, want example.com:%s", connectHost, targetParsed.Port())
		}
		if proxyAuth != wantProxyAuth {
			t.Fatalf("CONNECT Proxy-Authorization = %q, want %q", proxyAuth, wantProxyAuth)
		}
		if gotSNI != "example.com" {
			t.Fatalf("TLS SNI = %q, want example.com", gotSNI)
		}
		if gotHookAuth != wantHookAuth {
			t.Fatalf("target Authorization = %q, want %q", gotHookAuth, wantHookAuth)
		}
		if gotProxyAuthAtTarget != "" {
			t.Fatalf("target received Proxy-Authorization %q", gotProxyAuthAtTarget)
		}
	})

	t.Run("redirects are not followed through proxy", func(t *testing.T) {
		var proxyHits atomic.Int64
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxyHits.Add(1)
			w.Header().Set("Location", "http://169.254.169.254/latest/meta-data")
			w.WriteHeader(http.StatusFound)
		}))
		defer proxy.Close()

		path := filepath.Join(t.TempDir(), "audit.log")
		lookup := &fakeLookup{subs: map[string]map[string]any{
			"tenant-1/sub-1": activeSub(restHookChannel("http://hooks.example.org/notify", "", nil)),
		}}
		opts := testOptions()
		opts.AllowPrivateNetworks = false
		opts.Proxy = proxy.URL
		opts.AuditPath = path
		d := newTestDeliverer(t, lookup, nil, opts)
		d.policy.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
		if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, []byte(`{}`)))); err != nil {
			t.Fatal(err)
		}
		if proxyHits.Load() != 1 {
			t.Fatalf("proxy hits = %d, want 1", proxyHits.Load())
		}
		records := readAuditRecords(t, path)
		if len(records) != 1 || records[0].Attempts != 1 || records[0].LastStatus != http.StatusFound {
			t.Fatalf("audit records = %+v", records)
		}
	})
}

func TestDeliveryProxyRefusesDisallowedDestinationBeforeProxy(t *testing.T) {
	var proxyHits atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()

	cases := []struct {
		name      string
		endpoint  string
		allowed   []string
		resolved  []netip.Addr
		forbidDNS bool
	}{
		{
			name:     "metadata IP literal",
			endpoint: "http://169.254.169.254/latest/meta-data",
		},
		{
			name:     "proxy own loopback address as target",
			endpoint: proxy.URL + "/hook",
		},
		{
			name:     "hostname resolving to private IP",
			endpoint: "http://internal.example/hook",
			resolved: []netip.Addr{netip.MustParseAddr("10.0.0.5")},
		},
		{
			name:     "hostname resolving to public and private IPs",
			endpoint: "http://mixed.example/hook",
			resolved: []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("169.254.169.254")},
		},
		{
			name:     "allowlisted hostname resolving to private IP",
			endpoint: "http://hooks.example.org/hook",
			allowed:  []string{"*.example.org"},
			resolved: []netip.Addr{netip.MustParseAddr("127.0.0.1")},
		},
		{
			name:      "unlisted hostname blocked before DNS",
			endpoint:  "http://unlisted.example/hook",
			allowed:   []string{"hooks.example.org"},
			forbidDNS: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proxyHits.Store(0)
			path := filepath.Join(t.TempDir(), "audit.log")
			lookup := &fakeLookup{subs: map[string]map[string]any{
				"tenant-1/sub-1": activeSub(restHookChannel(tc.endpoint, "", nil)),
			}}
			opts := testOptions()
			opts.AllowPrivateNetworks = false
			opts.AllowedEndpoints = tc.allowed
			opts.Proxy = proxy.URL
			opts.AuditPath = path
			d := newTestDeliverer(t, lookup, nil, opts)
			d.policy.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
				if tc.forbidDNS {
					t.Fatal("unexpected DNS lookup for unlisted host")
				}
				return tc.resolved, nil
			}
			if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, []byte(`{}`)))); err != nil {
				t.Fatal(err)
			}
			if proxyHits.Load() != 0 {
				t.Fatalf("proxy hits = %d, want 0", proxyHits.Load())
			}
			records := readAuditRecords(t, path)
			if len(records) != 1 || records[0].Attempts != 1 || !strings.Contains(records[0].LastError, "refused by network policy") {
				t.Fatalf("audit records = %+v", records)
			}
		})
	}
}

func TestPolicyDialGuardExemptsOnlyConfiguredProxyHostPort(t *testing.T) {
	t.Run("IP proxy", func(t *testing.T) {
		policy, err := newEndpointPolicy([]string{"hooks.example.org"}, false, "http://127.0.0.1:3128")
		if err != nil {
			t.Fatal(err)
		}
		var dialed string
		policy.dialIP = func(_ context.Context, _, address string) (net.Conn, error) {
			dialed = address
			return nil, nil
		}
		if _, err := policy.dialContext(context.Background(), "tcp", "127.0.0.1:3128"); err != nil {
			t.Fatalf("proxy dial failed: %v", err)
		}
		if dialed != "127.0.0.1:3128" {
			t.Fatalf("dialed = %q, want 127.0.0.1:3128", dialed)
		}
		for _, other := range []string{"127.0.0.1:8080", "169.254.169.254:3128", "10.0.0.1:3128"} {
			dialed = ""
			if _, err := policy.dialContext(context.Background(), "tcp", other); !errors.Is(err, errDestinationNotAllowed) || dialed != "" {
				t.Fatalf("dialContext(%s) = %v, dialed = %q; want refused", other, err, dialed)
			}
		}
	})

	t.Run("hostname proxy with private resolution and default https port", func(t *testing.T) {
		policy, err := newEndpointPolicy([]string{"hooks.example.org"}, false, "https://proxy.internal")
		if err != nil {
			t.Fatal(err)
		}
		policy.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "proxy.internal" {
				return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("10.0.0.9")}, nil
		}
		var dialed string
		policy.dialIP = func(_ context.Context, _, address string) (net.Conn, error) {
			dialed = address
			return nil, nil
		}
		if _, err := policy.dialContext(context.Background(), "tcp", "proxy.internal:443"); err != nil {
			t.Fatalf("proxy dial failed: %v", err)
		}
		if dialed != "10.0.0.5:443" {
			t.Fatalf("dialed = %q, want 10.0.0.5:443", dialed)
		}
		for _, other := range []string{"proxy.internal:80", "10.0.0.5:443", "other.internal:443"} {
			dialed = ""
			if _, err := policy.dialContext(context.Background(), "tcp", other); !errors.Is(err, errDestinationNotAllowed) || dialed != "" {
				t.Fatalf("dialContext(%s) = %v, dialed = %q; want refused", other, err, dialed)
			}
		}
	})
}

func TestDeliveryProxyCredentialsNeverLeak(t *testing.T) {
	secrets := []string{
		"proxyuser",
		"proxy-secret-xyz",
		base64.StdEncoding.EncodeToString([]byte("proxyuser:proxy-secret-xyz")),
	}

	t.Run("New rejects invalid proxy without echoing credentials", func(t *testing.T) {
		for _, raw := range []string{
			"socks5://proxyuser:proxy-secret-xyz@proxy.internal:1080",
			"http://proxyuser:proxy-secret-xyz@bad host:3128",
			"http://proxyuser:proxy-secret-xyz@proxy.internal:99999",
		} {
			opts := testOptions()
			opts.AuditPath = filepath.Join(t.TempDir(), "audit.log")
			opts.Proxy = raw
			_, err := New(opts, &fakeLookup{}, nil, nil)
			if err == nil {
				t.Fatalf("New accepted invalid proxy %q", raw)
			}
			for _, secret := range secrets {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("New error leaked %q: %v", secret, err)
				}
			}
		}
	})

	t.Run("unreachable proxy and 407 CONNECT do not leak credentials to logs or audit", func(t *testing.T) {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusProxyAuthRequired)
		}))
		defer proxy.Close()
		proxyURL, err := url.Parse(proxy.URL)
		if err != nil {
			t.Fatal(err)
		}
		proxyURL.User = url.UserPassword("proxyuser", "proxy-secret-xyz")

		for _, tc := range []struct {
			name     string
			endpoint string
			closeNow bool
		}{
			{"407 on CONNECT", "https://hooks.example.org/hook", false},
			{"proxy unreachable", "http://hooks.example.org/hook", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.closeNow {
					proxy.Close()
				}
				var logs bytes.Buffer
				log := slog.New(slog.NewTextHandler(&logs, nil))
				path := filepath.Join(t.TempDir(), "audit.log")
				lookup := &fakeLookup{subs: map[string]map[string]any{
					"tenant-1/sub-1": activeSub(restHookChannel(tc.endpoint, "", nil)),
				}}
				opts := testOptions()
				opts.MaxRetries = 0
				opts.AllowPrivateNetworks = false
				opts.Proxy = proxyURL.String()
				opts.AuditPath = path
				d := newTestDelivererWithLogger(t, lookup, nil, opts, log)
				d.policy.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
				}
				if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, []byte(`{}`)))); err != nil {
					t.Fatal(err)
				}
				auditData, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if len(auditData) == 0 {
					t.Fatal("expected audit record")
				}
				for _, secret := range secrets {
					if bytes.Contains(auditData, []byte(secret)) {
						t.Fatalf("audit leaked %q: %s", secret, auditData)
					}
					if strings.Contains(logs.String(), secret) {
						t.Fatalf("logs leaked %q: %s", secret, logs.String())
					}
				}
			})
		}
	})
}

func TestEmptyProxyIgnoresEnvironmentProxyVars(t *testing.T) {
	var proxyHits, targetHits atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")

	lookup := &fakeLookup{subs: map[string]map[string]any{
		"tenant-1/sub-1": activeSub(restHookChannel(target.URL+"/hook", "", nil)),
	}}
	opts := testOptions()
	opts.AllowPrivateNetworks = true
	opts.Proxy = ""
	d := newTestDeliverer(t, lookup, nil, opts)
	tr, ok := d.client.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatal("delivery transport must not use an environment proxy when delivery.proxy is empty")
	}
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, []byte(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if targetHits.Load() != 1 || proxyHits.Load() != 0 {
		t.Fatalf("targetHits = %d, proxyHits = %d; want 1 and 0", targetHits.Load(), proxyHits.Load())
	}
}

func TestAllowlistNormalizesMappedIPv4Prefixes(t *testing.T) {
	p, err := newEndpointPolicy([]string{"::ffff:10.0.0.0/120"}, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if !p.ipInAllowlist(netip.MustParseAddr("10.0.0.5")) {
		t.Fatal("mapped IPv4 prefix must match its unmapped address")
	}
	if p.ipInAllowlist(netip.MustParseAddr("10.0.1.5")) {
		t.Fatal("mapped IPv4 prefix must not match outside its range")
	}
}
