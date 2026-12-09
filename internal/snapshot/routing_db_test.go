package snapshot

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"

	"github.com/exitcodenihil/llm-router/internal/store"
)

// The builder loads routing rows and weights, and skips rows for names
// with no enabled deployment. It needs a disposable database:
//
//	LLMR_TEST_DATABASE_URL=postgres://... go test ./internal/snapshot
func TestBuildRouting(t *testing.T) {
	url := os.Getenv("LLMR_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("LLMR_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	st, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	run := uuid.NewString()[:8]
	live, off, gone := "live-"+run, "off-"+run, "gone-"+run
	prov := uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO providers (id, name, type, base_url, auth_mode) VALUES ($1,$2,'openai_compatible','http://x.invalid','none')`, prov, "p-"+run)
	t.Cleanup(func() {
		st.Pool.Exec(ctx, `DELETE FROM model_routing WHERE model_name IN ($1,$2,$3)`, live, off, gone)
		st.Pool.Exec(ctx, `DELETE FROM model_deployments WHERE provider_id=$1`, prov)
		st.Pool.Exec(ctx, `DELETE FROM providers WHERE id=$1`, prov)
	})
	dep := func(model string, weight int, enabled bool) {
		exec(`INSERT INTO model_deployments (id, provider_id, model_name, upstream_name, weight, enabled) VALUES ($1,$2,$3,$3,$4,$5)`,
			uuid.NewString(), prov, model, weight, enabled)
	}
	dep(live, 70, true)
	dep(off, 1, false) // only a disabled deployment
	exec(`INSERT INTO model_routing (model_name, strategy, failover, max_attempts) VALUES ($1,'weighted',false,3), ($2,'fastest',true,NULL), ($3,'weighted',true,NULL)`,
		live, off, gone)

	s, err := (&Builder{Pool: st.Pool, EncryptionKey: "test-encryption-key-0123456789"}).Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := s.Routing[live], (Routing{Strategy: "weighted", Failover: false, MaxAttempts: 3}); got != want {
		t.Errorf("Routing[%s] = %+v, want %+v", live, got, want)
	}
	for _, name := range []string{off, gone} {
		if _, ok := s.Routing[name]; ok {
			t.Errorf("a routing row for %s, which has no enabled deployment, was loaded", name)
		}
	}
	if ds := s.DeploymentsByModel[live]; len(ds) != 1 || ds[0].Weight != 70 {
		t.Errorf("deployments of %s: %+v", live, ds)
	}
	if got := s.RoutingFor(off); got != DefaultRouting {
		t.Errorf("RoutingFor(off) = %+v", got)
	}
}
