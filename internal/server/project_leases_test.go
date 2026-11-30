package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/burkostya/regate/internal/config"
	"github.com/burkostya/regate/internal/storage"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestProjectMCPLeaseAndFixedUpstream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clientA, clientB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	registrarA, registrarB := strings.Repeat("c", 64), strings.Repeat("d", 64)
	t.Setenv("ONTO_A_CLIENT", clientA)
	t.Setenv("ONTO_B_CLIENT", clientB)
	t.Setenv("ONTO_A_REGISTRAR", registrarA)
	t.Setenv("ONTO_B_REGISTRAR", registrarB)
	t.Setenv("ONTO_A_UPSTREAM", "one upstream credential")
	t.Setenv("ONTO_B_UPSTREAM", "another upstream credential")
	t.Setenv("REGATE_ADMIN_TOKEN", strings.Repeat("e", 64))
	t.Setenv("REGATE_PUBLIC_TOKEN", strings.Repeat("f", 64))

	certA, pinA := projectTestCertificate(t)
	certB, pinB := projectTestCertificate(t)
	graphA := filepath.Join(t.TempDir(), "a")
	graphB := filepath.Join(t.TempDir(), "b")
	a := projectTestBackend(t, "", certA, graphA, os.Getenv("ONTO_A_UPSTREAM"))
	b := projectTestBackend(t, "", certB, graphB, os.Getenv("ONTO_B_UPSTREAM"))
	addressA := a.Listener.Addr().String()
	source := projectTestHCL("a", a.URL, pinA) + projectTestHCL("b", b.URL, pinB)
	state := t.TempDir()
	svc, err := New(state, source)
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(svc.Handler())
	t.Cleanup(func() {
		api.Close()
		_ = svc.Store.Close()
	})

	leaseA := api.URL + projectLeasePrefix + "a"
	leaseB := api.URL + projectLeasePrefix + "b"
	mcpA := api.URL + "/mcp/onto/a"
	mcpB := api.URL + "/mcp/onto/b"
	instanceA := strings.Repeat("1", 32)
	instanceB := strings.Repeat("2", 32)
	body := func(generation int64, instance string) string {
		return fmt.Sprintf(`{"generation":%d,"instance":%q}`, generation, instance)
	}
	request := func(method, endpoint, token, payload string, expected int) storage.ProjectLease {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != expected {
			t.Fatalf("%s %s: got %d, want %d", method, endpoint, res.StatusCode, expected)
		}
		var lease storage.ProjectLease
		if expected == http.StatusOK {
			if err := json.NewDecoder(res.Body).Decode(&lease); err != nil {
				t.Fatal(err)
			}
		}
		return lease
	}

	request("GET", mcpA, "", "", http.StatusUnauthorized)
	request("GET", mcpA, clientA, "", http.StatusServiceUnavailable)
	request("GET", mcpA, registrarA, "", http.StatusUnauthorized)
	request("GET", mcpA, os.Getenv("REGATE_PUBLIC_TOKEN"), "", http.StatusUnauthorized)
	request("GET", api.URL+"/api/status", registrarA, "", http.StatusUnauthorized)
	request("PUT", leaseA, clientA, body(0, instanceA), http.StatusUnauthorized)
	request("PUT", leaseB, registrarA, body(0, instanceA), http.StatusUnauthorized)
	request("PUT", leaseA, registrarA, `{"generation":0,"generation":1,"instance":"11111111111111111111111111111111"}`, http.StatusBadRequest)
	request("PUT", leaseA, registrarA, `{"generation":0,"url":"http://127.0.0.1:9000"}`, http.StatusBadRequest)
	first := request("PUT", leaseA, registrarA, body(0, instanceA), http.StatusOK)
	if first.Generation != 1 || !first.Active {
		t.Fatalf("unexpected acquisition: %+v", first)
	}
	replayed := request("PUT", leaseA, registrarA, body(0, instanceA), http.StatusOK)
	if !replayed.Expires.Equal(first.Expires) {
		t.Fatal("an acquisition replay extended the lease")
	}
	request("PUT", leaseA, registrarA, body(1, instanceB), http.StatusConflict)
	request("PUT", leaseB, registrarB, body(0, instanceB), http.StatusOK)
	request("GET", mcpB, clientA, "", http.StatusUnauthorized)

	pi := projectTestSession(t, ctx, mcpA, clientA)
	codex := projectTestSession(t, ctx, mcpA, clientA)
	other := projectTestSession(t, ctx, mcpB, clientB)
	call := func(session *sdk.ClientSession, tool string, args map[string]any, failed bool) *sdk.CallToolResult {
		t.Helper()
		result, err := session.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: args})
		if err != nil || result.IsError != failed {
			t.Fatalf("%s: got %+v, %v", tool, result, err)
		}
		return result
	}
	assertRead := func(session *sdk.ClientSession, want string) {
		t.Helper()
		result := call(session, "read", nil, false)
		if len(result.Content) != 1 || result.Content[0].(*sdk.TextContent).Text != want {
			t.Fatalf("unexpected graph result: %+v", result)
		}
	}
	call(pi, "write", map[string]any{"value": "node-in-a"}, false)
	assertRead(codex, "node-in-a")
	assertRead(other, "empty")

	// Bind the same port with another TLS identity. No HTTP request, including
	// initialize and its upstream bearer, may reach this replacement.
	request("DELETE", leaseA, registrarA, body(1, instanceA), http.StatusOK)
	request("GET", mcpA, clientA, "", http.StatusServiceUnavailable)
	a.Close()
	var unexpected atomic.Int32
	imposter := projectTestTLS(t, addressA, certB, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		unexpected.Add(1)
	}))
	request("PUT", leaseA, registrarA, body(1, instanceB), http.StatusOK)
	call(codex, "read", nil, true)
	if unexpected.Load() != 0 {
		t.Fatal("HTTP request reached a replacement without the pinned identity")
	}
	imposter.Close()
	_ = projectTestBackend(t, addressA, certA, graphA, os.Getenv("ONTO_A_UPSTREAM"))
	request("POST", leaseA, registrarA, body(1, instanceA), http.StatusConflict)
	request("DELETE", leaseA, registrarA, body(1, instanceA), http.StatusConflict)
	request("POST", leaseA, registrarA, body(2, instanceB), http.StatusOK)
	assertRead(codex, "node-in-a")

	// Restart Regate against the same SQLite store and preserve the live lease.
	api.Close()
	if err := svc.Store.Close(); err != nil {
		t.Fatal(err)
	}
	svc, err = New(state, source)
	if err != nil {
		t.Fatal(err)
	}
	api = httptest.NewServer(svc.Handler())
	leaseA = api.URL + projectLeasePrefix + "a"
	if lease := request("GET", leaseA, registrarA, "", http.StatusOK); !lease.Active || lease.Generation != 2 {
		t.Fatalf("lease after restart: %+v", lease)
	}
	assertRead(projectTestSession(t, ctx, api.URL+"/mcp/onto/a", clientA), "node-in-a")

	// Activation drops the lease even if the previous revision is restored.
	_, original := svc.Current()
	draft, err := svc.Store.DraftCreate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Store.DraftUpdate(draft.ID, source+"\n# revised\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Activate(draft.ID); err != nil {
		t.Fatal(err)
	}
	request("GET", api.URL+"/mcp/onto/a", clientA, "", http.StatusServiceUnavailable)
	request("POST", leaseA, registrarA, body(2, instanceB), http.StatusConflict)
	if _, err := svc.Rollback(original.ID); err != nil {
		t.Fatal(err)
	}
	request("GET", api.URL+"/mcp/onto/a", clientA, "", http.StatusServiceUnavailable)
	request("PUT", leaseA, registrarA, body(2, instanceA), http.StatusOK)
}

