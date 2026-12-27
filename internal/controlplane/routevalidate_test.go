package controlplane

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateRoute_IPACL(t *testing.T) {
	bad := []*RouteIPACL{
		{Mode: "alow", CIDRs: []string{"10.0.0.0/8"}},
		{Mode: "", CIDRs: []string{"10.0.0.0/8"}},
		{Mode: "allow"},
		{Mode: "allow", CIDRs: []string{"10.0.0.0/33"}},
		{Mode: "deny", CIDRs: []string{"10.0.0.0/8", "typo"}},
	}
	for _, a := range bad {
		if err := ValidateRoute(Route{IPACL: a}, nil); err == nil {
			t.Errorf("expected rejection for %+v", a)
		}
	}
	good := []*RouteIPACL{nil, {Mode: "allow", CIDRs: []string{"10.0.0.0/8", "192.168.1.5", "2001:db8::/32"}}, {Mode: "deny", CIDRs: []string{"::1"}}}
	for _, a := range good {
		if err := ValidateRoute(Route{IPACL: a}, nil); err != nil {
			t.Errorf("unexpected rejection for %+v: %v", a, err)
		}
	}
}

func TestValidateRoute_Redirect(t *testing.T) {
	bad := []string{
		"javascript:alert(1)", "data:text/html,x", "ftp://example.com/x", "//evil.example/x",
		"evil.example/x", "/ok\r\nSet-Cookie: a=b", "/x\x00", "/\\evil.example", "https:///nohost", "http://[bad",
	}
	for _, loc := range bad {
		if err := ValidateRoute(Route{Redirect: &RouteRedirect{Location: loc}}, nil); err == nil {
			t.Errorf("expected rejection for %q", loc)
		}
	}
	good := []string{"/new-path", "/a?b=c#d", "http://example.com/x", "https://example.com/new"}
	for _, loc := range good {
		if err := ValidateRoute(Route{Redirect: &RouteRedirect{Location: loc}}, nil); err != nil {
			t.Errorf("unexpected rejection for %q: %v", loc, err)
		}
	}
}

func TestValidateRoute_RedirectAllowedHosts(t *testing.T) {
	hosts := []string{"example.com"}
	if err := ValidateRoute(Route{Redirect: &RouteRedirect{Location: "https://EXAMPLE.com/x"}}, hosts); err != nil {
		t.Errorf("allowed host rejected: %v", err)
	}
	if err := ValidateRoute(Route{Redirect: &RouteRedirect{Location: "https://evil.example/x"}}, hosts); err == nil {
		t.Error("host outside allow-list accepted")
	}
	if err := ValidateRoute(Route{Redirect: &RouteRedirect{Location: "/local"}}, hosts); err != nil {
		t.Errorf("relative path rejected: %v", err)
	}
}

func TestValidateRoute_RedirectWithAuthRejected(t *testing.T) {
	r := Route{Redirect: &RouteRedirect{Location: "/x"}, Auth: &RouteAuth{Mode: "api_key"}}
	if err := ValidateRoute(r, nil); err == nil || !strings.Contains(err.Error(), "auth") {
		t.Errorf("expected redirect+auth rejection, got %v", err)
	}
	r.Auth = &RouteAuth{Mode: "none"}
	if err := ValidateRoute(r, nil); err != nil {
		t.Errorf("auth mode none should be allowed with redirect: %v", err)
	}
}

func TestServerSetRoutes_RejectsInvalid(t *testing.T) {
	srv := NewServer(nil, nil, nil, NewRouteStoreWithBackend(nil, ""), nil, nil)
	err := srv.SetRoutes([]Route{{TargetGroup: "g", IPACL: &RouteIPACL{Mode: "allow", CIDRs: []string{"10.0.0.0/33"}}}})
	if !errors.Is(err, ErrInvalidRoute) {
		t.Fatalf("expected ErrInvalidRoute, got %v", err)
	}
	if len(srv.Routes()) != 0 {
		t.Error("invalid table must not be stored")
	}
	srv.SetRedirectAllowedHosts([]string{"example.com"})
	if err := srv.SetRoutes([]Route{{TargetGroup: "g", Redirect: &RouteRedirect{Location: "https://evil.example"}}}); !errors.Is(err, ErrInvalidRoute) {
		t.Fatalf("expected host rejection, got %v", err)
	}
	if err := srv.SetRoutes([]Route{{TargetGroup: "g", IPACL: &RouteIPACL{Mode: "allow", CIDRs: []string{"10.0.0.0/8"}}}}); err != nil {
		t.Fatalf("valid table rejected: %v", err)
	}
}
