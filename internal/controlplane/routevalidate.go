package controlplane

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// ErrInvalidRoute is wrapped by every route validation failure so callers
// (the admin form) can tell bad input from a persistence error.
var ErrInvalidRoute = errors.New("invalid route")

// ValidateRoute checks the security-relevant parts of one route at save
// time, so bad config is rejected loudly instead of being published (or
// silently dropped, which for an IP allow-list would open the route).
// allowedRedirectHosts, when non-empty, restricts absolute redirect
// targets to those hostnames; relative paths are always allowed.
func ValidateRoute(r Route, allowedRedirectHosts []string) error {
	if err := validateIPACL(r.IPACL); err != nil {
		return err
	}
	if err := validateRedirect(r.Redirect, allowedRedirectHosts); err != nil {
		return err
	}
	// A redirect answers before edge authentication runs, so a route with
	// both would silently ignore its auth. Reject the combination rather
	// than leave a route that looks protected but is not.
	if r.Redirect != nil && r.Redirect.Location != "" && r.Auth != nil && r.Auth.Mode != "" && r.Auth.Mode != "none" {
		return errors.New("route: redirect and auth cannot be combined (the redirect is served before authentication)")
	}
	return nil
}

// ValidateRoutes validates every route, naming the offending row.
func ValidateRoutes(routes []Route, allowedRedirectHosts []string) error {
	for i, r := range routes {
		if err := ValidateRoute(r, allowedRedirectHosts); err != nil {
			return fmt.Errorf("%w: route %d: %v", ErrInvalidRoute, i+1, err)
		}
	}
	return nil
}

func validateIPACL(a *RouteIPACL) error {
	if a == nil {
		return nil
	}
	if a.Mode != "allow" && a.Mode != "deny" {
		return fmt.Errorf("ip acl: mode must be allow or deny, got %q", a.Mode)
	}
	if len(a.CIDRs) == 0 {
		return errors.New("ip acl: at least one CIDR or IP is required")
	}
	for _, c := range a.CIDRs {
		if _, _, err := net.ParseCIDR(c); err != nil && net.ParseIP(c) == nil {
			return fmt.Errorf("ip acl: invalid entry %q", c)
		}
	}
	return nil
}

func validateRedirect(rd *RouteRedirect, allowedHosts []string) error {
	if rd == nil || rd.Location == "" {
		return nil
	}
	for _, c := range rd.Location {
		if c < 0x20 || c == 0x7f {
			return errors.New("redirect: control characters are not allowed in location")
		}
	}
	u, err := url.Parse(rd.Location)
	if err != nil {
		return fmt.Errorf("redirect: invalid location: %w", err)
	}
	if u.Scheme == "" && u.Host == "" {
		// Relative reference. Must be a rooted path: "//host" is
		// scheme-relative (handled above as Host != ""), and a bare
		// "evil.com/x" would resolve relative to the current path.
		if !strings.HasPrefix(rd.Location, "/") {
			return errors.New("redirect: location must be an absolute http(s) URL or a path starting with /")
		}
		if strings.HasPrefix(rd.Location, "/\\") {
			return errors.New("redirect: location must not start with /\\")
		}
		return nil
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("redirect: scheme must be http or https")
	}
	if u.Hostname() == "" {
		return errors.New("redirect: absolute location needs a host")
	}
	if len(allowedHosts) > 0 {
		for _, h := range allowedHosts {
			if strings.EqualFold(h, u.Hostname()) {
				return nil
			}
		}
		return fmt.Errorf("redirect: host %q is not in the allowed redirect hosts", u.Hostname())
	}
	return nil
}
