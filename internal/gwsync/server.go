// Package gwsync is the control-plane side of the gateway protocol (/gw/v1/).
// A gateway joins with its group's token and gets a short-lived session; it
// long-polls its group's config, and every couple of seconds it uploads its
// usage and rate counts and gets back the combined spend and counts of every
// gateway, so limits hold across all of them. Sessions are signed tokens, so
// the hot paths here never look a gateway up in Postgres.
package gwsync

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/exitcodenihil/llm-router/internal/auth"
	"github.com/exitcodenihil/llm-router/internal/limits"
	"github.com/exitcodenihil/llm-router/internal/metrics"
	"github.com/exitcodenihil/llm-router/internal/snapshot"
	"github.com/exitcodenihil/llm-router/internal/store"
	"github.com/exitcodenihil/llm-router/internal/usage"
)

const (
	JoinTokenPrefix = "llmrg_"
	sessionTTL      = 15 * time.Minute
	syncInterval    = 2 * time.Second
	maxWait         = 25 * time.Second // under the 30 s idle timeout of most load balancers
	staleInstance   = 7 * 24 * time.Hour
)

// rewindAfter is how long a gateway may stay ahead of this control plane
// before the database is taken to have gone back (behind).
var rewindAfter = time.Minute

// Server is mounted on the control plane under /gw/v1/.
type Server struct {
	Store     *store.Store
	Snapshots *snapshot.Holder
	Limits    *limits.Checker // shared with the control plane's own gateway
	Export    usage.Writer    // exporters and live metrics; rows are written here directly
	Nodes     *metrics.NodeStore
	Key       []byte // session signing key
	// VerifyKeys are accepted too, during an encryption-key rotation.
	VerifyKeys [][]byte
	// Tokens verifies callers' identity tokens for /gw/v1/provision; nil
	// makes one on first use.
	Tokens *auth.CloudValidator
	// RecordClientIP keeps the client address gateways report with usage
	// (LLMR_USAGE_CLIENT_IP); off, it is dropped.
	RecordClientIP bool

	mu     sync.Mutex          // guards the two maps, never a build
	cache  map[string]*encoded // by group and schema: the latest version asked for
	tracks map[string]*tracker // by group and schema
	// ahead is since when each gateway has run on a newer config than this
	// control plane's (behind).
	ahead map[string]time.Time

	tokensOnce sync.Once
	provMu     sync.Mutex
	provMinute int64
	provCount  map[string]int // by instance, this minute
}

// encoded is one group's config at one snapshot version, built and gzipped
// once for every instance of the group that asks for it.
type encoded struct {
	group   string
	version int64
	once    sync.Once
	gz      []byte
	built
	// Schema 3: the tracker this version is the head of, and the deltas cut
	// from it so far; nil when a newer version was built first.
	track   *tracker
	deltaMu sync.Mutex
	deltas  map[deltaBase][]byte
}

type deltaBase struct {
	version int64
	digest  string
}

func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /gw/v1/join", s.join)
	mux.Handle("POST /gw/v1/renew", s.session(s.renew))
	mux.Handle("GET /gw/v1/config", s.session(s.config))
	mux.Handle("POST /gw/v1/sync", s.session(s.sync))
	mux.Handle("POST /gw/v1/replay", s.session(s.replay))
	mux.Handle("POST /gw/v1/provision", s.session(s.provision))
}

// peer is the gateway a session belongs to, and the wire schema it speaks.
type peer struct {
	instance, group string
	schema          int
}

type sessionHandler func(w http.ResponseWriter, r *http.Request, p peer)

func (s *Server) session(next sessionHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sub, err := auth.VerifyTokenAny(append([][]byte{s.Key}, s.VerifyKeys...), bearer(r))
		parts := strings.Split(sub, ":")
		if err != nil || len(parts) < 2 || len(parts) > 3 {
			http.Error(w, "invalid or expired session: join again", http.StatusUnauthorized)
			return
		}
		p := peer{instance: parts[0], group: parts[1], schema: 1} // sessions from 0.2.x carry no schema
		if len(parts) == 3 {
			p.schema, _ = strconv.Atoi(parts[2])
			p.schema = min(max(p.schema, 1), schemaVersion)
		}
		next(w, r, p)
	})
}

func bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

type sessionResponse struct {
	InstanceID     string `json:"instance_id,omitempty"`
	Session        string `json:"session"`
	ExpiresAtMS    int64  `json:"expires_at_ms"`
	Group          *Group `json:"group,omitempty"`
	SyncIntervalMS int64  `json:"sync_interval_ms,omitempty"`
	Schema         int    `json:"schema,omitempty"`
}

func (s *Server) newSession(p peer) sessionResponse {
	exp := time.Now().Add(sessionTTL)
	sub := p.instance + ":" + p.group + ":" + strconv.Itoa(p.schema)
	return sessionResponse{Session: auth.SignToken(s.Key, sub, exp), ExpiresAtMS: exp.UnixMilli()}
}

// refuse answers 401 as the control plane's own verdict: the join token
// matches no group, or the instance or its group is gone. The header tells it
// apart from a 401 a proxy in between sends; a gateway refused on its join for
// 15 minutes stops serving. Never sent for a failure to look it up.
func refuse(w http.ResponseWriter, why string) {
	w.Header().Set("X-Llmr-Refused", "1")
	http.Error(w, why, http.StatusUnauthorized)
}

// join registers a new gateway instance in the group whose token it presents.
func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	if !strings.HasPrefix(token, JoinTokenPrefix) {
		refuse(w, "group join token required")
		return
	}
	var req struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Schema  int    `json:"schema"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "invalid join request", http.StatusBadRequest)
		return
	}
	if req.Schema > schemaVersion {
		http.Error(w, "this gateway is newer than the control plane: upgrade llm-router first", http.StatusBadRequest)
		return
	}
	hash := sha256.Sum256([]byte(token))
	var g Group
	err := s.Store.Pool.QueryRow(r.Context(), `SELECT id, name, region, data_rule FROM gateway_groups WHERE join_token_hash=$1`,
		hash[:]).Scan(&g.ID, &g.Name, &g.Region, &g.DataRule)
	if errors.Is(err, pgx.ErrNoRows) {
		refuse(w, "unknown join token")
		return
	}
	if err != nil {
		slog.Error("gateway join failed", "err", err)
		http.Error(w, "join failed", http.StatusServiceUnavailable)
		return
	}
	id := uuid.NewString()
	if _, err := s.Store.Pool.Exec(r.Context(),
		`INSERT INTO gateway_instances (id, group_id, name, version, last_seen_at) VALUES ($1,$2,$3,$4,now())`,
		id, g.ID, trim(req.Name, 200), trim(req.Version, 100)); err != nil {
		slog.Error("gateway join failed", "group", g.Name, "err", err)
		http.Error(w, "join failed", http.StatusServiceUnavailable)
		return
	}
	// Autoscaled replicas come and go: forget the ones gone for a week.
	s.Store.Pool.Exec(r.Context(), `DELETE FROM gateway_instances WHERE group_id=$1 AND last_seen_at < $2`,
		g.ID, time.Now().Add(-staleInstance))
	// A gateway that sends no schema is a 0.2.x one, which speaks schema 1.
	schema := min(max(req.Schema, 1), schemaVersion)
	resp := s.newSession(peer{instance: id, group: g.ID, schema: schema})
	resp.InstanceID, resp.Group, resp.SyncIntervalMS, resp.Schema = id, &g, syncInterval.Milliseconds(), schema
	writeJSON(w, http.StatusOK, resp)
}

// renew extends a session for an instance that still exists. Rotating the
// join token keeps running gateways going; deleting the group or the instance
// ends them at their next renew.
func (s *Server) renew(w http.ResponseWriter, r *http.Request, p peer) {
	instance, group := p.instance, p.group
	var one int
	err := s.Store.Pool.QueryRow(r.Context(),
		`SELECT 1 FROM gateway_instances WHERE id=$1 AND group_id=$2`, instance, group).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		refuse(w, "instance removed: join again")
		return
	}
	if err != nil {
		slog.Error("gateway session renew failed", "instance", instance, "err", err)
		http.Error(w, "renew failed", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, s.newSession(p))
}

// config long-polls: it answers 304 until there is a config the gateway
// should have, or the wait (seconds) runs out. The gateway names what it holds
// in If-None-Match: "v<version>", or from schema 3 "<epoch>-v<version>" with
// the config's digest in X-Llmr-Config-Digest. A schema 3 gateway whose
// config this control plane knows gets a delta.
func (s *Server) config(w http.ResponseWriter, r *http.Request, p peer) {
	group := p.group
	haveEpoch, have := parseETag(r.Header.Get("If-None-Match"))
	wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	deadline := time.NewTimer(min(time.Duration(max(wait, 0))*time.Second, maxWait))
	defer deadline.Stop()
	for {
		changed := s.Snapshots.Changed()
		snap := s.Snapshots.Get()
		if snap != nil {
			if snap.GatewayGroups[group] == nil {
				http.Error(w, "gateway group removed", http.StatusUnauthorized)
				return
			}
			// In the same database a version only counts when it is newer:
			// another control plane, a moment ahead, may have given the
			// gateway a later one. A different database (restored, replaced)
			// starts over, whatever its number.
			due := snap.Version != have
			if p.schema >= 3 && haveEpoch != "" {
				// Equal numbers in two databases are two configs.
				due = haveEpoch != snap.Epoch || snap.Version > have
			}
			if due {
				enc := s.encoded(snap, group, p.schema)
				body, etag := enc.gz, `"v`+strconv.FormatInt(enc.version, 10)+`"`
				if p.schema >= 3 {
					etag = `"` + snap.Epoch + `-v` + strconv.FormatInt(enc.version, 10) + `"`
					if haveEpoch == snap.Epoch {
						if d := enc.delta(have, r.Header.Get("X-Llmr-Config-Digest")); d != nil {
							body = d
						}
					}
				}
				h := w.Header()
				h.Set("Content-Type", "application/json")
				h.Set("Content-Encoding", "gzip")
				h.Set("ETag", etag)
				w.Write(body)
				return
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-deadline.C:
			if snap == nil {
				http.Error(w, "control plane starting", http.StatusServiceUnavailable)
			} else {
				w.WriteHeader(http.StatusNotModified)
			}
			return
		}
	}
}

// parseETag reads "v12" or "<epoch>-v12".
func parseETag(v string) (epoch string, version int64) {
	v = strings.Trim(v, `"`)
	if i := strings.LastIndex(v, "-v"); i >= 0 {
		epoch, v = v[:i], v[i+1:]
	}
	version, _ = strconv.ParseInt(strings.TrimPrefix(v, "v"), 10, 64)
	return epoch, version
}

