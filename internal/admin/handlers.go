package admin

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"math"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Josephfell/Jbalance/internal/controlplane"
)

// StateProvider is implemented by anything that can report current
// backend group state for display, and apply manual per-backend
// weight/drain overrides — satisfied by *controlplane.Server.
type StateProvider interface {
	Snapshot(ctx context.Context) []controlplane.GroupState
	SetOverride(ctx context.Context, group, address string, weight *int32, drained bool) error
	ClearOverride(ctx context.Context, group, address string) error
	SetAlgorithm(ctx context.Context, group string, algorithm controlplane.Algorithm) error
	FleetSnapshot() []controlplane.InstanceState
	Routes() []controlplane.Route
	SetRoutes(routes []controlplane.Route) error
	SetSticky(ctx context.Context, group string, cfg controlplane.StickyConfig) error
	SetRateLimit(ctx context.Context, group string, cfg controlplane.RateLimitConfig) error
	MetricsSnapshot() []controlplane.GroupMetricsSnapshot
	MetricsHistory(n int) []controlplane.HistoryPoint
}

// Server serves the admin web management interface: a password-protected
// dashboard showing live backend group state, with the ability to change
// the admin password from the UI. All state (password hash, session
// secret, audit log) lives in local files — no external database.
type Server struct {
	store   *Store
	state   StateProvider
	audit   *AuditLog
	limiter *loginLimiter
	// secureCookies controls the Secure flag on session cookies. Disable
	// only for plain-HTTP local development; the web UI should otherwise
	// always be served over TLS (see -admin-tls-cert/-admin-tls-key).
	secureCookies bool
	// trustForwardedFor controls whether X-Forwarded-For is used to
	// determine the client IP for rate limiting. Only enable this when the
	// admin server sits behind a trusted reverse proxy that sets this
	// header itself — otherwise a client can bypass rate limiting entirely
	// by setting it directly.
	trustForwardedFor bool

	tmpl *template.Template
}

// NewServer creates an admin web server backed by store, displaying state
// from stateProvider and recording events to auditLog. Set
// trustForwardedFor only when running behind a trusted reverse proxy that
// itself sets X-Forwarded-For.
func NewServer(store *Store, stateProvider StateProvider, auditLog *AuditLog, secureCookies, trustForwardedFor bool) (*Server, error) {
	// dict lets the sidebar partial be invoked with an argument (which nav
	// item is active) despite html/template's block syntax only accepting
	// a single value — {{template "sidebar" (dict "Active" "fleet")}}
	// builds that single value as a map on the fly.
	funcs := template.FuncMap{
		"dict": func(pairs ...any) (map[string]any, error) {
			if len(pairs)%2 != 0 {
				return nil, fmt.Errorf("dict: odd number of arguments")
			}
			m := make(map[string]any, len(pairs)/2)
			for i := 0; i < len(pairs); i += 2 {
				key, ok := pairs[i].(string)
				if !ok {
					return nil, fmt.Errorf("dict: key %v is not a string", pairs[i])
				}
				m[key] = pairs[i+1]
			}
			return m, nil
		},
	}
	tmpl, err := template.New("admin").Funcs(funcs).Parse(templatesSource)
	if err != nil {
		return nil, err
	}

	return &Server{
		store:             store,
		state:             stateProvider,
		audit:             auditLog,
		limiter:           newLoginLimiter(5, 5*time.Minute, 15*time.Minute),
		secureCookies:     secureCookies,
		trustForwardedFor: trustForwardedFor,
		tmpl:              tmpl,
	}, nil
}

// Handler returns the http.Handler serving the admin UI.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", s.handleLoginSubmit)
	mux.HandleFunc("POST /logout", s.requireAuth(s.handleLogout))
	mux.HandleFunc("GET /", s.requireAuth(s.handleDashboard))
	mux.HandleFunc("POST /override", s.requireAuth(s.handleOverrideSubmit))
	mux.HandleFunc("POST /algorithm", s.requireAuth(s.handleAlgorithmSubmit))
	mux.HandleFunc("POST /sticky", s.requireAuth(s.handleStickySubmit))
	mux.HandleFunc("POST /ratelimit", s.requireAuth(s.handleRateLimitSubmit))
	mux.HandleFunc("GET /password", s.requireAuth(s.handlePasswordPage))
	mux.HandleFunc("POST /password", s.requireAuth(s.handlePasswordSubmit))
	mux.HandleFunc("GET /audit", s.requireAuth(s.handleAuditPage))
	mux.HandleFunc("GET /fleet", s.requireAuth(s.handleFleetPage))
	mux.HandleFunc("GET /routes", s.requireAuth(s.handleRoutesPage))
	mux.HandleFunc("POST /routes", s.requireAuth(s.handleRoutesSubmit))
	mux.HandleFunc("GET /metrics.json", s.requireAuth(s.handleMetricsJSON))
	return mux
}

