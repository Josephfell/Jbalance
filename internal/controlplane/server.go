// Package controlplane implements the gRPC ControlPlane service. It polls a
// pool.Provider on an interval, and whenever a group's backend set changes,
// pushes the new set to every data plane instance currently streaming for
// that group. This is the xDS pattern: data planes connect once and receive
// updates pushed to them, rather than polling the control plane themselves.
package controlplane

import (
	"context"
	"log/slog"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/Josephfell/Jbalance/internal/pool"
	pb "github.com/Josephfell/Jbalance/proto"
)

// backendHealthKey identifies one backend address as reported by one
// specific data plane instance — health is tracked per-reporter because
// different data plane instances could theoretically disagree (e.g. one
// has a network path to a backend that another doesn't), and losing a
// report from one instance shouldn't silently erase another's.
type backendHealthKey struct {
	group      string
	instanceID string
	address    string
}

// healthEntry is one reported health status with the time it was received,
// so stale reports from a disconnected/dead data plane can be aged out.
type healthEntry struct {
	healthy    bool
	reportedAt time.Time
}

// metricsKey identifies one group's traffic summary as reported by one
// specific data plane instance — kept per-reporter (like backendHealthKey)
// since a single group can be served by multiple data plane instances,
// each with its own independent traffic.
type metricsKey struct {
	instanceID string
	group      string
}

// metricsEntry is one reported traffic summary with the time it was
// received, so a stale report from a disconnected/dead data plane doesn't
// linger forever in aggregated totals.
type metricsEntry struct {
	requestsTotal  int64
	errors5xxTotal int64
	activeConns    int64
	avgDurationMs  float64
	reportedAt     time.Time
}

// instanceKey identifies one currently-or-recently-connected data plane
// instance. Keyed by instanceID alone (not also group) since an
// instance ID is expected to be unique per data plane process — if two
// concurrently-connected streams ever reported the same instanceID for
// different groups, the most recent StreamBackends call wins the fleet
// entry, which is an acceptable edge case for a display-only feature.
type instanceKey string

// instanceState tracks one data plane instance for the admin UI's Fleet
// view, independent of the per-backend health map: it answers "which data
// planes are out there and are they currently connected", not "what do
// they think about any given backend".
type instanceState struct {
	group       string
	connectedAt time.Time
	connected   bool // false once the StreamBackends call for this instance returns
	// lastHealthReportAt and reportedBackends come from ReportHealth calls
	// naming this instanceID — zero until the first report arrives, which
	// can lag connectedAt by up to one health-report interval.
	lastHealthReportAt time.Time
	reportedBackends   int
}

// Server implements pb.ControlPlaneServer.
type Server struct {
	pb.UnimplementedControlPlaneServer

	provider   pool.Provider
	overrides  *OverrideStore
	algorithms *AlgorithmStore
	routes     *RouteStore
	sticky     *StickyStore
	rateLimits *RateLimitStore

	// redirectHosts, when non-empty, restricts absolute redirect targets
	// to these hostnames (see ValidateRoute).
	redirectHosts []string

	mu   sync.Mutex
	subs map[string]map[chan *pb.BackendSet]struct{} // group -> set of subscriber channels
	last map[string]*pb.BackendSet                   // group -> last known backend set (for version tracking + late joiners)

	healthMu sync.RWMutex
	health   map[backendHealthKey]healthEntry

	metricsMu sync.RWMutex
	metrics   map[metricsKey]metricsEntry

	instancesMu sync.RWMutex
	instances   map[instanceKey]*instanceState

	history *metricsHistory

	// routeSubsMu/routeSubs/lastRoutes mirror mu/subs/last above but for
	// the global route table (StreamRoutes) rather than a per-group
	// backend set — kept as separate fields/lock since the route table
	// isn't scoped by group and has its own independent subscriber set.
	routeSubsMu sync.Mutex
	routeSubs   map[chan *pb.RouteTable]struct{}
	lastRoutes  *pb.RouteTable
}