// encoded returns the group's config for this snapshot, building it once per
// version.
// UnservedProviders names the providers with models gateway group `group`
// serves that a gateway on config schema `schema` is not sent (Vertex and
// Entra before 0.3), from the config such a gateway gets. Empty for a current
// or unknown schema.
func (s *Server) UnservedProviders(group string, schema int) []string {
	snap := s.Snapshots.Get()
	if schema < 1 || schema >= schemaVersion || snap == nil || snap.GatewayGroups[group] == nil {
		return []string{}
	}
	return slices.Clone(s.encoded(snap, group, schema).built.unserved)
}

// RoutingIgnored reports whether gateway group `group`'s models carry routing
// (a strategy, no failover, an attempt cap) that a gateway on config schema
// `schema` does not understand and so ignores.
func (s *Server) RoutingIgnored(group string, schema int) bool {
	snap := s.Snapshots.Get()
	if schema < 1 || schema >= schemaVersion || snap == nil || snap.GatewayGroups[group] == nil {
		return false
	}
	return s.encoded(snap, group, schema).built.ignoresRouting
}

func (s *Server) encoded(snap *snapshot.Snapshot, group string, schema int) *encoded {
	key := group + ":" + strconv.Itoa(schema)
	s.mu.Lock()
	e := s.cache[key]
	switch {
	case e != nil && e.version == snap.Version:
	case e != nil && e.version > snap.Version:
		// A caller still on an older snapshot: build for it alone.
		e = &encoded{group: group, version: snap.Version}
	default:
		if s.cache == nil {
			s.cache, s.tracks = map[string]*encoded{}, map[string]*tracker{}
		}
		for k, old := range s.cache {
			if snap.GatewayGroups[old.group] == nil { // deleted groups
				delete(s.cache, k)
				delete(s.tracks, k)
			}
		}
		e = &encoded{group: group, version: snap.Version}
		s.cache[key] = e
	}
	var track *tracker
	if schema >= 3 && s.cache[key] == e {
		if track = s.tracks[key]; track == nil {
			track = &tracker{}
			s.tracks[key] = track
		}
	}
	s.mu.Unlock()

	// Outside the lock: one group's build holds up only those waiting for
	// that same config.
	e.once.Do(func() {
		e.built = buildConfig(snap, snap.GatewayGroups[group], schema)
		if schema >= 3 {
			seal(&e.cfg, snap.Epoch)
		}
		if track != nil {
			track.mu.Lock()
			if e.cfg.Version > track.version {
				track.advance(&e.cfg)
				e.track = track
			}
			track.mu.Unlock()
		}
		e.gz = gzipJSON(e.cfg)
	})
	return e
}