// requireAuth wraps a handler so it redirects to /login when the request
// has no valid session cookie.
func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !validSession(r, s.store.SessionSecret()) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if validSession(r, s.store.SessionSecret()) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, "login", map[string]any{"CSRFToken": s.csrfToken(w, r)})
}

func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)

	if !s.limiter.Allowed(ip) {
		s.audit.Record(AuditLoginRateLimited, ip, "login attempt blocked by rate limiting")
		s.render(w, "login", map[string]any{
			"Error":     "Too many failed attempts. Try again in a few minutes.",
			"CSRFToken": s.csrfToken(w, r),
		})
		return
	}

	if !s.checkCSRF(r) {
		// The submitted token genuinely didn't match — mint a fresh one
		// rather than reusing r's (which is exactly the mismatched/absent
		// one that just failed) so the re-rendered form is submittable.
		s.render(w, "login", map[string]any{"Error": "Session expired, please try again.", "CSRFToken": s.newCSRFToken(w)})
		return
	}

	password := r.FormValue("password")
	if !s.store.VerifyPassword(password) {
		s.limiter.RecordFailure(ip)
		s.audit.Record(AuditLoginFailure, ip, "incorrect password")
		s.render(w, "login", map[string]any{"Error": "Incorrect password.", "CSRFToken": s.csrfToken(w, r)})
		return
	}

	s.limiter.RecordSuccess(ip)
	s.audit.Record(AuditLoginSuccess, ip, "signed in")
	issueSession(w, s.store.SessionSecret(), s.secureCookies)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.audit.Record(AuditLogout, s.clientIP(r), "signed out")
	clearSession(w, s.secureCookies)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	s.render(w, "dashboard", map[string]any{
		"Groups":          s.state.Snapshot(r.Context()),
		"CSRFToken":       s.csrfToken(w, r),
		"ValidAlgorithms": controlplane.ValidAlgorithms,
		"Metrics":         s.state.MetricsSnapshot(),
	})
}