// NewServer creates a control plane server backed by the given provider.
// overrides, algorithms, routes, sticky, and rateLimits may be nil, in
// which case manual weight/drain overrides are disabled, every group uses
// AlgorithmRoundRobin, no L7 routes are configured, and sticky sessions
// and rate limiting are disabled everywhere (empty in-memory stores are
// used instead so callers don't need nil checks everywhere).
func NewServer(provider pool.Provider, overrides *OverrideStore, algorithms *AlgorithmStore, routes *RouteStore, sticky *StickyStore, rateLimits *RateLimitStore) *Server {
	if overrides == nil {
		overrides = NewOverrideStore("")
	}
	if algorithms == nil {
		algorithms = NewAlgorithmStore("")
	}
	if routes == nil {
		routes = NewRouteStore("")
	}
	if sticky == nil {
		sticky = NewStickyStore("")
	}
	if rateLimits == nil {
		rateLimits = NewRateLimitStore("")
	}
	return &Server{
		provider:   provider,
		overrides:  overrides,
		algorithms: algorithms,
		routes:     routes,
		sticky:     sticky,
		rateLimits: rateLimits,
		subs:       make(map[string]map[chan *pb.BackendSet]struct{}),
		last:       make(map[string]*pb.BackendSet),
		health:     make(map[backendHealthKey]healthEntry),
		metrics:    make(map[metricsKey]metricsEntry),
		history:    newMetricsHistory(),
		instances:  make(map[instanceKey]*instanceState),
		routeSubs:  make(map[chan *pb.RouteTable]struct{}),
	}
}

// Run starts the reconciliation loop. It polls the provider every interval
// and pushes updates to subscribers whenever a group's backend set differs
// from the last one it sent. Blocks until ctx is cancelled.
func (s *Server) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Reconcile once immediately so subscribers connecting right at startup
	// don't have to wait a full interval for their first backend set.
	s.reconcile(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.reconcile(ctx)
		}
	}
}

func (s *Server) reconcile(ctx context.Context) {
	groups, err := s.provider.Groups(ctx)
	if err != nil {
		slog.Error("failed to list groups", "component", "controlplane", "error", err)
		return
	}

	for _, group := range groups {
		s.reconcileGroup(ctx, group)
	}
}

func (s *Server) reconcileGroup(ctx context.Context, group string) {
	snap, err := s.provider.Snapshot(ctx, group)
	if err != nil {
		slog.Error("failed to snapshot group", "component", "controlplane", "group", group, "error", err)
		return
	}
	s.publishIfChanged(group, snap)
}

// SetOverride sets (or updates) a manual weight/drain override for one
// backend address in group and immediately re-publishes that group so the
// change takes effect right away, rather than waiting for the next
// scheduled reconcile tick or a provider-side change to trigger it.
func (s *Server) SetOverride(ctx context.Context, group, address string, weight *int32, drained bool) error {
	if err := s.overrides.Set(group, address, weight, drained); err != nil {
		return err
	}
	s.forceRepublish(ctx, group)
	return nil
}

// ClearOverride removes a manual override for one backend address in
// group and immediately re-publishes that group.
func (s *Server) ClearOverride(ctx context.Context, group, address string) error {
	if err := s.overrides.Clear(group, address); err != nil {
		return err
	}
	s.forceRepublish(ctx, group)
	return nil
}

// SetAlgorithm sets the load-balancing algorithm for group and immediately
// re-publishes so connected data planes switch over right away.
func (s *Server) SetAlgorithm(ctx context.Context, group string, algorithm Algorithm) error {
	if err := s.algorithms.Set(group, algorithm); err != nil {
		return err
	}
	s.forceRepublish(ctx, group)
	return nil
}

// SetSticky sets group's sticky-session configuration and immediately
// re-publishes so connected data planes pick it up right away.
func (s *Server) SetSticky(ctx context.Context, group string, cfg StickyConfig) error {
	if err := s.sticky.Set(group, cfg); err != nil {
		return err
	}
	s.forceRepublish(ctx, group)
	return nil
}

// Sticky returns group's current sticky-session configuration.
func (s *Server) Sticky(group string) StickyConfig {
	return s.sticky.Get(group)
}

// SetRateLimit sets group's per-client rate-limit configuration and
// immediately re-publishes so connected data planes enforce it right away.
func (s *Server) SetRateLimit(ctx context.Context, group string, cfg RateLimitConfig) error {
	if err := s.rateLimits.Set(group, cfg); err != nil {
		return err
	}
	s.forceRepublish(ctx, group)
	return nil
}

// RateLimit returns group's current rate-limit configuration.
func (s *Server) RateLimit(group string) RateLimitConfig {
	return s.rateLimits.Get(group)
}