func gzipJSON(v any) []byte {
	var buf bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	json.NewEncoder(gz).Encode(v)
	gz.Close()
	return buf.Bytes()
}

// delta is the gzipped change from the config a gateway holds to this one,
// or nil when it has to take the whole config.
func (e *encoded) delta(base int64, digest string) []byte {
	if e.track == nil || digest == "" {
		return nil
	}
	e.deltaMu.Lock()
	defer e.deltaMu.Unlock()
	k := deltaBase{base, digest}
	if gz, ok := e.deltas[k]; ok {
		return gz
	}
	e.track.mu.Lock()
	d := e.track.since(&e.cfg, base, digest)
	e.track.mu.Unlock()
	var gz []byte
	if d != nil {
		gz = gzipJSON(d)
	}
	if e.deltas == nil || len(e.deltas) >= 32 { // gateways are on a handful of versions
		e.deltas = map[deltaBase][]byte{}
	}
	e.deltas[k] = gz
	return gz
}

// SyncRequest is one upload from a gateway. Batch numbers start at 1 and only
// move on once a batch is acknowledged, so a resend after a lost response is
// recognised and not counted twice.
type SyncRequest struct {
	Batch  int64       `json:"batch"`
	Cursor string      `json:"cursor"`
	Events []SyncEvent `json:"events"`
	Rates  []RateDelta `json:"rates"`
	Stats  Stats       `json:"stats"`
	// Schema 3: the config the gateway runs on, and its limits cursor for
	// each control plane it has synced with (Cursor is the latest of them).
	ConfigVersion int64             `json:"config_version,omitempty"`
	ConfigEpoch   string            `json:"config_epoch,omitempty"`
	Cursors       map[string]string `json:"cursors,omitempty"`
}

