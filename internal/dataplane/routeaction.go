package dataplane

import (
	"fmt"
	"net"
	"net/http"
	"strings"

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
// mode) means no restriction.
type routeIPACL struct {
	// mode is "allow" or "deny"; empty disables the ACL.
	mode string
	// nets are the parsed CIDR blocks the mode applies to. Parsing at
	// conversion time (rather than per request) keeps request-path work
	// to a set of cheap net.IPNet.Contains checks.
	nets []*net.IPNet
	// denyAll is set when a mode is configured but cannot be enforced
	// (allow-mode with no usable networks, or an unknown mode). The ACL
	// then rejects every client: a broken ACL must fail closed, never
	// silently open the route.
	denyAll bool
}

// parseCIDROrIP parses a CIDR, or a bare IP as a single-host /32 or /128.
// It returns nil when entry is neither.
func parseCIDROrIP(entry string) *net.IPNet {
	if _, ipnet, err := net.ParseCIDR(entry); err == nil {
		return ipnet
	}
	if ip := net.ParseIP(entry); ip != nil {
		bits := 32
		if ip.To4() == nil {
			bits = 128
		}
		return &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)}
	}
	return nil
}

// ParseTrustedProxies parses a list of CIDRs / bare IPs naming the
// reverse proxies whose X-Forwarded-For is believed. Empty entries are
// skipped; any other unparseable entry is an error so a typo cannot
// silently shrink the trusted set.
func ParseTrustedProxies(entries []string) ([]*net.IPNet, error) {
	var nets []*net.IPNet
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		n := parseCIDROrIP(e)
		if n == nil {
			return nil, fmt.Errorf("invalid trusted proxy %q", e)
		}
		nets = append(nets, n)
	}
	return nets, nil
}

// ipACLFromProto converts a pb.RouteIPACL (possibly nil or with an empty
// mode, meaning no ACL) into the local form. Entries that fail to parse
// are dropped, but a configured mode that ends up unenforceable fails
// closed: allow-mode with no usable networks and any unknown mode deny
// every client (the control plane rejects such config at save time, so
// this only triggers on stale or hand-edited data). Deny-mode with no
// usable networks has nothing to deny and is a no-op.
func ipACLFromProto(a *pb.RouteIPACL) routeIPACL {
	if a == nil || a.Mode == "" {
		return routeIPACL{}
	}
	if a.Mode != "allow" && a.Mode != "deny" {
		return routeIPACL{mode: a.Mode, denyAll: true}
	}
	var nets []*net.IPNet
	for _, entry := range a.Cidrs {
		if n := parseCIDROrIP(entry); n != nil {
			nets = append(nets, n)
		}
	}
	if len(nets) == 0 {
		if a.Mode == "allow" {
			return routeIPACL{mode: a.Mode, denyAll: true}
		}
		return routeIPACL{}
	}
	return routeIPACL{mode: a.Mode, nets: nets}
}

// enabled reports whether this route enforces an IP ACL.
func (a routeIPACL) enabled() bool { return a.mode != "" }

// allows reports whether a client at ip may use the route. It is
// fail-closed: an unparseable/empty client IP is rejected when a mode is
// configured (we cannot prove the client is permitted). For "allow" mode
// the client must be inside one of the nets; for "deny" mode the client
// must be inside NONE of them.
func (a routeIPACL) allows(ip string) bool {
	if !a.enabled() {
		return true
	}
	if a.denyAll {
		return false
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

func ipInAny(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// aclClientIP returns the IP used for access control, or "" when it
// cannot be determined (callers fail closed). It starts from the TCP
// peer. X-Forwarded-For is honoured only when that peer is in trusted;
// the chain is then walked from the right and the first hop that is not
// itself a trusted proxy is the client. The left-most entry is never
// used because the client controls it. With no trusted proxies
// configured (the default) the header is ignored entirely.
func aclClientIP(r *http.Request, trusted []*net.IPNet) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i] // drop IPv6 zone
	}
	peer := net.ParseIP(host)
	if peer == nil {
		return ""
	}
	if len(trusted) == 0 || !ipInAny(peer, trusted) {
		return peer.String()
	}
	parts := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		p := strings.TrimSpace(parts[i])
		if p == "" && len(parts) == 1 {
			break // no header at all: the trusted peer is the client
		}
		ip := net.ParseIP(p)
		if ip == nil {
			return "" // malformed chain: fail closed
		}
		if !ipInAny(ip, trusted) {
			return ip.String()
		}
	}
	return peer.String()
}