// SetRedirectAllowedHosts restricts absolute redirect targets in the route
// table to the given hostnames. Empty (the default) allows any host. Call
// before serving.
func (s *Server) SetRedirectAllowedHosts(hosts []string) { s.redirectHosts = hosts }

// SetRoutes replaces the entire L7 route table and immediately pushes it
// to every data plane instance currently subscribed via StreamRoutes.
func (s *Server) SetRoutes(routes []Route) error {
	if err := ValidateRoutes(routes, s.redirectHosts); err != nil {
		return err
	}
	if err := s.routes.Set(routes); err != nil {
		return err
	}
	s.publishRoutes()
	return nil
}

// Routes returns the current L7 route table, in evaluation order.
func (s *Server) Routes() []Route {
	return s.routes.Routes()
}

// publishRoutes converts the current route table to wire format and
// sends it to every StreamRoutes subscriber. Always sends (no
// equality/no-op check like publishIfChanged) — SetRoutes only calls this
// after a real change, and the version bump inside RouteStore.Set is
// itself proof of that, so there's no separate "did anything actually
// change" comparison to make here.
func (s *Server) publishRoutes() {
	table := &pb.RouteTable{
		Routes:  make([]*pb.Route, 0, len(s.routes.Routes())),
		Version: s.routes.Version(),
	}
	for _, r := range s.routes.Routes() {
		var split []*pb.RouteTarget
		for _, tgt := range r.Split {
			if tgt.Group == "" {
				continue
			}
			split = append(split, &pb.RouteTarget{Group: tgt.Group, Weight: tgt.Weight})
		}
		var rewrite *pb.RouteRewrite
		if r.Rewrite != nil {
			rewrite = &pb.RouteRewrite{
				SetRequestHeaders:     r.Rewrite.SetRequestHeaders,
				RemoveRequestHeaders:  r.Rewrite.RemoveRequestHeaders,
				SetResponseHeaders:    r.Rewrite.SetResponseHeaders,
				RemoveResponseHeaders: r.Rewrite.RemoveResponseHeaders,
				StripPathPrefix:       r.Rewrite.StripPathPrefix,
				AddPathPrefix:         r.Rewrite.AddPathPrefix,
			}
		}
		var auth *pb.RouteAuth
		if r.Auth != nil && r.Auth.Mode != "" && r.Auth.Mode != "none" {
			auth = &pb.RouteAuth{
				Mode:             r.Auth.Mode,
				ApiKeys:          r.Auth.APIKeys,
				ApiKeyHeader:     r.Auth.APIKeyHeader,
				HmacSecret:       r.Auth.HMACSecret,
				RsaPublicKeyPem:  r.Auth.RSAPublicKeyPEM,
				ExpectedIssuer:   r.Auth.ExpectedIssuer,
				ExpectedAudience: r.Auth.ExpectedAudience,
			}
		}
		var headerMatches []*pb.HeaderMatch
		for _, hm := range r.HeaderMatches {
			if hm.Name == "" {
				continue
			}
			headerMatches = append(headerMatches, &pb.HeaderMatch{Name: hm.Name, Value: hm.Value})
		}
		var queryMatches []*pb.QueryMatch
		for _, qm := range r.QueryMatches {
			if qm.Name == "" {
				continue
			}
			queryMatches = append(queryMatches, &pb.QueryMatch{Name: qm.Name, Value: qm.Value})
		}
		var redirect *pb.RouteRedirect
		if r.Redirect != nil && r.Redirect.Location != "" {
			redirect = &pb.RouteRedirect{
				Location:   r.Redirect.Location,
				StatusCode: r.Redirect.StatusCode,
			}
		}
		var ipACL *pb.RouteIPACL
		if r.IPACL != nil && (r.IPACL.Mode == "allow" || r.IPACL.Mode == "deny") && len(r.IPACL.CIDRs) > 0 {
			ipACL = &pb.RouteIPACL{
				Mode:  r.IPACL.Mode,
				Cidrs: r.IPACL.CIDRs,
			}
		}
		table.Routes = append(table.Routes, &pb.Route{
			Host:          r.Host,
			PathPrefix:    r.PathPrefix,
			Methods:       r.Methods,
			TargetGroup:   r.TargetGroup,
			Name:          r.Name,
			Split:         split,
			Rewrite:       rewrite,
			Auth:          auth,
			HeaderMatches: headerMatches,
			QueryMatches:  queryMatches,
			Redirect:      redirect,
			IpAcl:         ipACL,
		})
	}

	s.routeSubsMu.Lock()
	defer s.routeSubsMu.Unlock()
	s.lastRoutes = table
	for ch := range s.routeSubs {
		select {
		case ch <- table:
		default:
			slog.Warn("route table subscriber is slow, dropping update", "component", "controlplane")
		}
	}
	slog.Info("route table updated", "component", "controlplane", "version", table.Version, "rules", len(table.Routes))
}

