package dataplane

import (
	"net"
	"net/http"

	pb "github.com/Josephfell/Jbalance/proto"
)

// routeRedirect is the data plane's local form of pb.RouteRedirect: a
// matched route answered with an HTTP redirect instead of being proxied.
// Zero value (empty location) means no redirect.
type routeRedirect struct {
	location   string
	statusCode int
}

// redirectFromProto converts a pb.RouteRedirect (possibly nil) into the
// local form. An empty location yields the zero value (no redirect).
func redirectFromProto(r *pb.RouteRedirect) routeRedirect {
	if r == nil || r.Location == "" {
		return routeRedirect{}
	}
	return routeRedirect{location: r.Location, statusCode: int(r.StatusCode)}
}

// enabled reports whether this route redirects rather than proxying.
func (rd routeRedirect) enabled() bool { return rd.location != "" }

// code returns the HTTP status code to use for the redirect, defaulting
// to 302 and clamping any non-3xx-redirect value to 302 so a
// misconfigured route can never emit a non-redirect status here.
func (rd routeRedirect) code() int {
	switch rd.statusCode {
	case http.StatusMovedPermanently, // 301
		http.StatusFound,             // 302
		http.StatusSeeOther,          // 303
		http.StatusTemporaryRedirect, // 307
		http.StatusPermanentRedirect: // 308
		return rd.statusCode
	default:
		return http.StatusFound
	}
}

// serve writes the redirect response to the client.
func (rd routeRedirect) serve(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, rd.location, rd.code())
}

// routeIPACL is the data plane's local form of pb.RouteIPACL: a per-route
// client-IP allow/deny list, evaluated at the edge. Zero value (empty
// mode / no nets) means no restriction.
type routeIPACL struct {
	// mode is "allow" or "deny"; empty disables the ACL.
	mode string
	// nets are the parsed CIDR blocks the mode applies to. Parsing at
	// conversion time (rather than per request) keeps request-path work
	// to a set of cheap net.IPNet.Contains checks.
	nets []*net.IPNet
}

// ipACLFromProto converts a pb.RouteIPACL (possibly nil) into the local
// form, parsing each CIDR (a bare IP is accepted and treated as a
// single-host /32 or /128). Entries that fail to parse are dropped; a
// mode with no successfully-parsed nets yields the zero value (no ACL),
// so a route is never left with a mode but nothing to match against.
func ipACLFromProto(a *pb.RouteIPACL) routeIPACL {
	if a == nil || (a.Mode != "allow" && a.Mode != "deny") {
		return routeIPACL{}
	}
	var nets []*net.IPNet
	for _, entry := range a.Cidrs {
		if entry == "" {
			continue
		}
		if _, ipnet, err := net.ParseCIDR(entry); err == nil {
			nets = append(nets, ipnet)
			continue
		}
		// Bare IP -> single-host CIDR.
		if ip := net.ParseIP(entry); ip != nil {
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		}
	}
	if len(nets) == 0 {
		return routeIPACL{}
	}
	return routeIPACL{mode: a.Mode, nets: nets}
}

// enabled reports whether this route enforces an IP ACL.
func (a routeIPACL) enabled() bool { return a.mode != "" && len(a.nets) > 0 }

// allows reports whether a client at ip may use the route. It is
// fail-closed: an unparseable/empty client IP is rejected when a mode is
// configured (we cannot prove the client is permitted). For "allow" mode
// the client must be inside one of the nets; for "deny" mode the client
// must be inside NONE of them.
func (a routeIPACL) allows(ip string) bool {
	if !a.enabled() {
		return true
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false // fail closed on an unresolvable client IP
	}
	inList := false
	for _, n := range a.nets {
		if n.Contains(parsed) {
			inList = true
			break
		}
	}
	if a.mode == "deny" {
		return !inList
	}
	// allow mode
	return inList
}