// handleOverrideSubmit handles setting or clearing a manual weight/drain
// override for one backend, then redirects back to the dashboard. Uses a
// single endpoint with an "action" field (set_weight / drain / undrain /
// clear) rather than separate routes per action, since they all operate
// on the same group+address target and share the same auth/CSRF handling.
func (s *Server) handleOverrideSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	group := r.FormValue("group")
	address := r.FormValue("address")
	action := r.FormValue("action")

	if group == "" || address == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	var err error
	switch action {
	case "drain":
		err = s.state.SetOverride(r.Context(), group, address, nil, true)
		if err == nil {
			s.audit.Record(AuditOverrideChanged, s.clientIP(r), "drained backend "+address+" in group "+group)
		}
	case "set_weight":
		weightStr := r.FormValue("weight")
		w64, parseErr := strconv.ParseInt(weightStr, 10, 32)
		if parseErr != nil || w64 < 0 {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		weight := int32(w64)
		err = s.state.SetOverride(r.Context(), group, address, &weight, false)
		if err == nil {
			s.audit.Record(AuditOverrideChanged, s.clientIP(r), "set weight override for "+address+" in group "+group+" to "+weightStr)
		}
	case "clear":
		err = s.state.ClearOverride(r.Context(), group, address)
		if err == nil {
			s.audit.Record(AuditOverrideChanged, s.clientIP(r), "cleared override for "+address+" in group "+group)
		}
	}

	if err != nil {
		// Best-effort UI: log server-side, still redirect back rather than
		// showing a raw error page for what's a minor operational action.
		s.audit.Record(AuditOverrideChanged, s.clientIP(r), "override change failed: "+err.Error())
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleAlgorithmSubmit handles switching a group's load-balancing
// algorithm, then redirects back to the dashboard.
func (s *Server) handleAlgorithmSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	group := r.FormValue("group")
	algorithm := controlplane.Algorithm(r.FormValue("algorithm"))

	if group == "" || !controlplane.IsValidAlgorithm(algorithm) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	if err := s.state.SetAlgorithm(r.Context(), group, algorithm); err != nil {
		s.audit.Record(AuditAlgorithmChanged, s.clientIP(r), "algorithm change failed for group "+group+": "+err.Error())
	} else {
		s.audit.Record(AuditAlgorithmChanged, s.clientIP(r), "changed algorithm for group "+group+" to "+string(algorithm))
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleStickySubmit handles enabling/disabling sticky sessions for a
// group, and updating its cookie name / TTL, then redirects back to the
// dashboard. A single endpoint (rather than separate enable/disable
// routes) since every field belongs to the same group's config and
// shares the same auth/CSRF handling.
//
// "enabled" is a checkbox: HTML omits an unchecked checkbox from the
// submitted form entirely, so its presence (not its value) is what's
// checked — there's no "false" value to read.
func (s *Server) handleStickySubmit(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	group := r.FormValue("group")
	if group == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	cfg := controlplane.StickyConfig{
		Enabled:    r.FormValue("enabled") == "on",
		CookieName: strings.TrimSpace(r.FormValue("cookie_name")),
	}
	if ttlMinutes, err := strconv.Atoi(strings.TrimSpace(r.FormValue("ttl_minutes"))); err == nil && ttlMinutes > 0 {
		cfg.TTL = time.Duration(ttlMinutes) * time.Minute
	}

	if err := s.state.SetSticky(r.Context(), group, cfg); err != nil {
		s.audit.Record(AuditStickyChanged, s.clientIP(r), "sticky session change failed for group "+group+": "+err.Error())
	} else {
		state := "disabled"
		if cfg.Enabled {
			state = "enabled"
		}
		s.audit.Record(AuditStickyChanged, s.clientIP(r), "sticky sessions "+state+" for group "+group)
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleRateLimitSubmit handles enabling/disabling per-client rate
// limiting for a group and setting its rate/burst, then redirects back to
// the dashboard. Same single-endpoint + checkbox-presence conventions as
// handleStickySubmit.
func (s *Server) handleRateLimitSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	group := r.FormValue("group")
	if group == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	cfg := controlplane.RateLimitConfig{
		Enabled: r.FormValue("enabled") == "on",
	}
	if rps, err := strconv.ParseFloat(strings.TrimSpace(r.FormValue("rps")), 64); err == nil && rps > 0 {
		cfg.RPS = rps
	}
	if burst, err := strconv.Atoi(strings.TrimSpace(r.FormValue("burst"))); err == nil && burst > 0 {
		cfg.Burst = burst
	}

	if err := s.state.SetRateLimit(r.Context(), group, cfg); err != nil {
		s.audit.Record(AuditRateLimitChanged, s.clientIP(r), "rate-limit change failed for group "+group+": "+err.Error())
	} else {
		state := "disabled"
		if cfg.Enabled {
			state = "enabled"
		}
		s.audit.Record(AuditRateLimitChanged, s.clientIP(r), "rate limiting "+state+" for group "+group)
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleAuditPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, "audit", map[string]any{"Entries": s.audit.Recent(200)})
}

// fleetRow is the display-ready form of controlplane.InstanceState — the
// template package has no registered funcs for formatting durations, so
// that's done here instead of in the template itself.
type fleetRow struct {
	InstanceID       string
	Group            string
	Connected        bool
	ConnectedFor     string
	LastHealthReport string
	ReportedBackends int
	HasHealthReport  bool
}

// routeRow is the display/edit form of controlplane.Route, with Methods
// flattened to a comma-separated string for a single text input rather
// than a multi-select — L7 routing methods lists are short (GET, POST,
// etc), so a plain "GET, POST" text field is simpler than any JS-free
// multi-select control would be.
type routeRow struct {
	Order       int
	Host        string
	PathPrefix  string
	Methods     string
	TargetGroup string
	Split       string
	Name        string
	StripPrefix string
	ReqHeaders  string
	Auth        string
	Match       string
	Redirect    string
	IPACL       string
}

func routesToRows(routes []controlplane.Route) []routeRow {
	rows := make([]routeRow, len(routes))
	for i, r := range routes {
		strip, reqHdrs := formatRewrite(r.Rewrite)
		rows[i] = routeRow{
			Order:       i,
			Host:        r.Host,
			PathPrefix:  r.PathPrefix,
			Methods:     strings.Join(r.Methods, ", "),
			TargetGroup: r.TargetGroup,
			Split:       formatSplit(r.Split),
			Name:        r.Name,
			StripPrefix: strip,
			ReqHeaders:  reqHdrs,
			Auth:        formatAuth(r.Auth),
			Match:       formatMatch(r.HeaderMatches, r.QueryMatches),
			Redirect:    formatRedirect(r.Redirect),
			IPACL:       formatIPACL(r.IPACL),
		}
	}
	return rows
}

func (s *Server) handleRoutesPage(w http.ResponseWriter, r *http.Request) {
	groups := s.state.Snapshot(r.Context())
	groupNames := make([]string, len(groups))
	for i, g := range groups {
		groupNames[i] = g.Group
	}
	routes := s.state.Routes()

	groupsJSON, err := json.Marshal(groupNames)
	if err != nil {
		groupsJSON = []byte("[]") // groupNames is always a []string of plain names — marshal cannot realistically fail
	}

	s.render(w, "routes", map[string]any{
		"Rows": routesToRows(routes),
		// Groups is used by the Go template to render each row's <select>
		// server-side; GroupsJSON feeds the same option list to the
		// client-side "+ Add rule" script, which builds new rows without
		// a round trip. template.JS marks it as already-safe JS so
		// html/template doesn't further HTML-escape valid JSON syntax
		// (e.g. escaping quotes) inside the inline <script> block.
		"Groups":     groupNames,
		"GroupsJSON": template.JS(groupsJSON), //nolint:gosec // groupNames originates from Snapshot()'s own group names, not user input
		"CSRFToken":  s.csrfToken(w, r),
		"NextOrder":  len(routes),
	})
}

// handleRoutesSubmit rebuilds the entire route table from the submitted
// form and saves it in one call — routing order is part of a rule's
// meaning (first match wins), so the table is edited as a whole ordered
// list rather than through individual add/remove endpoints that could
// leave order ambiguous between concurrent edits.
//
// Every row's fields are submitted as same-named, same-length arrays
// (r.Form["host"][i] belongs to the same row as r.Form["order"][i], etc)
// — relying on Go's http.Request preserving multi-value form fields in
// the order the browser sent them, which for a plain sequentially
// rendered form matches row order. A "action" value of "delete" (rather
// than a checkbox, which would omit unchecked boxes and break positional
// alignment between the arrays) removes that row instead of keeping it.
func (s *Server) handleRoutesSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Redirect(w, r, "/routes", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/routes", http.StatusSeeOther)
		return
	}

	orders := r.Form["order"]
	hosts := r.Form["host"]
	pathPrefixes := r.Form["path_prefix"]
	methodsList := r.Form["methods"]
	targetGroups := r.Form["target_group"]
	names := r.Form["name"]
	actions := r.Form["action"]
	splits := r.Form["split"]
	stripPrefixes := r.Form["strip_prefix"]
	reqHeaders := r.Form["req_headers"]
	auths := r.Form["auth"]
	matches := r.Form["match"]
	redirects := r.Form["redirect"]
	ipACLs := r.Form["ip_acl"]

	n := len(hosts)
	type indexed struct {
		order int
		route controlplane.Route
	}
	kept := make([]indexed, 0, n)
	for i := 0; i < n; i++ {
		if i < len(actions) && actions[i] == "delete" {
			continue
		}
		targetGroup := valueAt(targetGroups, i)
		if targetGroup == "" {
			continue // a row with no target group is meaningless — silently dropped rather than saved as broken config
		}
		order, _ := strconv.Atoi(valueAt(orders, i))
		headerMatches, queryMatches := parseMatch(valueAt(matches, i))
		kept = append(kept, indexed{
			order: order,
			route: controlplane.Route{
				Host:          valueAt(hosts, i),
				PathPrefix:    valueAt(pathPrefixes, i),
				Methods:       splitMethods(valueAt(methodsList, i)),
				TargetGroup:   targetGroup,
				Split:         parseSplit(valueAt(splits, i)),
				Name:          valueAt(names, i),
				Rewrite:       parseRewrite(valueAt(stripPrefixes, i), valueAt(reqHeaders, i)),
				Auth:          parseAuth(valueAt(auths, i)),
				HeaderMatches: headerMatches,
				QueryMatches:  queryMatches,
				Redirect:      parseRedirect(valueAt(redirects, i)),
				IPACL:         parseIPACL(valueAt(ipACLs, i)),
			},
		})
	}
	sort.SliceStable(kept, func(a, b int) bool { return kept[a].order < kept[b].order })

	routes := make([]controlplane.Route, len(kept))
	for i, k := range kept {
		routes[i] = k.route
	}

	if err := s.state.SetRoutes(routes); err != nil {
		s.audit.Record(AuditRoutesChanged, s.clientIP(r), "route table update failed: "+err.Error())
		if errors.Is(err, controlplane.ErrInvalidRoute) {
			http.Error(w, "route table not saved: "+err.Error(), http.StatusBadRequest)
			return
		}
	} else {
		s.audit.Record(AuditRoutesChanged, s.clientIP(r), fmt.Sprintf("route table updated (%d rule(s))", len(routes)))
	}

	http.Redirect(w, r, "/routes", http.StatusSeeOther)
}

// valueAt returns s[i] if i is in range, or "" otherwise — form field
// arrays can end up shorter than expected if a browser ever omits a
// disabled/malformed field, and a missing value should be treated as
// empty rather than panicking the request.
func valueAt(s []string, i int) string {
	if i < 0 || i >= len(s) {
		return ""
	}
	return strings.TrimSpace(s[i])
}

// splitMethods parses a comma-separated methods field into a clean list,
// dropping empty entries from stray commas/whitespace. Returns nil (not
// an empty non-nil slice) for an empty input, matching Route.Methods'
// "empty means any method" contract.
func splitMethods(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.ToUpper(strings.TrimSpace(p))
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// parseSplit parses a canary/traffic-split field of the form
// "group:weight, group:weight" (e.g. "web-stable:90, web-canary:10") into
// RouteTargets. A bare "group" with no ":weight" defaults to weight 1.
// Returns nil for empty input, so a route with no split falls back to its
// single TargetGroup. Entries with an empty group or an unparseable /
// non-positive weight are dropped rather than saved as broken config.
func parseSplit(s string) []controlplane.RouteTarget {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var out []controlplane.RouteTarget
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		group := part
		weight := int32(1)
		if i := strings.LastIndex(part, ":"); i >= 0 {
			group = strings.TrimSpace(part[:i])
			if w, err := strconv.Atoi(strings.TrimSpace(part[i+1:])); err == nil && w > 0 {
				if w > math.MaxInt32 {
					w = math.MaxInt32
				}
				weight = int32(w) //nolint:gosec // G109: clamped to MaxInt32 immediately above
			} else {
				continue // malformed weight — drop the entry
			}
		}
		if group == "" {
			continue
		}
		out = append(out, controlplane.RouteTarget{Group: group, Weight: weight})
	}
	return out
}

// formatSplit renders RouteTargets back into the "group:weight, ..." form
// the routes editor's split field uses, so a saved split round-trips in
// the UI.
func formatSplit(targets []controlplane.RouteTarget) string {
	if len(targets) == 0 {
		return ""
	}
	parts := make([]string, 0, len(targets))
	for _, t := range targets {
		w := t.Weight
		if w <= 0 {
			w = 1
		}
		parts = append(parts, t.Group+":"+strconv.Itoa(int(w)))
	}
	return strings.Join(parts, ", ")
}

// parseRewrite builds a RouteRewrite from the two admin-form fields:
// stripPrefix (a literal path prefix to strip before proxying) and
// reqHeaders (one "Name: value" per line to SET, or "-Name" on its own
// line to REMOVE). Returns nil when both are empty, so a rule with no
// rewrite stays nil rather than an empty struct.
func parseRewrite(stripPrefix, reqHeaders string) *controlplane.RouteRewrite {
	stripPrefix = strings.TrimSpace(stripPrefix)
	set := map[string]string{}
	var remove []string
	for _, line := range strings.Split(reqHeaders, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "-") {
			if name := strings.TrimSpace(line[1:]); name != "" {
				remove = append(remove, name)
			}
			continue
		}
		if i := strings.Index(line, ":"); i > 0 {
			name := strings.TrimSpace(line[:i])
			val := strings.TrimSpace(line[i+1:])
			if name != "" {
				set[name] = val
			}
		}
	}
	if stripPrefix == "" && len(set) == 0 && len(remove) == 0 {
		return nil
	}
	rw := &controlplane.RouteRewrite{StripPathPrefix: stripPrefix}
	if len(set) > 0 {
		rw.SetRequestHeaders = set
	}
	if len(remove) > 0 {
		rw.RemoveRequestHeaders = remove
	}
	return rw
}

// formatRewrite renders a RouteRewrite back into the two editor fields
// (strip-prefix string, req-headers text) so a saved rewrite round-trips.
func formatRewrite(rw *controlplane.RouteRewrite) (stripPrefix, reqHeaders string) {
	if rw == nil {
		return "", ""
	}
	var lines []string
	// Stable order for round-trip: sort set-header names.
	names := make([]string, 0, len(rw.SetRequestHeaders))
	for name := range rw.SetRequestHeaders {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		lines = append(lines, name+": "+rw.SetRequestHeaders[name])
	}
	for _, name := range rw.RemoveRequestHeaders {
		lines = append(lines, "-"+name)
	}
	return rw.StripPathPrefix, strings.Join(lines, "\n")
}

// parseAuth parses the routes editor's compact auth field into a
// RouteAuth. Syntax:
//
//	(empty)                       -> open route (nil)
//	apikey:KEY1,KEY2              -> API key in X-API-Key header
//	jwt:hmac:SECRET               -> JWT validated with an HMAC secret
//	jwt:hmac:SECRET:ISS:AUD       -> ... also requiring issuer/audience
//
// Anything unrecognised yields nil (open) rather than a broken policy.
func parseAuth(s string) *controlplane.RouteAuth {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if rest, ok := strings.CutPrefix(s, "apikey:"); ok {
		var keys []string
		for _, k := range strings.Split(rest, ",") {
			if k = strings.TrimSpace(k); k != "" {
				keys = append(keys, k)
			}
		}
		if len(keys) == 0 {
			return nil
		}
		return &controlplane.RouteAuth{Mode: "api_key", APIKeys: keys}
	}
	if rest, ok := strings.CutPrefix(s, "jwt:hmac:"); ok {
		parts := strings.Split(rest, ":")
		if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
			return nil
		}
		a := &controlplane.RouteAuth{Mode: "jwt", HMACSecret: strings.TrimSpace(parts[0])}
		if len(parts) >= 2 {
			a.ExpectedIssuer = strings.TrimSpace(parts[1])
		}
		if len(parts) >= 3 {
			a.ExpectedAudience = strings.TrimSpace(parts[2])
		}
		return a
	}
	return nil
}

// formatAuth renders a RouteAuth back into the compact editor field so a
// saved policy round-trips. RSA-key JWT policies (set out-of-band) render
// as a read-only marker since a PEM doesn't fit the one-line field.
func formatAuth(a *controlplane.RouteAuth) string {
	if a == nil || a.Mode == "" || a.Mode == "none" {
		return ""
	}
	switch a.Mode {
	case "api_key":
		return "apikey:" + strings.Join(a.APIKeys, ",")
	case "jwt":
		if a.RSAPublicKeyPEM != "" {
			return "jwt:rsa(configured)"
		}
		out := "jwt:hmac:" + a.HMACSecret
		if a.ExpectedIssuer != "" || a.ExpectedAudience != "" {
			out += ":" + a.ExpectedIssuer + ":" + a.ExpectedAudience
		}
		return out
	default:
		return ""
	}
}

// parseMatch parses the routes editor's header/query match field into
// controlplane HeaderMatch/QueryMatch conditions. One condition per line:
//
//	header:Name: value    -> request header Name must equal value
//	header:Name           -> request header Name must be present (any value)
//	query:name=value      -> query parameter name must equal value
//	query:name            -> query parameter name must be present
//
// A bare "Name: value" / "Name" line (no prefix) is treated as a header
// condition, since header matching is the more common case. Blank lines
// and unparseable lines are skipped. Returns (nil, nil) for empty input.
func parseMatch(s string) ([]controlplane.HeaderMatch, []controlplane.QueryMatch) {
	var headers []controlplane.HeaderMatch
	var queries []controlplane.QueryMatch
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "query:"); ok {
			name, val := splitNameValue(rest, "=")
			if name != "" {
				queries = append(queries, controlplane.QueryMatch{Name: name, Value: val})
			}
			continue
		}
		rest := line
		if r, ok := strings.CutPrefix(line, "header:"); ok {
			rest = r
		}
		name, val := splitNameValue(rest, ":")
		if name != "" {
			headers = append(headers, controlplane.HeaderMatch{Name: name, Value: val})
		}
	}
	return headers, queries
}