// StreamRoutes implements pb.ControlPlaneServer. It registers the caller
// as a route-table subscriber, immediately sends the current table (if
// any route has ever been set), and then streams further updates until
// the client disconnects or the context is cancelled.
func (s *Server) StreamRoutes(req *pb.StreamRoutesRequest, stream pb.ControlPlane_StreamRoutesServer) error {
	instanceID := req.GetInstanceId()

	ch := make(chan *pb.RouteTable, 4)
	s.routeSubsMu.Lock()
	s.routeSubs[ch] = struct{}{}
	current := s.lastRoutes
	s.routeSubsMu.Unlock()
	defer func() {
		s.routeSubsMu.Lock()
		delete(s.routeSubs, ch)
		s.routeSubsMu.Unlock()
	}()

	slog.Info("data plane subscribed to route table", "component", "controlplane", "instance", instanceID)

	if current != nil {
		if err := stream.Send(current); err != nil {
			return err
		}
	}

	ctx := stream.Context()
	for {
		select {
		case <-ctx.Done():
			slog.Info("data plane disconnected from route table stream", "component", "controlplane", "instance", instanceID)
			return ctx.Err()
		case update := <-ch:
			if err := stream.Send(update); err != nil {
				return err
			}
		}
	}
}

// forceRepublish re-fetches the provider's current snapshot for group and
// publishes it (with the now-current overrides applied) even if the
// provider's own view hasn't changed — used after an override is
// set/cleared, since that's a change in *our* view, not the provider's.
func (s *Server) forceRepublish(ctx context.Context, group string) {
	snap, err := s.provider.Snapshot(ctx, group)
	if err != nil {
		slog.Error("failed to snapshot group while applying override", "component", "controlplane", "group", group, "error", err)
		return
	}

	// Bypass publishIfChanged's equality check: an override change must
	// always produce a visible update even if the resulting BackendSet
	// happens to look identical to what a stale s.last already holds in
	// an edge case (e.g. re-applying the same override value).
	next := snapshotToBackendSet(group, snap, s.overrides.GroupOverrides(group), s.algorithms.Get(group), s.sticky.Get(group), s.rateLimits.Get(group))

	s.mu.Lock()
	defer s.mu.Unlock()

	prev := s.last[group]
	version := int64(1)
	if prev != nil {
		version = prev.Version + 1
	}
	next.Version = version
	s.last[group] = next

	for ch := range s.subs[group] {
		select {
		case ch <- next:
		default:
			slog.Warn("subscriber is slow, dropping override update", "component", "controlplane", "group", group)
		}
	}

	slog.Info("backend group updated after override change", "component", "controlplane", "group", group, "version", next.Version, "backends", len(next.Backends))
}

// publishIfChanged compares the new snapshot against the last one sent for
// this group and, if different, bumps the version and pushes it to every
// currently-connected subscriber for that group.
func (s *Server) publishIfChanged(group string, snap pool.Snapshot) {
	next := snapshotToBackendSet(group, snap, s.overrides.GroupOverrides(group), s.algorithms.Get(group), s.sticky.Get(group), s.rateLimits.Get(group))

	s.mu.Lock()
	defer s.mu.Unlock()

	prev := s.last[group]
	if backendSetsEqual(prev, next) {
		return
	}

	version := int64(1)
	if prev != nil {
		version = prev.Version + 1
	}
	next.Version = version
	s.last[group] = next

	for ch := range s.subs[group] {
		// Non-blocking send: a slow/stuck subscriber shouldn't block the
		// reconciliation loop or other subscribers. It will simply miss
		// this update; the next change will still be delivered, or it can
		// reconnect to get the latest snapshot.
		select {
		case ch <- next:
		default:
			slog.Warn("subscriber is slow, dropping update", "component", "controlplane", "group", group)
		}
	}

	slog.Info("backend group updated", "component", "controlplane", "group", group, "version", next.Version, "backends", len(next.Backends))
}

