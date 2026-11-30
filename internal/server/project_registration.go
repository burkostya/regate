package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"strings"

	"github.com/burkostya/regate/internal/config"
)

func projectPathIDs(path string) (namespace, project string, ok bool) {
	namespace, project, paired := strings.Cut(path, "/")
	return namespace, project, paired && config.ValidProjectID(namespace) && config.ValidProjectID(project)
}

func projectBackendDigest(upstream config.Upstream) string {
	return projectSHA256(upstream.URL + "\x00" + upstream.TLSSPKISHA256)
}

func projectSHA256(value string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

type projectUpstreamKey struct{}

func projectExecutionConfig(ctx context.Context, cfg *config.Config) *config.Config {
	upstream, ok := ctx.Value(projectUpstreamKey{}).(config.Upstream)
	if !ok {
		return cfg
	}
	derived := *cfg
	derived.Upstreams = maps.Clone(cfg.Upstreams)
	derived.Upstreams[upstream.Name] = upstream
	return &derived
}

func (s *Service) authorizeRegisteredProject(w http.ResponseWriter, r *http.Request, ep *inboundEndpoint, project string) *http.Request {
	w.Header().Set("Cache-Control", "no-store")
	slot := ep.config.Surfaces[ep.surface]
	upstream, err := ep.config.ProjectUpstream(slot, project)
	if err != nil {
		http.NotFound(w, r)
		return nil
	}
	token := bearer(r)
	if len(r.Header.Values("Authorization")) != 1 || !validProjectHex(token, 64) ||
		constantTimeEq(token, AdminToken()) || constantTimeEq(token, os.Getenv("REGATE_PUBLIC_TOKEN")) ||
		constantTimeEq(token, os.Getenv(slot.RegistrarTokenEnv)) || constantTimeEq(token, os.Getenv(upstream.AuthEnv)) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil
	}
	projectKey := slot.Name + "/" + project
	registration, err := s.Store.ProjectRegistration(r.Context(), projectKey)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !constantTimeEq(projectSHA256(token), registration.ClientSHA256)) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil
	}
	if err != nil || registration.BackendSHA256 != projectBackendDigest(upstream) {
		http.Error(w, "project backend unavailable", http.StatusServiceUnavailable)
		return nil
	}
	lease, err := s.Store.ProjectLease(r.Context(), projectKey, *ep.revision)
	if err != nil || !lease.Active {
		http.Error(w, "project backend unavailable", http.StatusServiceUnavailable)
		return nil
	}
	return r.WithContext(context.WithValue(r.Context(), projectUpstreamKey{}, upstream))
}