// splitNameValue splits "name<sep>value" into a trimmed name and value.
// When sep is absent, the whole string is the name and the value is empty
// (a presence-only condition).
func splitNameValue(s, sep string) (name, value string) {
	if i := strings.Index(s, sep); i >= 0 {
		return strings.TrimSpace(s[:i]), strings.TrimSpace(s[i+len(sep):])
	}
	return strings.TrimSpace(s), ""
}

// formatMatch renders HeaderMatch/QueryMatch conditions back into the
// editor field (one "header:Name: value" or "query:name=value" per line)
// so a saved match round-trips. Presence-only conditions omit the value
// and its separator.
func formatMatch(headers []controlplane.HeaderMatch, queries []controlplane.QueryMatch) string {
	var lines []string
	for _, h := range headers {
		if h.Value == "" {
			lines = append(lines, "header:"+h.Name)
		} else {
			lines = append(lines, "header:"+h.Name+": "+h.Value)
		}
	}
	for _, q := range queries {
		if q.Value == "" {
			lines = append(lines, "query:"+q.Name)
		} else {
			lines = append(lines, "query:"+q.Name+"="+q.Value)
		}
	}
	return strings.Join(lines, "\n")
}

// parseRedirect parses the routes editor's redirect field into a
// RouteRedirect. The field is "location" or "location status" (e.g.
// "/new" or "https://example.com 301"). An empty field means no
// redirect (nil). An unparseable status is left 0 (the data plane
// defaults it to 302).
func parseRedirect(s string) *controlplane.RouteRedirect {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	fields := strings.Fields(s)
	loc := fields[0]
	if loc == "" {
		return nil
	}
	rd := &controlplane.RouteRedirect{Location: loc}
	if len(fields) > 1 {
		if code, err := strconv.Atoi(fields[1]); err == nil {
			rd.StatusCode = int32(code)
		}
	}
	return rd
}