func projectTestHCL(project, endpoint, pin string) string {
	return fmt.Sprintf(`
upstream "graph_%[1]s" {
  url = "%[2]s/mcp"
  tls_spki_sha256 = "%[3]s"
  auth_env = "ONTO_%[4]s_UPSTREAM"
}
surface "%[1]s" {
  path = "/mcp/onto/%[1]s"
  auth = "bearer"
  bearer_token_env = "ONTO_%[4]s_CLIENT"
  registrar_token_env = "ONTO_%[4]s_REGISTRAR"
  tool "read" {
    source = "graph_%[1]s.read"
    read_only = true
  }
  tool "write" {
    source = "graph_%[1]s.write"
  }
}
`, project, endpoint, pin, strings.ToUpper(project))
}

func projectTestSession(t *testing.T, ctx context.Context, endpoint, token string) *sdk.ClientSession {
	t.Helper()
	caps := &sdk.ClientCapabilities{}
	caps.AddExtension("io.modelcontextprotocol/tasks", nil)
	client := sdk.NewClient(&sdk.Implementation{Name: "project-client"}, &sdk.ClientOptions{Capabilities: caps})
	session, err := client.Connect(ctx,
		&sdk.StreamableClientTransport{
			Endpoint: endpoint, HTTPClient: &http.Client{
				Transport: tokenRT{next: http.DefaultTransport, token: token},
			},
			DisableStandaloneSSE: true,
			MaxRetries:           -1,
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	tools, err := session.ListTools(ctx, &sdk.ListToolsParams{})
	if err != nil || len(tools.Tools) != 2 {
		t.Fatalf("project tools: %+v, %v", tools, err)
	}
	return session
}

func projectTestBackend(t *testing.T, address string, certificate tls.Certificate, graphFile, token string) *httptest.Server {
	t.Helper()
	handler := projectTestGraphHandler(graphFile)
	return projectTestTLS(t, address, certificate, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" || bearer(r) != token {
			http.Error(w, "invalid upstream request", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
}

func projectTestGraphHandler(graphFile string) http.Handler {
	server := sdk.NewServer(&sdk.Implementation{Name: "project-backend"}, nil)
	type writeArgs struct {
		Value string `json:"value"`
	}
	sdk.AddTool(server, &sdk.Tool{Name: "write"}, func(_ context.Context, _ *sdk.CallToolRequest, args writeArgs) (*sdk.CallToolResult, any, error) {
		return projectTestText("saved"), nil, os.WriteFile(graphFile, []byte(args.Value), 0600)
	})
	sdk.AddTool(server, &sdk.Tool{Name: "read"}, func(_ context.Context, _ *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, any, error) {
		data, err := os.ReadFile(graphFile)
		if os.IsNotExist(err) {
			return projectTestText("empty"), nil, nil
		}
		return projectTestText(string(data)), nil, err
	})
	return sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server },
		&sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}

func projectTestText(value string) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: value}}}
}

func projectTestTLS(t *testing.T, address string, certificate tls.Certificate, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	if address != "" {
		_ = server.Listener.Close()
		listener, err := net.Listen("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		server.Listener = listener
	}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func projectTestCertificate(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		fmt.Sprintf("%x", sha256.Sum256(cert.RawSubjectPublicKeyInfo))
}

func TestProjectSlotConfiguration(t *testing.T) {
	base := projectTestHCL("a", "https://127.0.0.1:13018", strings.Repeat("a", 64))
	for _, change := range [][2]string{
		{"https:", "http:"},
		{"127.0.0.1", "example.com"},
		{"/mcp/onto/a", "/mcp/onto/b"},
		{"ONTO_A_CLIENT", "ONTO_A_REGISTRAR"},
		{"ONTO_A_REGISTRAR", "REGATE_ADMIN_TOKEN"},
		{"ONTO_A_REGISTRAR", ""},
		{"graph_a.write", "graph_b.write"},
	} {
		if _, err := config.Decode(strings.Replace(base, change[0], change[1], 1)); err == nil {
			t.Errorf("accepted replacing %q with %q", change[0], change[1])
		}
	}
}