// behind reports whether this control plane's snapshot is older than the
// config a gateway runs on, which another control plane gave it. Its usage
// may be for keys this one does not know yet and would drop, so the gateway
// is told to try again; the snapshot catches up within seconds.
//
// A control plane is behind for seconds. A gateway that stays ahead for a
// minute is ahead of the database itself: it was restored to an earlier state
// in place. The control plane then starts a new epoch, and every gateway
// takes the restored config.
func (s *Server) behind(w http.ResponseWriter, snap *snapshot.Snapshot, instance, epoch string, version int64) bool {
	ahead := epoch == snap.Epoch && version > snap.Version
	s.mu.Lock()
	since, seen := s.ahead[instance]
	switch {
	case !ahead:
		delete(s.ahead, instance)
	case !seen:
		if s.ahead == nil {
			s.ahead = map[string]time.Time{}
		}
		s.ahead[instance] = time.Now()
	}
	s.mu.Unlock()
	if !ahead {
		return false
	}
	if seen && time.Since(since) > rewindAfter {
		slog.Warn("a gateway has been ahead of the database for a minute: taking the database as restored to an earlier state",
			"instance", instance, "gateway_version", version, "version", snap.Version)
		if err := s.Store.NewConfigEpoch(context.Background(), snap.EpochID); err != nil {
			slog.Error("starting a new config epoch failed", "err", err)
		}
		s.mu.Lock()
		delete(s.ahead, instance) // a minute more before trying again
		s.mu.Unlock()
	}
	w.Header().Set("Retry-After", "1")
	http.Error(w, "this control plane is catching up: try again", http.StatusServiceUnavailable)
	return true
}

// SyncEvent is a usage event; ts_ms (unix milliseconds) replaces ts.
type SyncEvent struct {
	usage.Event
	TSMS int64 `json:"ts_ms"`
}

// RateDelta is the requests and tokens a gateway admitted for one scope in
// one minute (unix minutes) since its last acknowledged batch.
type RateDelta struct {
	Scope    string `json:"scope"`
	Minute   int64  `json:"minute"`
	Requests int64  `json:"requests"`
	Tokens   int64  `json:"tokens"`
}

// Stats is a gateway's state at a sync, for the Gateways page and /metrics.
type Stats struct {
	Version         string  `json:"version"`
	UptimeS         int64   `json:"uptime_s"`
	CPUPct          float64 `json:"cpu_pct"`
	InFlight        int64   `json:"in_flight"`
	Workers         int     `json:"workers"`
	OpenConnections int64   `json:"open_connections"`
	MemBytes        int64   `json:"mem_bytes"`
	MemLimitBytes   int64   `json:"mem_limit_bytes"` // absent: no limit
	Leaving         bool    `json:"leaving"`         // shutting down
}

func (s *Server) sync(w http.ResponseWriter, r *http.Request, p peer) {
	instance, group := p.instance, p.group
	snap := s.Snapshots.Get()
	if snap == nil {
		http.Error(w, "control plane starting", http.StatusServiceUnavailable)
		return
	}
	body := io.Reader(r.Body)
	if r.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, "bad gzip", http.StatusBadRequest)
			return
		}
		defer gz.Close()
		body = gz
	}
	var req SyncRequest
	if err := json.NewDecoder(io.LimitReader(body, 32<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid sync request", http.StatusBadRequest)
		return
	}
	if s.behind(w, snap, instance, req.ConfigEpoch, req.ConfigVersion) {
		return
	}
	g := snap.GatewayGroups[group]
	if g == nil {
		http.Error(w, "gateway group removed", http.StatusUnauthorized)
		return
	}
	// This snapshot was built before the events below are committed, so their
	// spend is added on top of it.
	s.Limits.Observe(snap)

	// A gateway can only report usage for callers its group serves.
	enc := s.encoded(snap, group, p.schema)
	events, _ := s.accept(snap, g, enc, p, req.Events)

	fresh, events, err := s.record(r, instance, req.Batch, events)
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "instance removed: join again", http.StatusUnauthorized)
		return
	}
	if err != nil {
		slog.Error("gateway sync failed", "instance", instance, "err", err)
		http.Error(w, "sync failed", http.StatusInternalServerError)
		return
	}
	if fresh {
		for _, e := range events {
			s.export(snap, g, enc, e)
			for _, scope := range usage.ScopeKeys(e) {
				s.Limits.AddSpend(scope, e.CostUSD)
			}
		}
		for _, d := range req.Rates {
			s.Limits.Ingest(d.Scope, d.Minute, d.Requests, d.Tokens)
		}
	}
	s.observe(r, instance, g.Name, p.schema, req.Stats)
	cursor := req.Cursor
	if c, ok := req.Cursors[s.Limits.ID()]; ok {
		cursor = c
	}
	writeJSON(w, http.StatusOK, s.Limits.Export(snap, cursor))
}

