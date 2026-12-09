package snapshot

import "testing"

func TestRoutingFor(t *testing.T) {
	dep := func(model string) []*Deployment {
		return []*Deployment{{ID: "d-" + model, ModelName: model, UpstreamName: model}}
	}
	weighted := Routing{Strategy: "weighted", Failover: true}
	capped := Routing{Strategy: "fastest", Failover: false, MaxAttempts: 2}
	s := &Snapshot{
		DeploymentsByModel: map[string][]*Deployment{
			"gpt-4o": dep("gpt-4o"), "claude-*": dep("claude-*"), "claude-opus-*": dep("claude-opus-*"), "plain": dep("plain"),
		},
		Routing: map[string]Routing{"gpt-4o": weighted, "claude-*": capped, "claude-opus-*": weighted},
	}
	for req, want := range map[string]Routing{
		"gpt-4o":          weighted,       // exact name
		"claude-haiku-9":  capped,         // pattern
		"claude-opus-7":   weighted,       // the longest prefix wins
		"plain":           DefaultRouting, // a model with no row
		"unknown":         DefaultRouting, // no model at all
		"claude-*":        DefaultRouting, // a pattern is not a model id, as in Resolve
		"gpt-4o-mini":     DefaultRouting, // not a prefix match: only patterns match by prefix
		"claude-opus-7.1": weighted,
	} {
		if got := s.RoutingFor(req); got != want {
			t.Errorf("RoutingFor(%q) = %+v, want %+v", req, got, want)
		}
	}
	if !DefaultRouting.IsDefault() || weighted.IsDefault() || (Routing{Strategy: "cheapest", Failover: true, MaxAttempts: 1}).IsDefault() {
		t.Error("IsDefault")
	}
	// A snapshot built without routing is still safe to ask.
	if got := (&Snapshot{}).RoutingFor("x"); got != DefaultRouting {
		t.Errorf("empty snapshot: %+v", got)
	}
}
