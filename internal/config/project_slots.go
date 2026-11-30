package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const ProjectMCPPrefix = "/mcp/onto/"

var projectIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func ValidProjectID(id string) bool { return projectIDPattern.MatchString(id) }

func (s Surface) IsProjectSlot() bool { return s.RegistrarTokenEnv != "" }

func (c *Config) validateProjectSlots() error {
	for name, upstream := range c.Upstreams {
		if upstream.TLSSPKISHA256 != "" && !validPinnedLoopback(upstream) {
			return fmt.Errorf("upstream %s: tls_spki_sha256 requires a lowercase SHA-256 digest and a fixed HTTPS loopback URL", name)
		}
		if upstream.TLSSPKISHA256 != "" && upstream.OAuthExchange != "" {
			return fmt.Errorf("upstream %s: pinned loopback upstreams do not support OAuth exchange", name)
		}
	}
	refs := map[string]bool{"REGATE_ADMIN_TOKEN": true, "REGATE_PUBLIC_TOKEN": true}
	ports := map[string]bool{}
	pins := map[string]bool{}
	for name, surface := range c.Surfaces {
		if surface.ProjectTemplate && !surface.IsProjectSlot() {
			return fmt.Errorf("surface %s: project template requires registrar_token_env", name)
		}
		if !surface.IsProjectSlot() {
			continue
		}
		if !ValidProjectID(name) || surface.Path != ProjectMCPPrefix+name {
			return fmt.Errorf("surface %s: project slot path must be /mcp/onto/<surface name> with a valid project ID", name)
		}
		if surface.Upstream != "" || surface.DeriveRules {
			return fmt.Errorf("surface %s: project slots require a curated tool catalog", name)
		}
		if surface.ProjectTemplate {
			if surface.Auth != "" || surface.BearerTokenEnv != "" || surface.OAuth != "" || len(surface.RequiredScopes) != 0 {
				return fmt.Errorf("surface %s: project template uses a registered per-project bearer", name)
			}
			for _, other := range c.Surfaces {
				if strings.HasPrefix(other.Path, surface.Path+"/") {
					return fmt.Errorf("surface %s: path overlaps project template %s", other.Name, name)
				}
			}
		} else if surface.OAuth == "" {
			if surface.Auth != "bearer" || surface.BearerTokenEnv == "" {
				return fmt.Errorf("surface %s: project slot requires bearer authorization or oauth", name)
			}
		} else if surface.Auth != "" || surface.BearerTokenEnv != "" || !containsScope(surface.RequiredScopes, "onto:"+name) {
			return fmt.Errorf("surface %s: OAuth project slot requires scope onto:%s and excludes bearer settings", name, name)
		}
		if len(surface.Tools) == 0 || len(surface.Resources) != 0 || len(surface.Prompts) != 0 {
			return fmt.Errorf("surface %s: project slot requires direct tools only", name)
		}
		upstreamName, _, _ := strings.Cut(surface.Tools[0].Source, ".")
		for _, tool := range surface.Tools {
			source, _, ok := strings.Cut(tool.Source, ".")
			if surface.ProjectTemplate && len(tool.RequiredScopes) != 0 {
				return fmt.Errorf("surface %s: project template tools cannot require OAuth scopes", name)
			}
			if !ok || source != upstreamName || tool.Pipeline != "" {
				return fmt.Errorf("surface %s: project tools must use the same direct upstream", name)
			}
		}
		upstream := c.Upstreams[upstreamName]
		if upstream.TLSSPKISHA256 == "" || upstream.AuthEnv == "" {
			return fmt.Errorf("surface %s: project upstream requires tls_spki_sha256 and auth_env", name)
		}
		endpoint, _ := url.Parse(upstream.URL)
		if ports[endpoint.Port()] || pins[upstream.TLSSPKISHA256] {
			return fmt.Errorf("surface %s: project upstream port and TLS key must be unique", name)
		}
		ports[endpoint.Port()] = true
		pins[upstream.TLSSPKISHA256] = true
		for _, ref := range []string{surface.RegistrarTokenEnv, surface.BearerTokenEnv, upstream.AuthEnv} {
			if ref == "" {
				continue
			}
			if !safeEnvName(ref) || refs[ref] {
				return fmt.Errorf("surface %s: project credentials need distinct, valid environment references", name)
			}
			refs[ref] = true
		}
	}
	return nil
}

// ProjectUpstream derives a stable broker endpoint from operator-owned HCL.
// The project ID never supplies a network address or a TLS identity.
func (c *Config) ProjectUpstream(template Surface, project string) (Upstream, error) {
	if !template.ProjectTemplate || len(template.Tools) == 0 || !ValidProjectID(project) {
		return Upstream{}, fmt.Errorf("invalid project route")
	}
	upstreamName, _, _ := strings.Cut(template.Tools[0].Source, ".")
	upstream := c.Upstreams[upstreamName]
	endpoint, err := url.JoinPath(upstream.URL, template.Name, project)
	if err != nil {
		return Upstream{}, err
	}
	upstream.ProjectBrokerURL = upstream.URL
	upstream.URL = endpoint
	return upstream, nil
}

func validPinnedLoopback(upstream Upstream) bool {
	pin, err := hex.DecodeString(upstream.TLSSPKISHA256)
	if err != nil || len(pin) != sha256.Size || upstream.TLSSPKISHA256 != strings.ToLower(upstream.TLSSPKISHA256) {
		return false
	}
	u, err := url.Parse(upstream.URL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port > 0 && port <= 65535 && strconv.Itoa(port) == u.Port() &&
		(u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")
}