// StreamBackends implements pb.ControlPlaneServer. It registers the caller
// as a subscriber for the requested group, immediately sends the latest
// known backend set (if any), and then streams further updates until the
// client disconnects or the context is cancelled.
func (s *Server) StreamBackends(req *pb.StreamBackendsRequest, stream pb.ControlPlane_StreamBackendsServer) error {
	group := req.GetGroup()
	instanceID := req.GetInstanceId()

	ch := make(chan *pb.BackendSet, 4)
	s.subscribe(group, ch)
	defer s.unsubscribe(group, ch)

	s.markInstanceConnected(instanceID, group)
	defer s.markInstanceDisconnected(instanceID)

	slog.Info("data plane subscribed to group", "component", "controlplane", "instance", instanceID, "group", group)

	// Send the current snapshot immediately so a newly-connected data plane
	// doesn't sit with an empty backend list until the next reconcile tick.
	s.mu.Lock()
	current := s.last[group]
	s.mu.Unlock()
	if current != nil {
		if err := stream.Send(current); err != nil {
			return err
		}
	}

	ctx := stream.Context()
	for {
		select {
		case <-ctx.Done():
			slog.Info("data plane disconnected from group", "component", "controlplane", "instance", instanceID, "group", group)
			return ctx.Err()
		case update := <-ch:
			if err := stream.Send(update); err != nil {
				return err
			}
		}
	}
}

// healthReportMaxAge bounds how long a reported health status is trusted
// before being treated as unknown — protects against a dashboard showing
// stale "healthy" state for a data plane instance that has silently died.
const healthReportMaxAge = 30 * time.Second

// ReportHealth implements pb.ControlPlaneServer. Data plane instances call
// this periodically (independent of the StreamBackends stream) to report
// what their own local health checker currently believes about each
// backend they know of.
func (s *Server) ReportHealth(_ context.Context, report *pb.HealthReport) (*pb.HealthReportAck, error) {
	now := time.Now()

	s.healthMu.Lock()
	for _, bh := range report.GetBackends() {
		key := backendHealthKey{
			group:      report.GetGroup(),
			instanceID: report.GetInstanceId(),
			address:    bh.GetAddress(),
		}
		s.health[key] = healthEntry{healthy: bh.GetHealthy(), reportedAt: now}
	}
	s.healthMu.Unlock()

	s.recordInstanceHealthReport(report.GetInstanceId(), len(report.GetBackends()), now)

	return &pb.HealthReportAck{}, nil
}

// metricsReportMaxAge bounds how long a reported traffic summary is
// trusted before being excluded from aggregation — same rationale as
// healthReportMaxAge: a disconnected/dead data plane's last-known
// numbers shouldn't linger forever in what the admin UI charts.
const metricsReportMaxAge = 30 * time.Second

// ReportMetrics implements pb.ControlPlaneServer. Data plane instances
// call this periodically (independent of the StreamBackends stream) to
// push a lightweight summary of their own traffic, for display on the
// admin web UI's live charts.
func (s *Server) ReportMetrics(_ context.Context, report *pb.MetricsReport) (*pb.MetricsReportAck, error) {
	now := time.Now()

	s.metricsMu.Lock()
	for _, gm := range report.GetGroups() {
		key := metricsKey{instanceID: report.GetInstanceId(), group: gm.GetGroup()}
		s.metrics[key] = metricsEntry{
			requestsTotal:  gm.GetRequestsTotal(),
			errors5xxTotal: gm.GetErrors_5XxTotal(),
			activeConns:    gm.GetActiveConnections(),
			avgDurationMs:  gm.GetAvgDurationMs(),
			reportedAt:     now,
		}
	}
	s.metricsMu.Unlock()

	s.history.record(s.MetricsSnapshot())

	return &pb.MetricsReportAck{}, nil
}