// formatRedirect renders a RouteRedirect back into the editor field
// ("location" or "location status"), so a saved redirect round-trips.
func formatRedirect(rd *controlplane.RouteRedirect) string {
	if rd == nil || rd.Location == "" {
		return ""
	}
	if rd.StatusCode == 0 {
		return rd.Location
	}
	return rd.Location + " " + strconv.Itoa(int(rd.StatusCode))
}

// parseIPACL parses the routes editor's IP-ACL field into a RouteIPACL.
// The field's first token is the mode ("allow" or "deny") and the rest
// are CIDRs / bare IPs, whitespace- or comma-separated, e.g.
// "allow 10.0.0.0/8 192.168.1.5". An empty field means no ACL (nil). Any
// other field is returned as written (bad mode, no CIDRs, bad entries
// included) so route validation rejects it instead of it being silently
// dropped, which would leave the route open.
func parseIPACL(s string) *controlplane.RouteIPACL {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	// Normalise commas to spaces so both separators work.
	fields := strings.Fields(strings.ReplaceAll(s, ",", " "))
	if len(fields) == 0 {
		return nil
	}
	return &controlplane.RouteIPACL{Mode: strings.ToLower(fields[0]), CIDRs: fields[1:]}
}

// formatIPACL renders a RouteIPACL back into the editor field
// ("mode cidr cidr ..."), so a saved ACL round-trips.
func formatIPACL(a *controlplane.RouteIPACL) string {
	if a == nil || a.Mode == "" || len(a.CIDRs) == 0 {
		return ""
	}
	return a.Mode + " " + strings.Join(a.CIDRs, " ")
}

