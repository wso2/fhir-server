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
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wso2/fhir-server/internal/subscription"
)

func TestPolicyRefusesNonPublicDestinationsAtDial(t *testing.T) {
	for _, ip := range []string{
		"127.0.0.1",
		"10.0.0.8",
		"169.254.169.254",
		"0.0.0.0",
		"224.0.0.1",
		"100.64.0.1",
		"255.255.255.255",
		"::1",
		"fe80::1",
		"fc00::1",
		"::",
		"ff02::1",
		"::ffff:169.254.169.254",
		"::ffff:127.0.0.1",
	} {
		t.Run(ip, func(t *testing.T) {
			policy, err := newEndpointPolicy(nil, false)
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
		{"host allowlist public IP", "receiver.example", "192.0.2.1", []string{"receiver.example"}, false},
		{"wildcard host allowlist public IP", "receiver.example.org", "192.0.2.1", []string{"*.example.org"}, false},
		{"host allowlist with private networks enabled", "receiver.example", "127.0.0.1", []string{"receiver.example"}, true},
		{"host and CIDR allowlist", "receiver.example.org", "127.0.0.1", []string{"*.example.org", "127.0.0.0/8"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, err := newEndpointPolicy(tc.allowed, tc.allowPrivate)
			if err != nil {
				t.Fatal(err)
			}
			policy.lookupIP = func(context.Context, string) ([]net.IP, error) {
				return []net.IP{net.ParseIP(tc.resolvedIP)}, nil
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
		{"wildcard does not match apex", "example.org", "192.0.2.1", []string{"*.example.org"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, err := newEndpointPolicy(tc.allowed, false)
			if err != nil {
				t.Fatal(err)
			}
			policy.lookupIP = func(context.Context, string) ([]net.IP, error) {
				return []net.IP{net.ParseIP(tc.resolvedIP)}, nil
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
	policy, err := newEndpointPolicy([]string{"example.org"}, false)
	if err != nil {
		t.Fatal(err)
	}
	policy.lookupIP = func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("192.0.2.1")}, nil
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
	d.policy.lookupIP = func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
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