// GroupMetricsSnapshot is an aggregated, display-ready traffic summary
// for one group, combining every non-stale report from every data plane
// instance currently or recently serving it.
type GroupMetricsSnapshot struct {
	Group string
	// RequestsTotal/Errors5xxTotal are summed across every reporting
	// instance — these are cumulative-since-instance-start counters, so
	// summing them gives "total requests this group has ever served
	// across its whole fleet", not a rate; the admin UI derives a rate by
	// comparing successive snapshots itself.
	RequestsTotal  int64
	Errors5xxTotal int64
	// ActiveConnections is also summed — "how many requests are in
	// flight right now, across every instance serving this group".
	ActiveConnections int64
	// AvgDurationMs is averaged across reporting instances (not summed —
	// summing an average would be meaningless), unweighted by each
	// instance's request volume. A simple, good-enough approximation
	// rather than a weighted mean, since this is a display value, not
	// something else downstream depends on for correctness.
	AvgDurationMs float64
	// ReportingInstances is how many distinct data plane instances
	// contributed a non-stale report — lets the admin UI show "no data
	// yet" distinctly from "0 requests reported".
	ReportingInstances int
}

// MetricsSnapshot returns an aggregated traffic summary per group, from
// every non-stale ReportMetrics report currently held. Groups with no
// report at all (or only stale ones) are simply omitted, rather than
// appearing with all-zero values that would look like real (if
// currently idle) traffic.
func (s *Server) MetricsSnapshot() []GroupMetricsSnapshot {
	s.metricsMu.RLock()
	defer s.metricsMu.RUnlock()

	now := time.Now()
	byGroup := make(map[string]*GroupMetricsSnapshot)
	for key, entry := range s.metrics {
		if now.Sub(entry.reportedAt) > metricsReportMaxAge {
			continue
		}
		g, ok := byGroup[key.group]
		if !ok {
			g = &GroupMetricsSnapshot{Group: key.group}
			byGroup[key.group] = g
		}
		g.RequestsTotal += entry.requestsTotal
		g.Errors5xxTotal += entry.errors5xxTotal
		g.ActiveConnections += entry.activeConns
		g.AvgDurationMs += entry.avgDurationMs
		g.ReportingInstances++
	}

	out := make([]GroupMetricsSnapshot, 0, len(byGroup))
	for _, g := range byGroup {
		if g.ReportingInstances > 0 {
			g.AvgDurationMs /= float64(g.ReportingInstances)
		}
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Group < out[j].Group })
	return out
}

// MetricsHistory returns up to the last n aggregated fleet-wide traffic
// samples, oldest first, for the admin web UI's overview chart.
func (s *Server) MetricsHistory(n int) []HistoryPoint {
	return s.history.Recent(n)
}

// markInstanceConnected records that instanceID has an active
// StreamBackends call for group, for display on the admin UI's Fleet
// view. Overwrites any prior entry for this instanceID — an instance
// reconnecting under the same ID (e.g. after a control-plane restart)
// should show its new connection time, not a stale one.
func (s *Server) markInstanceConnected(instanceID, group string) {
	if instanceID == "" {
		return // nothing to key the fleet entry on; skip rather than collide entries
	}
	s.instancesMu.Lock()
	defer s.instancesMu.Unlock()
	s.instances[instanceKey(instanceID)] = &instanceState{
		group:       group,
		connectedAt: time.Now(),
		connected:   true,
	}
}

// markInstanceDisconnected marks instanceID as no longer streaming, once
// its StreamBackends call returns (client disconnect, context
// cancellation, or a send error). The entry is kept (not deleted) so the
// Fleet view can show "last seen" for an instance that disconnected
// recently, rather than having it vanish instantly.
func (s *Server) markInstanceDisconnected(instanceID string) {
	if instanceID == "" {
		return
	}
	s.instancesMu.Lock()
	defer s.instancesMu.Unlock()
	if st, ok := s.instances[instanceKey(instanceID)]; ok {
		st.connected = false
	}
}

// recordInstanceHealthReport updates the fleet entry for instanceID with
// the time and size of its most recent ReportHealth call. A no-op if the
// instance has no StreamBackends-derived fleet entry yet — a health
// report received before (or without) an active stream is rare (only a
// brief startup race) and not worth fabricating a synthetic connection
// entry for.
func (s *Server) recordInstanceHealthReport(instanceID string, backendCount int, at time.Time) {
	if instanceID == "" {
		return
	}
	s.instancesMu.Lock()
	defer s.instancesMu.Unlock()
	if st, ok := s.instances[instanceKey(instanceID)]; ok {
		st.lastHealthReportAt = at
		st.reportedBackends = backendCount
	}
}

