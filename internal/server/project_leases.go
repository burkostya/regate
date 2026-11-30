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
	project := strings.TrimPrefix(r.URL.Path, projectLeasePrefix)
	if !config.ValidProjectID(project) || r.URL.EscapedPath() != projectLeasePrefix+project {
		http.NotFound(w, r)
		return
	}
	cfg, rev := s.Current()
	slot := cfg.Surfaces[project]
	if !slot.IsProjectSlot() || !projectTokenMatches(r, slot.RegistrarTokenEnv, slot.BearerTokenEnv) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="Regate project registrar"`)
		http.Error(w, "project registrar authentication required", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		lease, err := s.Store.ProjectLease(r.Context(), project, rev.ID)
		if err != nil {
			http.Error(w, "project lease unavailable", http.StatusServiceUnavailable)
			return
		}
		reply(w, http.StatusOK, lease)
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
	fields, ok := readProjectLeaseBody(r.Body)
	if !ok {
		http.Error(w, "expected a nonnegative generation and a 32-digit hex instance", http.StatusBadRequest)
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
	lease, err := s.Store.ChangeProjectLease(r.Context(), project, rev.ID, fields.instance, fields.generation, action)
	switch {
	case errors.Is(err, storage.ErrProjectLeaseConflict):
		http.Error(w, "project lease generation conflict", http.StatusConflict)
	case err != nil:
		http.Error(w, "project lease unavailable", http.StatusServiceUnavailable)
	default:
		reply(w, http.StatusOK, lease)
	}
}

type projectLeaseFields struct {
	instance   string
	generation int64
}

func readProjectLeaseBody(body io.Reader) (projectLeaseFields, bool) {
	const maxBytes = 1024
	var fields projectLeaseFields
	raw, err := io.ReadAll(io.LimitReader(body, maxBytes+1))
	if err != nil || len(raw) > maxBytes || checkUniqueJSONKeys(raw) != nil {
		return fields, false
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || len(object) != 2 {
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
