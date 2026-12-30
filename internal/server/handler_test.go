package server

import (
	"net/http"

	"github.com/fgjcarlos/mcm/internal/acl"
)

// NewHandler returns the initial MCM HTTP handler with ACL endpoints enabled.
func NewHandler(store acl.Store) http.Handler {
	api := &aclAPI{store: store}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", api.handleLivez)
	mux.HandleFunc("GET /healthz", api.handleHealthz)
	mux.HandleFunc("GET /readyz", api.handleReadyz)
	mux.HandleFunc("GET /api/v1/acls", api.handleListRules)
	mux.HandleFunc("POST /api/v1/acls", api.handleCreateRule)
	mux.HandleFunc("PUT /api/v1/acls/{id}", api.handleUpdateRule)
	mux.HandleFunc("DELETE /api/v1/acls/{id}", api.handleDeleteRule)

	return mux
}

func (api *aclAPI) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}