// healthForAddress aggregates all non-stale reports for a given
// group/address across every reporting data plane instance. Returns
// (healthy, hasData) — hasData is false if no data plane has reported on
// this address recently, which the dashboard should render distinctly
// from a known-unhealthy backend (e.g. "no data plane connected yet"
// rather than implying it's down).
//
// A backend is considered healthy only if every instance that has
// reported on it recently agrees it's healthy — one data plane reporting
// a backend as down is enough to surface a warning, since that's exactly
// the kind of partial-network-path failure this feature exists to catch.
func (s *Server) healthForAddress(group, address string) (healthy bool, hasData bool) {
	s.healthMu.RLock()
	defer s.healthMu.RUnlock()

	now := time.Now()
	healthy = true
	for key, entry := range s.health {
		if key.group != group || key.address != address {
			continue
		}
		if now.Sub(entry.reportedAt) > healthReportMaxAge {
			continue // stale — treat as if this instance hasn't reported
		}
		hasData = true
		if !entry.healthy {
			healthy = false
		}
	}
	return healthy, hasData
}

func (s *Server) subscribe(group string, ch chan *pb.BackendSet) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subs[group] == nil {
		s.subs[group] = make(map[chan *pb.BackendSet]struct{})
	}
	s.subs[group][ch] = struct{}{}
}

func (s *Server) unsubscribe(group string, ch chan *pb.BackendSet) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.subs[group], ch)
}

// BackendState is a read-only view of one backend's configuration and
// currently known health, for display purposes.
type BackendState struct {
	Address string
	Weight  int32
	// Healthy and HealthKnown together describe three states: healthy
	// (Healthy=true, HealthKnown=true), unhealthy (Healthy=false,
	// HealthKnown=true), and unknown/no data plane has reported yet
	// (HealthKnown=false).
	Healthy     bool
	HealthKnown bool
	// Drained is true if a manual override currently excludes this
	// backend from what's sent to data planes (set via the admin UI).
	Drained bool
	// WeightOverridden is true if Weight reflects a manual override
	// rather than the pool provider's own reported weight.
	WeightOverridden bool
}

// GroupState is a read-only view of one group's current backend set, for
// display purposes (e.g. the admin web UI).
type GroupState struct {
	Group           string
	Version         int64
	Backends        []BackendState
	SubscriberCount int
	Algorithm       Algorithm
	Sticky          StickyConfig
	RateLimit       RateLimitConfig
}

// Snapshot returns a read-only view of every group's current backend set,
// health, override state, and subscriber count, for display purposes
// (e.g. the admin web UI).
//
// Deliberately queries the provider directly for the full backend list
// (annotating it with override/health state) rather than reading the
// already-filtered s.last — a drained backend is excluded from what's
// actually sent to data planes, but still needs to be visible here so it
// can be un-drained from the UI.
func (s *Server) Snapshot(ctx context.Context) []GroupState {
	groups, err := s.provider.Groups(ctx)
	if err != nil {
		slog.Error("failed to list groups for snapshot", "component", "controlplane", "error", err)
		return nil
	}

	states := make([]GroupState, 0, len(groups))
	for _, group := range groups {
		snap, err := s.provider.Snapshot(ctx, group)
		if err != nil {
			slog.Error("failed to snapshot group for display", "component", "controlplane", "group", group, "error", err)
			continue
		}

		overrides := s.overrides.GroupOverrides(group)
		backends := make([]BackendState, 0, len(snap.Backends))
		for _, b := range snap.Backends {
			ov, hasOverride := overrides[b.Address]
			weight := b.Weight
			weightOverridden := false
			if hasOverride && ov.Weight != nil {
				weight = *ov.Weight
				weightOverridden = true
			}

			healthy, known := s.healthForAddress(group, b.Address)
			backends = append(backends, BackendState{
				Address:          b.Address,
				Weight:           weight,
				Healthy:          healthy,
				HealthKnown:      known,
				Drained:          hasOverride && ov.Drained,
				WeightOverridden: weightOverridden,
			})
		}

		s.mu.Lock()
		var version int64
		var subCount int
		if last := s.last[group]; last != nil {
			version = last.Version
		}
		subCount = len(s.subs[group])
		s.mu.Unlock()

		states = append(states, GroupState{
			Group:           group,
			Version:         version,
			Backends:        backends,
			SubscriberCount: subCount,
			Algorithm:       s.algorithms.Get(group),
			Sticky:          s.sticky.Get(group),
			RateLimit:       s.rateLimits.Get(group),
		})
	}
	return states
}

