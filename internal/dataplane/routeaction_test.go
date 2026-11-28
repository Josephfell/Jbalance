package dataplane

import (
	"context"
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
		{"unknown mode", &pb.RouteIPACL{Mode: "block", Cidrs: []string{"10.0.0.0/8"}}},
		{"allow mode but no parseable nets", &pb.RouteIPACL{Mode: "allow", Cidrs: []string{"", "not-an-ip", "999.999/8"}}},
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

// TestProxy_IPACLRejectsAndAllows proves the edge wiring: a client outside
// an allow-list gets 403 and never reaches the backend; an allowed client
// (identified via X-Forwarded-For, matching clientIP resolution) proxies
// normally.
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
	reqDeny.Header.Set("X-Forwarded-For", "8.8.8.8")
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
	reqAllow.Header.Set("X-Forwarded-For", "10.1.2.3")
	proxy.Handler().ServeHTTP(recAllow, reqAllow)
	if recAllow.Code != http.StatusOK || recAllow.Body.String() != "api" {
		t.Errorf("allowed client should proxy normally, got %d %q", recAllow.Code, recAllow.Body.String())
	}
}