// provisionPerMinute caps provisioning per gateway instance. It's a first
// sign-in path, so a gateway asking for more is broken or compromised.
const provisionPerMinute = 30

// ProvisionResponse is the user a provisioned identity token resolves to.
type ProvisionResponse struct {
	UserID  string   `json:"user_id"`
	TeamIDs []string `json:"team_ids"`
}

// provision creates the user behind a caller's identity token on first use,
// for an issuer with auto-create on. The gateway has verified the token
// already; the control plane verifies it again, so a gateway can only create
// users it holds a valid token for, never mint one. The new user reaches
// gateways with the next config version.
func (s *Server) provision(w http.ResponseWriter, r *http.Request, p peer) {
	if !s.allowProvision(p.instance) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many provisioning requests from this gateway", http.StatusTooManyRequests)
		return
	}
	// Identity tokens came with schema 2: an older session never provisions.
	if p.schema < 2 {
		http.Error(w, "provisioning needs a schema 2 session: join again", http.StatusBadRequest)
		return
	}
	snap := s.Snapshots.Get()
	if snap == nil {
		http.Error(w, "control plane starting", http.StatusServiceUnavailable)
		return
	}
	g := snap.GatewayGroups[p.group]
	if g == nil {
		http.Error(w, "gateway group removed", http.StatusUnauthorized)
		return
	}
	// Sessions are signed, not stored: a removed instance's session lasts
	// until it expires, so check the instance as renew does.
	var one int
	if err := s.Store.Pool.QueryRow(r.Context(),
		`SELECT 1 FROM gateway_instances WHERE id=$1 AND group_id=$2`, p.instance, p.group).Scan(&one); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.Error("gateway provisioning failed", "instance", p.instance, "err", err)
			http.Error(w, "provisioning failed", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "instance removed: join again", http.StatusUnauthorized)
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil || req.Token == "" {
		http.Error(w, "invalid provision request", http.StatusBadRequest)
		return
	}
	s.tokensOnce.Do(func() {
		if s.Tokens == nil {
			s.Tokens = auth.NewCloudValidator(s.Store.Pool)
		}
	})
	vt, err := s.Tokens.Verify(r.Context(), snap, req.Token)
	if auth.IssuerUnavailable(err) {
		// Not a refusal: the gateway tries again in a few seconds.
		slog.Error("identity token issuer unavailable", "instance", p.instance, "err", err)
		w.Header().Set("Retry-After", "5")
		http.Error(w, "identity token issuer unavailable", http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		slog.Warn("gateway sent an identity token that does not verify", "instance", p.instance, "err", err)
		http.Error(w, "invalid identity token: "+auth.TokenErrorReason(err), http.StatusForbidden)
		return
	}
	if u := snap.UsersByEmail[vt.Email]; u != nil {
		if !servesUser(g, u) {
			http.Error(w, "this gateway group does not serve "+vt.Email, http.StatusForbidden)
			return
		}
		writeJSON(w, http.StatusOK, ProvisionResponse{UserID: u.ID, TeamIDs: sortedOrEmpty(u.TeamIDs)})
		return
	}
	if !vt.Issuer.AutoCreateUser {
		http.Error(w, "no gateway user for "+vt.Email, http.StatusForbidden)
		return
	}
	if g.AllowedTeams != nil && !g.AllowedTeams[vt.Issuer.MapToTeam] {
		http.Error(w, "this gateway group does not serve the team new users join", http.StatusForbidden)
		return
	}
	u, err := s.Tokens.ProvisionUser(r.Context(), vt.Email, vt.Issuer.MapToTeam)
	if errors.Is(err, auth.ErrUserDisabled) {
		http.Error(w, vt.Email+" is disabled", http.StatusForbidden)
		return
	}
	if err != nil {
		slog.Error("gateway provisioning failed", "instance", p.instance, "err", err)
		http.Error(w, "provisioning failed", http.StatusInternalServerError)
		return
	}
	// An existing account the snapshot doesn't have yet keeps its own
	// memberships, which may not be this group's.
	if !servesUser(g, u) {
		http.Error(w, "this gateway group does not serve "+vt.Email, http.StatusForbidden)
		return
	}
	writeJSON(w, http.StatusOK, ProvisionResponse{UserID: u.ID, TeamIDs: sortedOrEmpty(u.TeamIDs)})
}