// InstanceState is a read-only view of one data plane instance's
// connection state, for display on the admin UI's Fleet view.
type InstanceState struct {
	InstanceID string
	Group      string
	// Connected is true if this instance currently has an active
	// StreamBackends call open.
	Connected bool
	// ConnectedSince is when the current (or most recent, if Connected is
	// false) StreamBackends call began.
	ConnectedSince time.Time
	// LastHealthReport is the zero time if this instance has never called
	// ReportHealth.
	LastHealthReport time.Time
	ReportedBackends int
}

// FleetSnapshot returns every known data plane instance (currently
// connected or seen recently), sorted by instance ID for stable display.
// An instance is remembered until the control plane process restarts —
// there is deliberately no expiry here, since "this instance disconnected
// 20 minutes ago and hasn't come back" is exactly the kind of thing an
// operator wants the Fleet view to still show, not silently drop.
func (s *Server) FleetSnapshot() []InstanceState {
	s.instancesMu.RLock()
	defer s.instancesMu.RUnlock()

	out := make([]InstanceState, 0, len(s.instances))
	for id, st := range s.instances {
		out = append(out, InstanceState{
			InstanceID:       string(id),
			Group:            st.group,
			Connected:        st.connected,
			ConnectedSince:   st.connectedAt,
			LastHealthReport: st.lastHealthReportAt,
			ReportedBackends: st.reportedBackends,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].InstanceID < out[j].InstanceID })
	return out
}

// snapshotToBackendSet converts a provider snapshot into the wire format,
// applying any manual overrides on top: a drained backend is omitted
// entirely (never sent to data planes, regardless of what the provider
// reports), and an overridden weight replaces the provider's weight. The
// group's currently selected load-balancing algorithm and sticky-session
// configuration are included so data planes apply both without a
// separate round-trip.
func snapshotToBackendSet(group string, snap pool.Snapshot, overrides map[string]Override, algorithm Algorithm, sticky StickyConfig, rateLimit RateLimitConfig) *pb.BackendSet {
	backends := make([]*pb.Backend, 0, len(snap.Backends))
	for _, b := range snap.Backends {
		ov, hasOverride := overrides[b.Address]
		if hasOverride && ov.Drained {
			continue
		}

		weight := b.Weight
		if hasOverride && ov.Weight != nil {
			weight = *ov.Weight
		}
		backends = append(backends, &pb.Backend{Address: b.Address, Weight: weight})
	}
	var rps float64
	var burst int32
	if rateLimit.Enabled {
		rps = rateLimit.effectiveRPS()
		b := rateLimit.effectiveBurst()
		// Clamp to int32 range for the wire type — a burst larger than
		// this is nonsensical anyway and would only come from a corrupt
		// config file.
		if b > math.MaxInt32 {
			b = math.MaxInt32
		}
		burst = int32(b)
	}
	return &pb.BackendSet{
		Group:            group,
		Backends:         backends,
		Algorithm:        string(algorithm),
		Sticky:           sticky.Enabled,
		StickyCookieName: sticky.effectiveCookieName(),
		StickyTtlSeconds: int64(sticky.effectiveTTL().Seconds()),
		RateLimitRps:     rps,
		RateLimitBurst:   burst,
	}
}

// backendSetsEqual compares two backend sets by address+weight, ignoring
// order and version, so a provider that returns backends in a different
// order each call doesn't trigger spurious updates.
func backendSetsEqual(a, b *pb.BackendSet) bool {
	if a == nil || b == nil {
		return a == b
	}
	if len(a.Backends) != len(b.Backends) {
		return false
	}

	count := make(map[string]int32)
	for _, be := range a.Backends {
		count[be.Address] = be.Weight
	}
	for _, be := range b.Backends {
		w, ok := count[be.Address]
		if !ok || w != be.Weight {
			return false
		}
		delete(count, be.Address)
	}
	return len(count) == 0
}