// metricsChartPoint is the small JSON shape the dashboard's chart JS
// consumes — deliberately minimal (just what's plotted) rather than
// serialising controlplane.HistoryPoint directly, so the wire format
// isn't coupled to that struct's field set.
type metricsChartPoint struct {
	T      int64   `json:"t"` // unix millis, for JS Date construction
	Req    int64   `json:"req"`
	Err    int64   `json:"err"`
	Active int64   `json:"active"`
	AvgMs  float64 `json:"avgMs"`
}

// handleMetricsJSON serves recent aggregated fleet-wide traffic history
// as JSON, polled by the dashboard's chart JS. A dedicated JSON endpoint
// rather than embedding the data in the server-rendered dashboard HTML —
// the chart re-fetches this on its own faster interval than the whole
// dashboard's auto-refresh, since traffic changes meaningfully faster
// than backend health/weight typically does.
func (s *Server) handleMetricsJSON(w http.ResponseWriter, r *http.Request) {
	history := s.state.MetricsHistory(120) // 120 points at 5s buckets = last 10 minutes
	points := make([]metricsChartPoint, len(history))
	for i, p := range history {
		points[i] = metricsChartPoint{
			T:      p.Time.UnixMilli(),
			Req:    p.RequestsDelta,
			Err:    p.Errors5xxDelta,
			Active: p.ActiveConns,
			AvgMs:  p.AvgDurationMs,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(points); err != nil {
		http.Error(w, "failed to encode metrics", http.StatusInternalServerError)
	}
}

func (s *Server) handleFleetPage(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	instances := s.state.FleetSnapshot()
	rows := make([]fleetRow, 0, len(instances))
	for _, inst := range instances {
		row := fleetRow{
			InstanceID:       inst.InstanceID,
			Group:            inst.Group,
			Connected:        inst.Connected,
			ReportedBackends: inst.ReportedBackends,
		}
		if inst.Connected {
			row.ConnectedFor = formatDuration(now.Sub(inst.ConnectedSince)) + " ago"
		} else {
			row.ConnectedFor = "disconnected " + formatDuration(now.Sub(inst.ConnectedSince)) + " ago"
		}
		if !inst.LastHealthReport.IsZero() {
			row.HasHealthReport = true
			row.LastHealthReport = formatDuration(now.Sub(inst.LastHealthReport)) + " ago"
		}
		rows = append(rows, row)
	}
	s.render(w, "fleet", map[string]any{"Instances": rows})
}

// formatDuration renders d as a short, human-scale duration ("4s", "12m",
// "3h", "2d") — coarser than time.Duration.String() on purpose, since the
// Fleet view cares about "roughly how long", not precise sub-second
// values.
func formatDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return strconv.Itoa(int(d.Seconds())) + "s"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + "m"
	case d < 24*time.Hour:
		return strconv.Itoa(int(d.Hours())) + "h"
	default:
		return strconv.Itoa(int(d.Hours()/24)) + "d"
	}
}

