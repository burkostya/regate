package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/burkostya/regate/internal/config"
	"github.com/burkostya/regate/internal/storage"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func projectTemplateTestHCL(namespace, endpoint, pin string) string {
	source := projectTestHCL(namespace, endpoint, pin)
	return strings.Replace(source, "\n  auth = \"bearer\"\n  bearer_token_env = \"ONTO_"+
		strings.ToUpper(namespace)+"_CLIENT\"", "\n  project_template = true", 1)
}

func TestProjectRegistrationLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	clientA, clientB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	registrar, otherRegistrar := strings.Repeat("c", 64), strings.Repeat("d", 64)
	brokerToken := strings.Repeat("e", 64)
	admin := strings.Repeat("f", 64)
	t.Setenv("ONTO_WORKSPACE_REGISTRAR", registrar)
	t.Setenv("ONTO_OTHER_REGISTRAR", otherRegistrar)
	t.Setenv("ONTO_WORKSPACE_UPSTREAM", brokerToken)
	t.Setenv("REGATE_ADMIN_TOKEN", admin)
	t.Setenv("REGATE_PUBLIC_TOKEN", strings.Repeat("9", 64))

	cert, pin := projectTestCertificate(t)
	otherCert, otherPin := projectTestCertificate(t)
	graphA := filepath.Join(t.TempDir(), "first")
	graphB := filepath.Join(t.TempDir(), "second")
	const left = "/workspace/first"
	const right = "/workspace/second"
	startBroker := func(address string) *httptest.Server {
		mux := http.NewServeMux()
		mux.Handle("/mcp"+left, projectTestGraphHandler(graphA))
		mux.Handle("/mcp"+right, projectTestGraphHandler(graphB))
		return projectTestTLS(t, address, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if bearer(r) != brokerToken {
				t.Error("broker received incorrect bearer")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			mux.ServeHTTP(w, r)
		}))
	}
	broker := startBroker("")
	other := projectTestTLS(t, "", otherCert, http.NotFoundHandler())
	source := projectTemplateTestHCL("workspace", broker.URL, pin) + projectTemplateTestHCL("other", other.URL, otherPin)
	state := t.TempDir()
	svc, err := New(state, source)
	if err != nil {
		t.Fatal(err)
	}
	gateway := httptest.NewServer(svc.Handler())
	t.Cleanup(func() {
		gateway.Close()
		_ = svc.Store.Close()
	})

	request := func(method, path, token, body string, status int) projectLeaseResponse {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, gateway.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("%s %s: got %d, want %d", method, path, res.StatusCode, status)
		}
		var result projectLeaseResponse
		if status == http.StatusOK {
			if err := json.NewDecoder(res.Body).Decode(&result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	body := func(generation int64, instance, token string) string {
		fields := map[string]any{"generation": generation, "instance": instance}
		if token != "" {
			fields["client_token_sha256"] = fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
		}
		encoded, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	instanceA, instanceB := strings.Repeat("1", 32), strings.Repeat("2", 32)
	regA, regB := projectLeasePrefix+left[1:], projectLeasePrefix+right[1:]
	mcpA, mcpB := "/mcp/onto"+left, "/mcp/onto"+right

	request("GET", "/mcp/onto/workspace", clientA, "", http.StatusNotFound)
	request("GET", mcpA, clientA, "", http.StatusUnauthorized)
	request("GET", regA, admin, "", http.StatusUnauthorized)
	request("GET", regA, brokerToken, "", http.StatusUnauthorized)
	request("GET", regA, otherRegistrar, "", http.StatusUnauthorized)
	request("GET", projectLeasePrefix+"other/first", registrar, "", http.StatusUnauthorized)
	request("GET", "/api/status", registrar, "", http.StatusUnauthorized)
	request("PUT", regA, registrar, body(0, instanceA, ""), http.StatusBadRequest)
	request("PUT", regA, registrar, strings.TrimSuffix(body(0, instanceA, clientA), "}")+
		`,"upstream":"https://127.0.0.1:8000"}`, http.StatusBadRequest)
	request("PUT", regA, registrar, body(1, instanceA, clientB), http.StatusConflict)

	if result := request("GET", regA, registrar, "", http.StatusOK); result.Generation != 0 || result.Active || result.MCPPath != mcpA {
		t.Fatalf("new route: %+v", result)
	}
	first := request("PUT", regA, registrar, body(0, instanceA, clientA), http.StatusOK)
	if first.Generation != 1 || !first.Active || first.MCPPath != mcpA {
		t.Fatalf("first lease: %+v", first)
	}
	replay := request("PUT", regA, registrar, body(0, instanceA, clientA), http.StatusOK)
	if !replay.Expires.Equal(first.Expires) {
		t.Fatal("acquire replay extended the lease")
	}
	request("PUT", regB, registrar, body(0, instanceB, clientA), http.StatusConflict)
	second := request("PUT", regB, registrar, body(0, instanceB, clientB), http.StatusOK)
	if second.MCPPath != mcpB || !second.Active || second.Generation != 1 {
		t.Fatalf("second lease: %+v", second)
	}
	request("GET", mcpB, clientA, "", http.StatusUnauthorized)
	request("GET", mcpA, registrar, "", http.StatusUnauthorized)
	request("GET", "/mcp/onto/workspace/%66irst", clientA, "", http.StatusNotFound)

	if _, err := svc.Admin(ctx, "regate_run", map[string]any{
		"surface": "workspace", "tool": "write", "arguments": map[string]any{"value": "bare broker"},
	}); err == nil || !strings.Contains(err.Error(), "registered project route is required") {
		t.Fatalf("run without a registered project route: %v", err)
	}

	pi := projectTestSession(t, ctx, gateway.URL+mcpA, clientA)
	codex := projectTestSession(t, ctx, gateway.URL+mcpA, clientA)
	secondGraph := projectTestSession(t, ctx, gateway.URL+mcpB, clientB)
	writes := make(chan error, 2)
	write := func(session *sdk.ClientSession, value string) {
		result, err := session.CallTool(ctx, &sdk.CallToolParams{
			Name: "write", Arguments: map[string]any{"value": value},
		})
		if err == nil && result.IsError {
			err = fmt.Errorf("write failed: %+v", result)
		}
		writes <- err
	}
	go write(pi, "from-first")
	go write(secondGraph, "from-second")
	for range 2 {
		if err := <-writes; err != nil {
			t.Fatal(err)
		}
	}
	assertRead := func(session *sdk.ClientSession, want string) {
		t.Helper()
		result, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "read"})
		if err != nil || result.IsError || len(result.Content) != 1 {
			t.Fatalf("read: %+v, %v", result, err)
		}
		if content, ok := result.Content[0].(*sdk.TextContent); !ok || content.Text != want {
			t.Fatalf("read: %+v, want %s", result.Content, want)
		}
	}
	assertRead(codex, "from-first")
	assertRead(secondGraph, "from-second")
	effects := svc.Store.Effects()
	targets := map[string]bool{}
	for _, effect := range effects {
		if effect.Status != "confirmed" {
			t.Fatalf("write journal: %+v", effect)
		}
		targets[effect.TargetDigest] = true
	}
	if len(effects) != 2 || !targets[storage.TargetDigest("mcp", broker.URL+"/mcp"+left)] ||
		!targets[storage.TargetDigest("mcp", broker.URL+"/mcp"+right)] {
		t.Fatalf("unexpected journaled targets: %+v", effects)
	}

	request("DELETE", regA, registrar, body(1, instanceA, ""), http.StatusOK)
	request("GET", mcpA, clientA, "", http.StatusServiceUnavailable)
	assertRead(secondGraph, "from-second")
	address := broker.Listener.Addr().String()
	broker.Close()
	startBroker(address)
	request("PUT", regA, registrar, body(1, instanceB, strings.Repeat("8", 64)), http.StatusConflict)
	request("PUT", regA, registrar, body(1, instanceB, clientA), http.StatusOK)
	request("POST", regA, registrar, body(1, instanceA, ""), http.StatusConflict)
	request("POST", regA, registrar, body(2, instanceB, ""), http.StatusOK)
	assertRead(codex, "from-first")

	gateway.Close()
	if err := svc.Store.Close(); err != nil {
		t.Fatal(err)
	}
	svc, err = New(state, source)
	if err != nil {
		t.Fatal(err)
	}
	gateway = httptest.NewServer(svc.Handler())
	if result := request("GET", regA, registrar, "", http.StatusOK); !result.Active || result.Generation != 2 || result.MCPPath != mcpA {
		t.Fatalf("reopened lease: %+v", result)
	}
	assertRead(projectTestSession(t, ctx, gateway.URL+mcpA, clientA), "from-first")

	_, original := svc.Current()
	draft, err := svc.Store.DraftCreate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Store.DraftUpdate(draft.ID, strings.Replace(source, pin, strings.Repeat("0", 64), 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Activate(draft.ID); err != nil {
		t.Fatal(err)
	}
	request("GET", regA, registrar, "", http.StatusConflict)
	request("PUT", regA, registrar, body(2, instanceA, clientA), http.StatusConflict)
	request("GET", mcpA, clientA, "", http.StatusServiceUnavailable)
	if _, err := svc.Rollback(original.ID); err != nil {
		t.Fatal(err)
	}
	request("GET", mcpA, clientA, "", http.StatusServiceUnavailable)
	request("PUT", regA, registrar, body(2, instanceA, clientA), http.StatusOK)
	assertRead(projectTestSession(t, ctx, gateway.URL+mcpA, clientA), "from-first")
}

func TestProjectTemplateConfiguration(t *testing.T) {
	base := projectTemplateTestHCL("workspace", "https://127.0.0.1:13018", strings.Repeat("a", 64))
	if _, err := config.Decode(base); err != nil {
		t.Fatal(err)
	}
	for name, source := range map[string]string{
		"missing registrar": strings.Replace(base, "ONTO_WORKSPACE_REGISTRAR", "", 1),
		"fixed bearer": strings.Replace(base, "  project_template = true", `  project_template = true
  auth = "bearer"
  bearer_token_env = "STATIC_CLIENT"`, 1),
		"route collision": base + `
surface "collision" {
  path = "/mcp/onto/workspace/first"
  upstream = "graph_workspace"
}
`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := config.Decode(source); err == nil {
				t.Fatal("invalid configuration was accepted")
			}
		})
	}
}
