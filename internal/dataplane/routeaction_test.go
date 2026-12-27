package dataplane

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	pb "github.com/Josephfell/Jbalance/proto"
)

// ---------------------------------------------------------------------------
// F2 — redirect action (routeRedirect)
// ---------------------------------------------------------------------------

func TestRedirectFromProto_NilAndEmptyDisabled(t *testing.T) {
	if redirectFromProto(nil).enabled() {
		t.Error("nil RouteRedirect should be disabled")
	}
	if redirectFromProto(&pb.RouteRedirect{Location: ""}).enabled() {
		t.Error("empty location should disable the redirect")
	}
}

func TestRedirectFromProto_Enabled(t *testing.T) {
	rd := redirectFromProto(&pb.RouteRedirect{Location: "https://example.com/new", StatusCode: 301})
	if !rd.enabled() {
		t.Fatal("a location should enable the redirect")
	}
	if rd.location != "https://example.com/new" {
		t.Errorf("location not carried through, got %q", rd.location)
	}
	if rd.code() != http.StatusMovedPermanently {
		t.Errorf("expected 301 honoured, got %d", rd.code())
	}
}

func TestRedirectCode_DefaultsAndClamps(t *testing.T) {
	cases := []struct {
		name string
		in   int32
		want int
	}{
		{"zero defaults to 302", 0, http.StatusFound},
		{"301 honoured", 301, http.StatusMovedPermanently},
		{"302 honoured", 302, http.StatusFound},
		{"303 honoured", 303, http.StatusSeeOther},
		{"307 honoured", 307, http.StatusTemporaryRedirect},
		{"308 honoured", 308, http.StatusPermanentRedirect},
		{"non-redirect 200 clamps to 302", 200, http.StatusFound},
		{"non-redirect 404 clamps to 302", 404, http.StatusFound},
		{"other 3xx (304) clamps to 302", 304, http.StatusFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rd := redirectFromProto(&pb.RouteRedirect{Location: "/x", StatusCode: c.in})
			if got := rd.code(); got != c.want {
				t.Errorf("code() = %d, want %d", got, c.want)
			}
		})
	}
}

