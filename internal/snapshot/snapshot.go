// Package snapshot holds the immutable in-memory config the gateway hot path
// reads from. It is rebuilt wholesale on any config change and swapped
// atomically — the hot path never touches Postgres.
// ponytail: full rebuild on any change; go incremental if key count reaches ~1e5.
package snapshot

import (
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

type Key struct {
	ID            string
	Prefix        string
	Name          string
	UserID        string
	TeamID        string
	AllowedModels map[string]bool // nil = all models
	BudgetUSD     *float64
	BudgetPeriod  string
	RPMLimit      *int
	TPMLimit      *int
	ExpiresAt     *time.Time
	Tags          []string
	// OldHash marks the entry for a rotated-out secret, a copy of the key
	// whose ExpiresAt is the end of its grace period (or the key's own
	// expiry, if sooner). Code that wants each key once skips these.
	OldHash bool
}

type User struct {
	ID            string
	Email         string
	Role          string
	AllowedModels map[string]bool // nil = no policy of their own
	// TeamModels is the union of the policies of the teams this user is in.
	// nil = unrestricted: no team, or at least one team with no policy.
	TeamModels map[string]bool
	TeamIDs    []string
	// Memberships carries the per-team budget for this user, by team id.
	Memberships  map[string]*Membership
	BudgetUSD    *float64
	BudgetPeriod string
	RPMLimit     *int
	TPMLimit     *int
	Tags         []string
}

// Membership is one user's seat on one team: their share of that team's
// budget. Spend through the team's keys by this member counts against it.
type Membership struct {
	BudgetUSD    *float64
	BudgetPeriod string
}

type Team struct {
	ID            string
	Name          string
	AllowedModels map[string]bool // nil = all models
	BudgetUSD     *float64
	BudgetPeriod  string
	RPMLimit      *int
	TPMLimit      *int
	Tags          []string
}

type Provider struct {
	ID         string
	Name       string
	Type       string // azure | openai_compatible | gcp_vertex | openrouter | anthropic
	BaseURL    string
	AuthMode   string // entra | api_key | bearer | none | oauth_passthrough | gcp_adc | gcp_sa | anthropic_wif
	APIKey     string // decrypted; the service account JSON for gcp_sa
	APIVersion string // azure only
	Project    string // gcp_vertex only
	Location   string // gcp_vertex only, e.g. us-east5 or global
	WIF        AnthropicWIF
}

// ApplyConfig fills in what a provider keeps in its config column. Everything that
// builds a Provider from a row goes through here, so none of them misses a field.
func (p *Provider) ApplyConfig(cfg map[string]any) {
	s := func(k string) string { v, _ := cfg[k].(string); return v }
	p.APIVersion, p.Project, p.Location = s("api_version"), s("project"), s("location")
	if p.AuthMode == "anthropic_wif" {
		p.WIF = AnthropicWIFFromConfig(cfg)
	}
}

// AnthropicWIF identifies a federation rule in the Claude Console. None of it is
// secret; the credential is the identity token on the machine serving the request.
type AnthropicWIF struct {
	FederationRuleID  string `json:"federation_rule_id"`
	OrganizationID    string `json:"organization_id"`
	ServiceAccountID  string `json:"service_account_id"`
	WorkspaceID       string `json:"workspace_id,omitempty"`
	IdentityTokenFile string `json:"identity_token_file,omitempty"`
}

// AnthropicWIFFromConfig reads the settings from a provider's config column.
func AnthropicWIFFromConfig(cfg map[string]any) AnthropicWIF {
	s := func(k string) string { v, _ := cfg[k].(string); return v }
	return AnthropicWIF{FederationRuleID: s("federation_rule_id"), OrganizationID: s("organization_id"),
		ServiceAccountID: s("service_account_id"), WorkspaceID: s("workspace_id"), IdentityTokenFile: s("identity_token_file")}
}

type Deployment struct {
	ID               string
	Provider         *Provider
	ModelName        string
	UpstreamName     string
	APIFlavor        string // openai | anthropic
	Priority         int
	CatalogModelID   string
	InputPer1M       *float64 // custom price override
	OutputPer1M      *float64
	CachedInputPer1M *float64 // optional; unset bills cache reads at the input rate
	Region           string   // gateways in a group with this region try it first
	TimeoutMS        *int     // wait for response headers before failing over; nil = default
	Weight           int      // share inside its tier under the weighted strategy; 0 is fallback only
}

// Routing is how requests for one model name are spread over its backends.
type Routing struct {
	Strategy    string // cheapest | weighted | least_busy | fastest
	Failover    bool
	MaxAttempts int // 0: no cap
}

// DefaultRouting is today's behaviour, used for a model with no routing row.
var DefaultRouting = Routing{Strategy: "cheapest", Failover: true}

func (r Routing) IsDefault() bool { return r == DefaultRouting }

// GatewayGroup is a set of data-plane gateways sharing a join token. It
// decides who may use them, which region they prefer and what telemetry may
// leave them; limits and budgets stay on keys, users and teams.
type GatewayGroup struct {
	ID           string
	Name         string
	Region       string
	StrictRegion bool            // only deployments in Region, no fallback to others
	AllowedTeams map[string]bool // nil = every team
	DataRule     string          // inherit | no_content | no_export
}

type Price struct {
	InputPer1M       float64
	OutputPer1M      float64
	CachedInputPer1M *float64
	// Above LongPromptTokens prompt tokens every rate is multiplied. 0 = no tier.
	LongPromptTokens     int
	LongPromptMultiplier float64
}

type Issuer struct {
	ID        string
	Type      string // entra | gcp
	IssuerURL string
	Audience  string
	// claim mapping
	EmailClaim     string
	Match          map[string]string
	MapToTeam      string
	AutoCreateUser bool
}

// Spend is the cached current-period spend per scope, refreshed with the snapshot.
type Spend struct {
	USD float64
}

type Snapshot struct {
	Version int64
	// Epoch names the database the version counts in: it changes when the
	// database is restored or replaced, where the version can go backwards.
	// Empty when Postgres won't say.
	Epoch string
	// EpochID is the part of Epoch kept in settings (store.NewConfigEpoch).
	EpochID            string
	KeysByHash         map[[32]byte]*Key
	UsersByID          map[string]*User
	UsersByEmail       map[string]*User
	TeamsByID          map[string]*Team
	DeploymentsByModel map[string][]*Deployment // sorted by priority asc
	Prices             map[string]Price         // catalog model_id -> price
	Routing            map[string]Routing       // by model name; only models with enabled deployments
	Issuers            []*Issuer
	// Spend holds current-period spend keyed by "key:"+id / "user:"+id / "team:"+id.
	Spend map[string]Spend
	// SpendAt is when Spend was read from Postgres.
	SpendAt       time.Time
	Telemetry     Telemetry
	GatewayGroups map[string]*GatewayGroup
	Destinations  []*Destination // by name
}

// Holder is the atomic snapshot pointer the hot path reads through.
type Holder struct {
	p atomic.Pointer[Snapshot]
	// changed is closed, and replaced, on every Set.
	changed atomic.Pointer[chan struct{}]
	// For /metrics: when the snapshot in use was built, how long that took,
	// and how many rebuilds have failed.
	builtAt, buildNanos, failures atomic.Int64
}

func (h *Holder) Get() *Snapshot { return h.p.Load() }

func (h *Holder) Set(s *Snapshot) {
	h.p.Store(s)
	h.builtAt.Store(time.Now().UnixNano())
	next := make(chan struct{})
	if old := h.changed.Swap(&next); old != nil {
		close(*old)
	}
}

// Changed returns a channel that is closed at the next Set. Take it before
// reading the snapshot you will wait on, or a Set in between is missed.
func (h *Holder) Changed() <-chan struct{} {
	for {
		if c := h.changed.Load(); c != nil {
			return *c
		}
		first := make(chan struct{})
		if h.changed.CompareAndSwap(nil, &first) {
			return first
		}
	}
}

// Built records how long the latest rebuild took; Failed counts one that failed.
func (h *Holder) Built(took time.Duration) { h.buildNanos.Store(int64(took)) }
func (h *Holder) Failed()                  { h.failures.Add(1) }

// Age is how long ago the snapshot in use was built; LastBuild how long that
// took. Both are zero before the first Set.
func (h *Holder) Age() time.Duration {
	at := h.builtAt.Load()
	if at == 0 {
		return 0
	}
	return time.Since(time.Unix(0, at))
}
func (h *Holder) LastBuild() time.Duration { return time.Duration(h.buildNanos.Load()) }
func (h *Holder) Failures() int64          { return h.failures.Load() }

// Rate is a deployment's list price per 1M tokens (input + output), used to
// order backends that share a priority so the cheaper one is tried first.
// ok is false when nothing prices it, which sorts last: an unknown cost must
// not beat a known one.
func (s *Snapshot) Rate(d *Deployment) (rate float64, ok bool) {
	switch {
	case d.InputPer1M != nil && d.OutputPer1M != nil:
		return *d.InputPer1M + *d.OutputPer1M, true
	case d.CatalogModelID != "":
		if p, found := s.Prices[d.CatalogModelID]; found {
			return p.InputPer1M + p.OutputPer1M, true
		}
	}
	return 0, false
}

// SortDeployments fixes the routing order per model: priority first, then
// price (cheapest first, unpriced last), then name so the order is stable.
func (s *Snapshot) SortDeployments() {
	for _, ds := range s.DeploymentsByModel {
		sort.SliceStable(ds, func(i, j int) bool {
			a, b := ds[i], ds[j]
			if a.Priority != b.Priority {
				return a.Priority < b.Priority
			}
			ra, oka := s.Rate(a)
			rb, okb := s.Rate(b)
			if oka != okb {
				return oka
			}
			if oka && ra != rb {
				return ra < rb
			}
			return a.UpstreamName < b.UpstreamName
		})
	}
}

// ModelNames returns the distinct model names a client can send as they are,
// for /v1/models and model pickers. Patterns are left out: "claude-*" is not a
// model id, and a client that sent it would reach no upstream model.
func (s *Snapshot) ModelNames() []string {
	names := make([]string, 0, len(s.DeploymentsByModel))
	for name := range s.DeploymentsByModel {
		if !IsPattern(name) {
			names = append(names, name)
		}
	}
	return names
}

// IsPattern reports whether a model name is a prefix pattern such as "claude-*".
func IsPattern(name string) bool { return strings.HasSuffix(name, "*") }

// Resolve returns the model a requested name maps to and its backends in
// routing order. An exact name wins; otherwise the longest pattern whose prefix
// matches, so "claude-*" serves Claude models that did not exist when it was
// added. A pattern backend whose upstream name also ends in "*" is sent the
// rest of the requested name, on a per-request copy: snapshot rows are shared
// by every request in flight.
func (s *Snapshot) Resolve(name string) (string, []*Deployment) {
	if IsPattern(name) {
		return name, nil
	}
	best := s.modelFor(name)
	if best == "" {
		return name, nil
	}
	ds := s.DeploymentsByModel[best]
	if best == name {
		return name, ds
	}
	rest := name[len(best)-1:]
	out, copied := ds, false
	for i, d := range ds {
		if !IsPattern(d.UpstreamName) {
			continue
		}
		up := strings.TrimSuffix(d.UpstreamName, "*") + rest
		// Azure puts the upstream name in a URL path segment, sent with the
		// gateway's own credential: it must never become a dot segment.
		if up == "." || up == ".." {
			return name, nil
		}
		if !copied {
			out, copied = append([]*Deployment(nil), ds...), true
		}
		dd := *d
		dd.UpstreamName = up
		out[i] = &dd
	}
	return best, out
}

// modelFor is the model name a requested name resolves to: an exact name, else
// the longest pattern whose prefix matches; "" for none.
func (s *Snapshot) modelFor(name string) string {
	if IsPattern(name) {
		return ""
	}
	if len(s.DeploymentsByModel[name]) > 0 {
		return name
	}
	// ponytail: scans every model name on an exact miss, well under a microsecond
	// for hundreds of names; precompute the patterns in SortDeployments if that grows.
	best := ""
	for p := range s.DeploymentsByModel {
		if IsPattern(p) && len(p) > len(best) && strings.HasPrefix(name, p[:len(p)-1]) {
			best = p
		}
	}
	return best
}

// RoutingFor is the routing of the model a requested name resolves to, found
// the way Resolve finds it; DefaultRouting when there is no row.
func (s *Snapshot) RoutingFor(requested string) Routing {
	if r, ok := s.Routing[s.modelFor(requested)]; ok {
		return r
	}
	return DefaultRouting
}

// CallerCredentialOnly reports whether every backend for name forwards the
// caller's own upstream token (oauth_passthrough). Such a model only works for
// a client that sends that token — Claude Code on a subscription — so pickers
// for callers without one (the Playground, workspace agents, keys sent in
// Authorization) hide it instead of offering a request that can only 400.
func (s *Snapshot) CallerCredentialOnly(name string) bool {
	ds := s.DeploymentsByModel[name]
	if len(ds) == 0 {
		return false
	}
	for _, d := range ds {
		if d.Provider == nil || d.Provider.AuthMode != "oauth_passthrough" {
			return false
		}
	}
	return true
}
