package server

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/burkostya/regate/internal/config"
	"github.com/burkostya/regate/internal/storage"
)

const projectLeasePrefix = "/registrar/v1/projects/"

func (s *Service) authorizeSurface(r *http.Request, surface config.Surface) bool {
	if surface.IsProjectSlot() {
		return projectTokenMatches(r, surface.BearerTokenEnv, surface.RegistrarTokenEnv)
	}
	return s.authorize(r, false)
}

func projectTokenMatches(r *http.Request, env, otherEnv string) bool {
	token := bearer(r)
	return len(r.Header.Values("Authorization")) == 1 && validProjectHex(token, 64) &&
		!constantTimeEq(token, AdminToken()) && !constantTimeEq(token, os.Getenv("REGATE_PUBLIC_TOKEN")) &&
		!constantTimeEq(token, os.Getenv(otherEnv)) && constantTimeEq(token, os.Getenv(env))
}

func validProjectHex(value string, length int) bool {
	if len(value) != length || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func (s *Service) projectLease(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	projectKey := strings.TrimPrefix(r.URL.Path, projectLeasePrefix)
	namespace, project, namespaced := projectPathIDs(projectKey)
	if r.URL.EscapedPath() != projectLeasePrefix+projectKey || (!namespaced && !config.ValidProjectID(projectKey)) {
		http.NotFound(w, r)
		return
	}
	cfg, rev := s.Current()
	slot := cfg.Surfaces[projectKey]
	otherEnv := slot.BearerTokenEnv
	mcpPath := ""
	var registration storage.ProjectRegistration
	if namespaced {
		slot = cfg.Surfaces[namespace]
		upstream, err := cfg.ProjectUpstream(slot, project)
		if err == nil {
			mcpPath = slot.Path + "/" + project
			otherEnv = upstream.AuthEnv
			registration.BackendSHA256 = projectBackendDigest(upstream)
		}
	}
	if !slot.IsProjectSlot() || slot.ProjectTemplate != namespaced || (namespaced && mcpPath == "") ||
		!projectTokenMatches(r, slot.RegistrarTokenEnv, otherEnv) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="Regate project registrar"`)
		http.Error(w, "project registrar authentication required", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		lease, err := s.Store.ProjectLease(r.Context(), projectKey, rev.ID)
		if err != nil {
			http.Error(w, "project lease unavailable", http.StatusServiceUnavailable)
			return
		}
		if namespaced && lease.Generation > 0 {
			binding, err := s.Store.ProjectRegistration(r.Context(), projectKey)
			if err != nil {
				http.Error(w, "project registration unavailable", http.StatusServiceUnavailable)
				return
			}
			if binding.BackendSHA256 != registration.BackendSHA256 {
				http.Error(w, "project broker identity changed", http.StatusConflict)
				return
			}
		}
		reply(w, http.StatusOK, projectLeaseResponse{ProjectLease: lease, MCPPath: mcpPath})
		return
	}
	var action storage.ProjectLeaseAction
	switch r.Method {
	case http.MethodPut:
		action = storage.AcquireProjectLease
	case http.MethodPost:
		action = storage.RenewProjectLease
	case http.MethodDelete:
		action = storage.ReleaseProjectLease
	default:
		w.Header().Set("Allow", "GET, PUT, POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	withClient := namespaced && action == storage.AcquireProjectLease
	fields, ok := readProjectLeaseBody(r.Body, withClient)
	if !ok {
		message := "expected a nonnegative generation and a 32-digit hex instance"
		if withClient {
			message += " and a lowercase client_token_sha256 digest"
		}
		http.Error(w, message, http.StatusBadRequest)
		return
	}
	// A configuration activation cannot interleave with a mutation authorized
	// against an older slot. Reading the request body happens outside the lock.
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.rev.ID != rev.ID {
		http.Error(w, "project configuration changed", http.StatusConflict)
		return
	}
	var lease storage.ProjectLease
	var err error
	if namespaced {
		registration.ClientSHA256 = fields.clientSHA256
		lease, err = s.Store.ChangeRegisteredProjectLease(r.Context(), projectKey, rev.ID, fields.instance, fields.generation, action, registration)
	} else {
		lease, err = s.Store.ChangeProjectLease(r.Context(), projectKey, rev.ID, fields.instance, fields.generation, action)
	}
	switch {
	case errors.Is(err, storage.ErrProjectLeaseConflict):
		http.Error(w, "project lease generation conflict", http.StatusConflict)
	case err != nil:
		http.Error(w, "project lease unavailable", http.StatusServiceUnavailable)
	default:
		reply(w, http.StatusOK, projectLeaseResponse{ProjectLease: lease, MCPPath: mcpPath})
	}
}

type projectLeaseResponse struct {
	storage.ProjectLease
	MCPPath string `json:"mcp_path,omitempty"`
}

type projectLeaseFields struct {
	clientSHA256 string
	instance     string
	generation   int64
}

func readProjectLeaseBody(body io.Reader, withClient bool) (projectLeaseFields, bool) {
	const maxBytes = 1024
	var fields projectLeaseFields
	raw, err := io.ReadAll(io.LimitReader(body, maxBytes+1))
	if err != nil || len(raw) > maxBytes || checkUniqueJSONKeys(raw) != nil {
		return fields, false
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return fields, false
	}
	if withClient {
		if len(object) != 3 || json.Unmarshal(object["client_token_sha256"], &fields.clientSHA256) != nil ||
			!validProjectHex(fields.clientSHA256, 64) {
			return fields, false
		}
	} else if len(object) != 2 {
		return fields, false
	}
	var generation *int64
	if json.Unmarshal(object["generation"], &generation) != nil || generation == nil || *generation < 0 ||
		json.Unmarshal(object["instance"], &fields.instance) != nil || !validProjectHex(fields.instance, 32) {
		return fields, false
	}
	fields.generation = *generation
	return fields, true
}
