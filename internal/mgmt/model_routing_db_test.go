package mgmt

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// The routing API and the weight column, on a disposable database:
//
//	LLMR_TEST_DATABASE_URL=postgres://... go test ./internal/mgmt
func TestModelRoutingAPI(t *testing.T) {
	e := newAccessEnv(t)
	provider := uuid.NewString()
	e.exec(`INSERT INTO providers (id, name, type, base_url, auth_mode) VALUES ($1,$2,'openai_compatible','http://x.invalid','none')`,
		provider, "routing-"+e.run)
	model := "route-" + e.run
	renamed := "renamed-" + e.run
	t.Cleanup(func() {
		e.st.Pool.Exec(e.ctx, `DELETE FROM model_routing WHERE model_name IN ($1,$2)`, model, renamed)
		e.st.Pool.Exec(e.ctx, `DELETE FROM model_deployments WHERE provider_id=$1`, provider)
		e.st.Pool.Exec(e.ctx, `DELETE FROM providers WHERE id=$1`, provider)
	})

	deploy := func(body string) (int, string) {
		w := e.do("POST", "/api/deployments", body, "admin")
		var out struct{ ID string }
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.ID
	}
	n := 0
	base := func() string {
		n++
		return `"provider_id":"` + provider + `","model_name":"` + model + `","upstream_name":"u` + strconv.Itoa(n) + `"`
	}
	if code, _ := deploy(`{` + base() + `,"weight":1001}`); code != 400 {
		t.Errorf("weight 1001: %d, want 400", code)
	}
	if code, _ := deploy(`{` + base() + `,"weight":-1}`); code != 400 {
		t.Errorf("weight -1: %d, want 400", code)
	}
	code, first := deploy(`{` + base() + `}`)
	if code != 201 {
		t.Fatalf("create: %d", code)
	}
	code, second := deploy(`{` + base() + `,"weight":0}`)
	if code != 201 {
		t.Fatalf("create with weight 0: %d", code)
	}

	weights := func() map[string]float64 {
		t.Helper()
		w := e.do("GET", "/api/deployments", "", "admin")
		var rows []map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
			t.Fatal(err)
		}
		out := map[string]float64{}
		for _, r := range rows {
			if wt, ok := r["weight"].(float64); ok {
				out[r["id"].(string)] = wt
			}
		}
		return out
	}
	if w := weights(); w[first] != 1 || w[second] != 0 {
		t.Errorf("weights after create: %v (default 1, explicit 0)", w)
	}
	if w := e.do("PATCH", "/api/deployments/"+first, `{"weight":70}`, "admin"); w.Code != 204 {
		t.Fatalf("patch weight: %d %s", w.Code, w.Body)
	}
	if w := weights(); w[first] != 70 {
		t.Errorf("weight after patch: %v", w)
	}
	if w := e.do("PATCH", "/api/deployments/"+first, `{"weight":1001}`, "admin"); w.Code != 400 {
		t.Errorf("patch weight 1001: %d, want 400", w.Code)
	}

	put := func(body string, as any) (int, string) {
		w := e.do("PUT", "/api/model-routing", body, as)
		return w.Code, w.Body.String()
	}
	for name, body := range map[string]string{
		"empty name":       `{"model_name":"","strategy":"weighted"}`,
		"no such model":    `{"model_name":"nope-` + e.run + `","strategy":"weighted"}`,
		"unknown strategy": `{"model_name":"` + model + `","strategy":"random"}`,
		"zero attempts":    `{"model_name":"` + model + `","max_attempts":0}`,
		"negative":         `{"model_name":"` + model + `","max_attempts":-2}`,
	} {
		if code, msg := put(body, "admin"); code != 400 || strings.TrimSpace(msg) == "" {
			t.Errorf("%s: %d %s, want 400 with a message", name, code, msg)
		}
	}
	member := e.user("member")
	if code, _ := put(`{"model_name":"`+model+`"}`, e.signIn(member)); code != 403 {
		t.Errorf("non-admin PUT: %d, want 403", code)
	}
	if w := e.do("GET", "/api/model-routing", "", e.signIn(member)); w.Code != 403 {
		t.Errorf("non-admin GET: %d, want 403", w.Code)
	}
	if code, _ := put(`{"model_name":"`+model+`"}`, nil); code != 401 {
		t.Errorf("anonymous PUT: %d, want 401", code)
	}

	// Omitted fields take their defaults.
	code, body := put(`{"model_name":"`+model+`"}`, "admin")
	var row map[string]any
	json.Unmarshal([]byte(body), &row)
	if code != 200 || row["strategy"] != "cheapest" || row["failover"] != true || row["max_attempts"] != nil {
		t.Errorf("defaults: %d %s", code, body)
	}
	code, body = put(`{"model_name":"`+model+`","strategy":"weighted","failover":false,"max_attempts":3}`, "admin")
	row = nil
	json.Unmarshal([]byte(body), &row)
	if code != 200 || row["strategy"] != "weighted" || row["failover"] != false || row["max_attempts"] != float64(3) {
		t.Errorf("upsert: %d %s", code, body)
	}
	list := func() map[string]map[string]any {
		t.Helper()
		w := e.do("GET", "/api/model-routing", "", "admin")
		if w.Code != 200 {
			t.Fatalf("GET: %d %s", w.Code, w.Body)
		}
		var rows []map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
			t.Fatal(err)
		}
		out := map[string]map[string]any{}
		for _, r := range rows {
			out[r["model_name"].(string)] = r
		}
		return out
	}
	if r := list()[model]; r == nil || r["strategy"] != "weighted" || r["failover"] != false || r["max_attempts"] != float64(3) {
		t.Errorf("listed: %v", r)
	}
	// A null cap clears it.
	put(`{"model_name":"`+model+`","strategy":"fastest","max_attempts":null}`, "admin")
	if r := list()[model]; r == nil || r["strategy"] != "fastest" || r["max_attempts"] != nil || r["failover"] != true {
		t.Errorf("after clearing the cap: %v", r)
	}

	// Deleting one of two deployments keeps the row; the last one takes it.
	if w := e.do("DELETE", "/api/deployments/"+second, "", "admin"); w.Code != 204 {
		t.Fatalf("delete: %d", w.Code)
	}
	if list()[model] == nil {
		t.Error("routing row dropped while a deployment still has the name")
	}
	if w := e.do("DELETE", "/api/deployments/"+first, "", "admin"); w.Code != 204 {
		t.Fatalf("delete: %d", w.Code)
	}
	if list()[model] != nil {
		t.Error("routing row stayed after the last deployment of the name was deleted")
	}

	// A rename takes the row with the old name.
	code, id := deploy(`{"provider_id":"` + provider + `","model_name":"` + model + `","upstream_name":"u9"}`)
	if code != 201 {
		t.Fatalf("create: %d", code)
	}
	put(`{"model_name":"`+model+`","strategy":"least_busy"}`, "admin")
	if list()[model] == nil {
		t.Fatal("routing row not stored")
	}
	if w := e.do("PATCH", "/api/deployments/"+id, `{"model_name":"`+renamed+`"}`, "admin"); w.Code != 204 {
		t.Fatalf("rename: %d %s", w.Code, w.Body)
	}
	if list()[model] != nil {
		t.Error("routing row stayed after its model name was renamed away")
	}

	// Deleting the provider takes its deployments, and their routing rows.
	put(`{"model_name":"`+renamed+`","strategy":"weighted","failover":false}`, "admin")
	if list()[renamed] == nil {
		t.Fatal("routing row not stored")
	}
	if w := e.do("DELETE", "/api/providers/"+provider, "", "admin"); w.Code != 204 {
		t.Fatalf("delete provider: %d %s", w.Code, w.Body)
	}
	if list()[renamed] != nil {
		t.Error("routing row stayed after its provider, and with it its last deployment, was deleted")
	}
	if w := e.do("PUT", "/api/model-routing", `{"model_name":"`+renamed+`","strategy":"weighted"}`, "admin"); w.Code != 400 {
		t.Errorf("routing for a model without a deployment: %d, want 400", w.Code)
	}
}