func (s *Server) handlePasswordPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, "password", map[string]any{"CSRFToken": s.csrfToken(w, r)})
}

func (s *Server) handlePasswordSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		// As in handleLoginSubmit: the existing token just failed
		// validation, so mint a fresh one rather than reusing it.
		s.render(w, "password", map[string]any{"Error": "Session expired, please try again.", "CSRFToken": s.newCSRFToken(w)})
		return
	}

	current := r.FormValue("current_password")
	newPassword := r.FormValue("new_password")
	confirm := r.FormValue("confirm_password")

	if !s.store.VerifyPassword(current) {
		s.render(w, "password", map[string]any{"Error": "Current password is incorrect.", "CSRFToken": s.csrfToken(w, r)})
		return
	}
	if len(newPassword) < 12 {
		s.render(w, "password", map[string]any{"Error": "New password must be at least 12 characters.", "CSRFToken": s.csrfToken(w, r)})
		return
	}
	if newPassword != confirm {
		s.render(w, "password", map[string]any{"Error": "New password and confirmation do not match.", "CSRFToken": s.csrfToken(w, r)})
		return
	}

	if err := s.store.SetPassword(newPassword); err != nil {
		s.render(w, "password", map[string]any{"Error": "Failed to save new password. Check container logs.", "CSRFToken": s.csrfToken(w, r)})
		return
	}

	s.audit.Record(AuditPasswordChanged, s.clientIP(r), "password changed via web UI")

	// Changing the password rotates the session secret (see Store.SetPassword),
	// which invalidates every existing session including this one — issue a
	// fresh session so the user isn't immediately logged out.
	clearSession(w, s.secureCookies)
	issueSession(w, s.store.SessionSecret(), s.secureCookies)
	s.render(w, "password", map[string]any{"Success": true, "CSRFToken": s.newCSRFToken(w)})
}

