package mgmt

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/google/uuid"
)

const orphanRoutingSQL = `DELETE FROM model_routing mr
	WHERE NOT EXISTS (SELECT 1 FROM model_deployments d WHERE d.model_name = mr.model_name)`

// dropOrphanRouting removes routing rows whose model name no deployment has
// any more, after a rename. The change it follows is already stored, so a
// failure here is logged and not returned: a model added later under that
// name would otherwise be the only one to notice.
func (m *Server) dropOrphanRouting(ctx context.Context) {
	if _, err := m.Store.Pool.Exec(ctx, orphanRoutingSQL); err != nil {
		slog.Warn("model routing: removing settings of models that are gone", "err", err)
	}
}

// deleteWithRouting deletes one row of `table` (model_deployments, or
// providers, whose deployments go with it) and, in the same transaction, the
// routing settings of model names left without a deployment.
func (m *Server) deleteWithRouting(table string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			httpError(w, http.StatusBadRequest, "invalid id")
			return
		}
		tx, err := m.Store.Pool.Begin(r.Context())
		if err != nil {
			httpError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer tx.Rollback(context.WithoutCancel(r.Context()))
		tag, err := tx.Exec(r.Context(), `DELETE FROM `+table+` WHERE id=$1`, id)
		if err == nil && tag.RowsAffected() == 0 {
			httpError(w, http.StatusNotFound, "not found")
			return
		}
		if err == nil {
			_, err = tx.Exec(r.Context(), orphanRoutingSQL)
		}
		if err == nil {
			err = tx.Commit(r.Context())
		}
		if err != nil {
			httpError(w, http.StatusInternalServerError, err.Error())
			return
		}
		m.bump(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}
}

func (m *Server) deleteProvider(w http.ResponseWriter, r *http.Request) {
	m.deleteWithRouting("providers")(w, r)
}

func (m *Server) patchDeployment(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid id")
		return
	}
	fields, ok := decodeFields(w, r)
	if !ok || !m.applyPatch(w, r, "model_deployments", id, deploymentPatchCols, fields) {
		return
	}
	if _, renamed := fields["model_name"]; renamed {
		m.dropOrphanRouting(r.Context())
	}
	m.bump(r.Context())
	w.WriteHeader(http.StatusNoContent)
}

func (m *Server) deleteDeployment(w http.ResponseWriter, r *http.Request) {
	m.deleteWithRouting("model_deployments")(w, r)
}

func (m *Server) listModelRouting(w http.ResponseWriter, r *http.Request) {
	m.list(w, r, `SELECT model_name, strategy, failover, max_attempts FROM model_routing ORDER BY model_name`)
}

func (m *Server) putModelRouting(w http.ResponseWriter, r *http.Request) {
	req, ok := decode[struct {
		ModelName   string `json:"model_name"`
		Strategy    string `json:"strategy"`
		Failover    *bool  `json:"failover"`
		MaxAttempts *int   `json:"max_attempts"`
	}](w, r)
	if !ok {
		return
	}
	if req.Strategy == "" {
		req.Strategy = "cheapest"
	}
	switch req.Strategy {
	case "cheapest", "weighted", "least_busy", "fastest":
	default:
		httpError(w, http.StatusBadRequest, "strategy must be cheapest, weighted, least_busy or fastest")
		return
	}
	if req.MaxAttempts != nil && *req.MaxAttempts < 1 {
		httpError(w, http.StatusBadRequest, "max_attempts must be at least 1, or null for no cap")
		return
	}
	failover := true
	if req.Failover != nil {
		failover = *req.Failover
	}
	// One statement, so a model whose last deployment is being deleted is
	// not given settings that outlive it.
	tag, err := m.Store.Pool.Exec(r.Context(), `
		INSERT INTO model_routing (model_name, strategy, failover, max_attempts)
		SELECT $1::text, $2::text, $3::boolean, $4::int
		WHERE EXISTS (SELECT 1 FROM model_deployments WHERE model_name = $1::text)
		ON CONFLICT (model_name) DO UPDATE SET strategy = EXCLUDED.strategy, failover = EXCLUDED.failover,
			max_attempts = EXCLUDED.max_attempts, updated_at = now()`,
		req.ModelName, req.Strategy, failover, req.MaxAttempts)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if tag.RowsAffected() == 0 {
		httpError(w, http.StatusBadRequest, "model_name must name a model with at least one deployment")
		return
	}
	auditTarget(r, "model_routing", req.ModelName)
	m.bump(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"model_name": req.ModelName, "strategy": req.Strategy, "failover": failover, "max_attempts": req.MaxAttempts,
	})
}