func TestRedirectServe_WritesLocationAndStatus(t *testing.T) {
	rd := redirectFromProto(&pb.RouteRedirect{Location: "https://example.com/new", StatusCode: 308})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/old", nil)
	rd.serve(rec, req)

	if rec.Code != http.StatusPermanentRedirect {
		t.Errorf("expected 308, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "https://example.com/new" {
		t.Errorf("expected Location header set to target, got %q", loc)
	}
}

// TestProxy_RedirectRouteNeverReachesBackend proves the wiring: a matched
// redirect route answers directly and never dials the backend group.
func TestProxy_RedirectRouteNeverReachesBackend(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	webAddr, webCleanup := newTestBackend(t, "web")
	defer webCleanup()

	routes := NewRouteTable("web-tier")
	routes.Update(&pb.RouteTable{Version: 1, Routes: []*pb.Route{
		{
			PathPrefix:  "/old/",
			TargetGroup: "web-tier",
			Redirect:    &pb.RouteRedirect{Location: "https://example.com/new", StatusCode: 301},
		},
	}})

	groups := NewGroupManager(ctx, "127.0.0.1:1", "dp-test", nil, "", HealthCheckConfig{Interval: time.Hour, Timeout: time.Second, FailureThreshold: 3, SuccessThreshold: 2}, time.Hour)
	groups.Ensure("web-tier").Update(&pb.BackendSet{Group: "web-tier", Version: 1, Backends: []*pb.Backend{{Address: webAddr, Weight: 1}}})

	proxy := NewProxy(routes, groups, nil, ProxyConfig{})

	// A matched redirect route: expect 301 + Location, backend body NOT served.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/old/thing", nil)
	proxy.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("expected 301 redirect, got %d: %s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "https://example.com/new" {
		t.Errorf("expected redirect Location, got %q", loc)
	}
	if rec.Body.String() == "web" {
		t.Error("redirect route must not proxy to the backend")
	}

	// A non-matching path still proxies normally to the default group.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/other", nil)
	proxy.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || rec2.Body.String() != "web" {
		t.Errorf("non-redirect path should proxy normally, got %d %q", rec2.Code, rec2.Body.String())
	}
}

// ---------------------------------------------------------------------------
// F3 — per-route IP allow/deny CIDR ACL (routeIPACL)
// ---------------------------------------------------------------------------

func TestIPACLFromProto_DisabledCases(t *testing.T) {
	cases := []struct {
		name string
		in   *pb.RouteIPACL
	}{
		{"nil", nil},
		{"empty mode", &pb.RouteIPACL{Mode: "", Cidrs: []string{"10.0.0.0/8"}}},
		{"deny mode but no parseable nets", &pb.RouteIPACL{Mode: "deny", Cidrs: []string{"", "not-an-ip"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			acl := ipACLFromProto(c.in)
			if acl.enabled() {
				t.Errorf("expected disabled ACL, got enabled")
			}
			// A disabled ACL allows everyone (fail-open when unconfigured).
			if !acl.allows("1.2.3.4") {
				t.Error("disabled ACL should allow all clients")
			}
		})
	}
}

func TestIPACLAllowMode(t *testing.T) {
	acl := ipACLFromProto(&pb.RouteIPACL{Mode: "allow", Cidrs: []string{"10.0.0.0/8", "192.168.1.5"}})
	if !acl.enabled() {
		t.Fatal("allow mode with valid nets should be enabled")
	}
	// Inside an allowed CIDR.
	if !acl.allows("10.5.5.5") {
		t.Error("10.5.5.5 is inside 10.0.0.0/8 and should be allowed")
	}
	// Bare-IP entry treated as /32.
	if !acl.allows("192.168.1.5") {
		t.Error("192.168.1.5 exactly should be allowed")
	}
	if acl.allows("192.168.1.6") {
		t.Error("192.168.1.6 is outside the single-host entry and should be denied")
	}
	// Not in any allowed net.
	if acl.allows("8.8.8.8") {
		t.Error("8.8.8.8 is not in any allowed net and should be denied")
	}
}

func TestIPACLDenyMode(t *testing.T) {
	acl := ipACLFromProto(&pb.RouteIPACL{Mode: "deny", Cidrs: []string{"203.0.113.0/24"}})
	if !acl.enabled() {
		t.Fatal("deny mode with valid nets should be enabled")
	}
	// Inside the denied CIDR -> rejected.
	if acl.allows("203.0.113.7") {
		t.Error("203.0.113.7 is in the denied net and should be rejected")
	}
	// Outside the denied CIDR -> allowed.
	if !acl.allows("8.8.8.8") {
		t.Error("8.8.8.8 is outside the denied net and should be allowed")
	}
}

func TestIPACLFailsClosedOnBadClientIP(t *testing.T) {
	acl := ipACLFromProto(&pb.RouteIPACL{Mode: "allow", Cidrs: []string{"10.0.0.0/8"}})
	if acl.allows("") {
		t.Error("empty client IP must be rejected (fail closed) when an ACL is configured")
	}
	if acl.allows("garbage") {
		t.Error("unparseable client IP must be rejected (fail closed)")
	}
}

func TestIPACLIPv6(t *testing.T) {
	acl := ipACLFromProto(&pb.RouteIPACL{Mode: "allow", Cidrs: []string{"2001:db8::/32"}})
	if !acl.allows("2001:db8::1") {
		t.Error("2001:db8::1 is inside 2001:db8::/32 and should be allowed")
	}
	if acl.allows("2001:dead::1") {
		t.Error("2001:dead::1 is outside 2001:db8::/32 and should be denied")
	}
}

// F2: a configured mode that cannot be enforced must fail closed.
func TestIPACLFromProto_FailsClosed(t *testing.T) {
	cases := []struct {
		name string
		in   *pb.RouteIPACL
	}{
		{"unknown mode", &pb.RouteIPACL{Mode: "block", Cidrs: []string{"10.0.0.0/8"}}},
		{"allow, no entries", &pb.RouteIPACL{Mode: "allow"}},
		{"allow, no parseable nets", &pb.RouteIPACL{Mode: "allow", Cidrs: []string{"", "not-an-ip", "10.0.0.0/33"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			acl := ipACLFromProto(c.in)
			if !acl.enabled() {
				t.Fatal("expected ACL to stay enabled")
			}
			for _, ip := range []string{"10.1.2.3", "8.8.8.8", ""} {
				if acl.allows(ip) {
					t.Errorf("broken ACL must deny %q", ip)
				}
			}
		})
	}
}

func mustNets(t *testing.T, entries ...string) []*net.IPNet {
	t.Helper()
	n, err := ParseTrustedProxies(entries)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// F1/F3: the ACL client IP comes from the TCP peer unless the peer is a
// trusted proxy, in which case the right-most untrusted XFF hop is used.
func TestACLClientIP(t *testing.T) {
	trusted := mustNets(t, "192.0.2.0/24", "2001:db8::1")
	cases := []struct {
		name    string
		remote  string
		xff     []string
		trusted []*net.IPNet
		want    string
	}{
		{"plain ipv4 peer", "203.0.113.9:4000", nil, nil, "203.0.113.9"},
		{"ipv6 loopback", "[::1]:80", nil, nil, "::1"},
		{"ipv4-mapped ipv6", "[::ffff:10.0.0.1]:80", nil, nil, "10.0.0.1"},
		{"ipv6 zone dropped", "[fe80::1%eth0]:80", nil, nil, "fe80::1"},
		{"no port", "203.0.113.9", nil, nil, "203.0.113.9"},
		{"garbage peer fails closed", "not-an-ip:80", nil, nil, ""},
		{"xff ignored when no trusted proxies", "203.0.113.9:4000", []string{"10.1.2.3"}, nil, "203.0.113.9"},
		{"xff ignored from untrusted peer", "203.0.113.9:4000", []string{"10.1.2.3"}, trusted, "203.0.113.9"},
		{"trusted peer, rightmost untrusted hop", "192.0.2.5:4000", []string{"10.9.9.9, 198.51.100.7"}, trusted, "198.51.100.7"},
		{"spoofed leftmost entry is not used", "192.0.2.5:4000", []string{"10.1.2.3, 198.51.100.7, 192.0.2.8"}, trusted, "198.51.100.7"},
		{"multiple header lines", "192.0.2.5:4000", []string{"10.1.2.3", "198.51.100.7"}, trusted, "198.51.100.7"},
		{"trusted peer without header is the client", "192.0.2.5:4000", nil, trusted, "192.0.2.5"},
		{"all hops trusted", "192.0.2.5:4000", []string{"192.0.2.6"}, trusted, "192.0.2.5"},
		{"malformed chain fails closed", "192.0.2.5:4000", []string{"198.51.100.7, bogus"}, trusted, ""},
		{"trusted ipv6 peer", "[2001:db8::1]:443", []string{"198.51.100.7"}, trusted, "198.51.100.7"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = c.remote
			for _, h := range c.xff {
				r.Header.Add("X-Forwarded-For", h)
			}
			if got := aclClientIP(r, c.trusted); got != c.want {
				t.Errorf("aclClientIP = %q, want %q", got, c.want)
			}
		})
	}
}

func TestParseTrustedProxies(t *testing.T) {
	if n, err := ParseTrustedProxies([]string{"", " 10.0.0.0/8 ", "192.0.2.1"}); err != nil || len(n) != 2 {
		t.Fatalf("got %v, %v", n, err)
	}
	if _, err := ParseTrustedProxies([]string{"10.0.0.0/33"}); err == nil {
		t.Error("expected error for a bad entry")
	}
}

// F3: the access-log client IP no longer keeps brackets on IPv6 peers.
func TestClientIP_IPv6Peer(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "[::1]:80"
	if got := clientIP(r); got != "::1" {
		t.Errorf("clientIP = %q, want ::1", got)
	}
}

// TestProxy_IPACLRejectsAndAllows proves the edge wiring: a client outside
// an allow-list gets 403 and never reaches the backend; an allowed client
// (identified by its TCP peer address) proxies normally. A spoofed
// X-Forwarded-For from an untrusted peer must NOT bypass the allow-list.
func TestProxy_IPACLRejectsAndAllows(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	apiAddr, apiCleanup := newTestBackend(t, "api")
	defer apiCleanup()

	routes := NewRouteTable("web-tier")
	routes.Update(&pb.RouteTable{Version: 1, Routes: []*pb.Route{
		{
			PathPrefix:  "/api/",
			TargetGroup: "api-tier",
			IpAcl:       &pb.RouteIPACL{Mode: "allow", Cidrs: []string{"10.0.0.0/8"}},
		},
	}})

	groups := NewGroupManager(ctx, "127.0.0.1:1", "dp-test", nil, "", HealthCheckConfig{Interval: time.Hour, Timeout: time.Second, FailureThreshold: 3, SuccessThreshold: 2}, time.Hour)
	groups.Ensure("api-tier").Update(&pb.BackendSet{Group: "api-tier", Version: 1, Backends: []*pb.Backend{{Address: apiAddr, Weight: 1}}})

	proxy := NewProxy(routes, groups, nil, ProxyConfig{})

	// Denied client (not in 10.0.0.0/8): 403, backend never reached.
	recDeny := httptest.NewRecorder()
	reqDeny := httptest.NewRequest(http.MethodGet, "/api/users", nil)
	reqDeny.RemoteAddr = "8.8.8.8:5555"
	proxy.Handler().ServeHTTP(recDeny, reqDeny)
	if recDeny.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for denied client, got %d: %s", recDeny.Code, recDeny.Body.String())
	}
	if recDeny.Body.String() == "api" {
		t.Error("denied client must not reach the backend")
	}

	// Allowed client (inside 10.0.0.0/8): proxies to the backend.
	recAllow := httptest.NewRecorder()
	reqAllow := httptest.NewRequest(http.MethodGet, "/api/users", nil)
	reqAllow.RemoteAddr = "10.1.2.3:5555"
	proxy.Handler().ServeHTTP(recAllow, reqAllow)
	if recAllow.Code != http.StatusOK || recAllow.Body.String() != "api" {
		t.Errorf("allowed client should proxy normally, got %d %q", recAllow.Code, recAllow.Body.String())
	}

	// Spoofed XFF from an untrusted peer: still 403, backend not reached.
	recSpoof := httptest.NewRecorder()
	reqSpoof := httptest.NewRequest(http.MethodGet, "/api/users", nil)
	reqSpoof.RemoteAddr = "8.8.8.8:5555"
	reqSpoof.Header.Set("X-Forwarded-For", "10.1.2.3")
	proxy.Handler().ServeHTTP(recSpoof, reqSpoof)
	if recSpoof.Code != http.StatusForbidden {
		t.Fatalf("X-Forwarded-For from an untrusted peer must not bypass the allow-list, got %d", recSpoof.Code)
	}

	// With the peer configured as a trusted proxy, XFF is honoured.
	_, tnet, _ := net.ParseCIDR("8.8.8.0/24")
	trustedProxy := NewProxy(routes, groups, nil, ProxyConfig{TrustedProxies: []*net.IPNet{tnet}})
	recTrusted := httptest.NewRecorder()
	reqTrusted := httptest.NewRequest(http.MethodGet, "/api/users", nil)
	reqTrusted.RemoteAddr = "8.8.8.8:5555"
	reqTrusted.Header.Set("X-Forwarded-For", "10.1.2.3")
	trustedProxy.Handler().ServeHTTP(recTrusted, reqTrusted)
	if recTrusted.Code != http.StatusOK {
		t.Errorf("trusted proxy with allowed client in XFF should proxy, got %d", recTrusted.Code)
	}
}

// TestProxy_BrokenAllowACLDeniesAll proves the end-to-end fail-closed
// path: an allow ACL with no usable entries must 403, not open the route.
func TestProxy_BrokenAllowACLDeniesAll(t *testing.T) {
	routes := NewRouteTable("web-tier")
	routes.Update(&pb.RouteTable{Version: 1, Routes: []*pb.Route{
		{PathPrefix: "/", TargetGroup: "web-tier", IpAcl: &pb.RouteIPACL{Mode: "allow", Cidrs: []string{"10.0.0.0/33"}}},
	}})
	proxy := NewProxy(routes, nil, nil, ProxyConfig{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.1.2.3:1"
	proxy.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec.Code)
	}
}