func (s *Server) render(w http.ResponseWriter, name string, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, "internal error rendering page", http.StatusInternalServerError)
	}
}

// ── CSRF ────────────────────────────────────────────────────────────────
//
// A simple double-submit-cookie CSRF scheme: a random token is set as a
// cookie and also embedded in the form; on submit we check they match.
// No server-side token store needed (consistent with "no separate
// database, all local").

const csrfCookieName = "lb_admin_csrf"

// csrfToken returns the CSRF token to embed in a rendered form, reusing
// the token from an existing valid cookie on r if one is present, rather
// than always minting a fresh one.
//
// This matters because every GET page handler renders a form and used to
// call a "always mint a new cookie" version of this unconditionally: any
// other request sharing the same cookie jar — a favicon fetch, a browser
// prefetch, a second tab open to the same page, anything hitting a
// requireAuth-protected route while unauthenticated (which redirects to
// GET /login, re-rendering the exact page that mints a token) — would
// silently overwrite the cookie the visible page's form still
// references, since cookies are scoped to the browser's cookie jar for
// the domain, not to one particular page load. The user would then see
// "Session expired" on a form they never actually left. Reusing a
// still-valid token when one exists closes that race without weakening
// anything: a token is still rotated on every fresh (no-cookie) page
// load and expires after 10 minutes either way.
func (s *Server) csrfToken(w http.ResponseWriter, r *http.Request) string {
	if cookie, err := r.Cookie(csrfCookieName); err == nil && cookie.Value != "" {
		return cookie.Value
	}
	return s.newCSRFToken(w)
}

// newCSRFToken unconditionally mints and sets a fresh CSRF cookie.
// Exported behavior lives in csrfToken above; call this directly only
// when a genuinely new token is required (e.g. after CSRF validation
// itself failed and the existing token must be considered burned).
func (s *Server) newCSRFToken(w http.ResponseWriter) string {
	buf := make([]byte, 24)
	_, _ = rand.Read(buf) // crypto/rand.Read only errors if the OS RNG is broken; nothing sensible to do but proceed
	token := base64.RawURLEncoding.EncodeToString(buf)

	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secureCookies,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int((10 * time.Minute).Seconds()),
	})
	return token
}

func (s *Server) checkCSRF(r *http.Request) bool {
	cookie, err := r.Cookie(csrfCookieName)
	if err != nil || cookie.Value == "" {
		return false
	}
	formToken := r.FormValue("csrf_token")
	return formToken != "" && formToken == cookie.Value
}

// clientIP extracts the request's originating IP for rate-limiting
// purposes. Only trusts X-Forwarded-For when s.trustForwardedFor is set
// (i.e. a trusted reverse proxy sits in front of this server) — otherwise
// a client could bypass rate limiting by setting the header itself.
func (s *Server) clientIP(r *http.Request) string {
	if s.trustForwardedFor {
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			if ip := strings.TrimSpace(strings.Split(fwd, ",")[0]); ip != "" {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