func (s *Server) allowProvision(instance string) bool {
	s.provMu.Lock()
	defer s.provMu.Unlock()
	if m := time.Now().Unix() / 60; m != s.provMinute || s.provCount == nil {
		s.provMinute, s.provCount = m, map[string]int{}
	}
	s.provCount[instance]++
	return s.provCount[instance] <= provisionPerMinute
}

func sortedOrEmpty(ids []string) []string {
	out := append([]string{}, ids...)
	slices.Sort(out)
	return out
}

// record writes a new batch's events and moves the instance's batch number on,
// in one transaction. It reports false for a batch it has already recorded,
// and returns the events it stored: rows Postgres refuses are skipped, so a
// bad row cannot make the gateway resend the batch forever.
func (s *Server) record(r *http.Request, instance string, batch int64, events []usage.Event) (bool, []usage.Event, error) {
	ctx := r.Context()
	tx, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback(ctx)
	var last int64
	if err := tx.QueryRow(ctx, `SELECT last_batch FROM gateway_instances WHERE id=$1 FOR UPDATE`, instance).Scan(&last); err != nil {
		return false, nil, err
	}
	fresh := batch > last
	var kept []usage.Event
	if fresh {
		if len(events) > 0 {
			if kept, err = usage.InsertEvents(ctx, tx, events); err != nil {
				return false, nil, err
			}
			if n := len(events) - len(kept); n > 0 {
				slog.Warn("gateway usage rows refused", "instance", instance, "refused", n, "of", len(events))
			}
		}
		_, err = tx.Exec(ctx, `UPDATE gateway_instances SET last_batch=$2, last_seen_at=now() WHERE id=$1`, instance, batch)
	} else {
		_, err = tx.Exec(ctx, `UPDATE gateway_instances SET last_seen_at=now() WHERE id=$1`, instance)
	}
	if err != nil {
		return false, nil, err
	}
	return fresh, kept, tx.Commit(ctx)
}

// export hands an uploaded event to the exporters, deciding here whether it is
// exported and with what content: the control plane stays authoritative for
// the policy, and the group's data rule can only take away. The gateway's
// own verdict only decided what content it captured: a caller can't opt out
// of export, and a gateway on an older config can't either. Destinations
// then apply their own scopes to e.GatewayGroupID.
func (s *Server) export(snap *snapshot.Snapshot, g *snapshot.GatewayGroup, enc *encoded, e usage.Event) {
	if s.Export == nil {
		return
	}
	var tags []string
	if k := enc.keys[e.APIKeyID]; k != nil {
		tags = append(tags, k.Tags...)
	}
	if u := snap.UsersByID[e.UserID]; u != nil {
		tags = append(tags, u.Tags...)
	}
	if t := snap.TeamsByID[e.TeamID]; t != nil {
		tags = append(tags, t.Tags...)
	}
	dec := snap.Telemetry.Evaluate(e.APIKeyID, e.UserID, e.TeamID, tags, e.RequestID)
	e.Tags, e.RuleID = tags, dec.RuleID
	e.Export = dec.Export && g.DataRule != "no_export"
	e.CaptureContent = dec.CaptureContent && g.DataRule == "inherit"
	if !e.CaptureContent {
		e.Input, e.Output, e.System = nil, "", nil
	}
	s.Export.Write(e)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func trim(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// PruneStale deletes gateway instances not seen for a week, in every group.
func PruneStale(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, `DELETE FROM gateway_instances WHERE last_seen_at < $1`, time.Now().Add(-staleInstance))
	return err
}
