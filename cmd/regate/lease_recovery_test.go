package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/burkostya/regate/internal/testmcp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestRegateLeaseRecoveryProcess(t *testing.T) {
	if len(os.Args) > 2 && os.Args[2] == "--" {
		os.Args = append(os.Args[:1], os.Args[3:]...)
		main()
	}
}

func TestRegateRestartsAfterLeaseExpiryWithoutReconnectingMCP(t *testing.T) {
	provider, err := testmcp.New("alpha", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(provider.Handler())
	defer upstream.Close()
	root := t.TempDir()
	state, source := filepath.Join(root, "state"), filepath.Join(root, "regate.hcl")
	if err := os.WriteFile(source, []byte(fmt.Sprintf(`
regate {}
upstream "alpha" {
  url = %q
  timeout_ms = 2500
}
surface "alpha" {
  path = "/mcp/alpha"
  tool "alpha_put" {
    source = "alpha.put_record"
    description = "Synthetic write"
  }
  tool "alpha_get" {
    source = "alpha.get_record"
    description = "Synthetic read"
    read_only = true
  }
  tool "alpha_stats" {
    source = "alpha.stats"
    description = "Synthetic request counters"
    read_only = true
  }
}
`, upstream.URL+"/mcp")), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REGATE_ADMIN_TOKEN", "lease-recovery-test")
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	start := func(addr string) (*exec.Cmd, string, <-chan error, *bytes.Buffer) {
		t.Helper()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRegateLeaseRecoveryProcess$", "--",
			"-config", source, "-state", state, "-listen", addr, "-wait-for-leader")
		logs := new(bytes.Buffer)
		logReader, logWriter := io.Pipe()
		cmd.Stderr = io.MultiWriter(logs, logWriter)
		ready := make(chan string, 1)
		go func() {
			defer close(ready)
			scan := bufio.NewScanner(logReader)
			for scan.Scan() {
				if _, address, ok := strings.Cut(scan.Text(), " regate listening on "); ok {
					ready <- address
				}
			}
		}()
		if err := cmd.Start(); err != nil {
			logWriter.Close()
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- cmd.Wait()
			close(done)
			logWriter.Close()
		}()
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			<-done
		})
		select {
		case address, ok := <-ready:
			if !ok {
				<-done
				t.Fatalf("Regate exited before listening: %s", logs)
			}
			return cmd, address, done, logs
		case <-ctx.Done():
			t.Fatal("timed out waiting for Regate to listen")
			return nil, "", nil, nil
		}
	}

	_, addr, done, logs := start("127.0.0.1:0")
	base := "http://" + addr
	health := func() {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("health=%d, want 200", resp.StatusCode)
		}
	}
	health()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: base + "/mcp/alpha", DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		r, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return r
	}
	if r := call("alpha_put", map[string]any{
		"record_id": "lease-test", "value": "synthetic", "fault": "drop_after_commit",
	}); !r.IsError {
		t.Fatal("lost write response was reported as success")
	}

	// Force a wall-clock expiry in the fixture DB without suspending the host.
	uri := (&url.URL{Scheme: "file", Path: filepath.Join(state, "regate.sqlite")}).String()
	db, err := sql.Open("sqlite3", uri+"?mode=rw&_pragma=busy_timeout(2000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	readEpoch := func() int64 {
		t.Helper()
		var epoch int64
		if err := db.QueryRowContext(ctx, "SELECT epoch FROM execution_leases WHERE name='default'").Scan(&epoch); err != nil {
			t.Fatal(err)
		}
		return epoch
	}
	before := readEpoch()
	if _, err := db.ExecContext(ctx, "UPDATE execution_leases SET deadline_ns=? WHERE name='default'", time.Now().Add(-time.Second).UnixNano()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(logs.String(), "lease expired (epoch") {
			t.Fatalf("expected expiration and failed exit, got %v: %s", err, logs)
		}
	case <-ctx.Done():
		t.Fatal("Regate remained running after lease expiry")
	}

	// Act as the service supervisor: same configuration, state and address.
	restarted, _, restartedDone, restartLogs := start(addr)
	health()
	if after := readEpoch(); after <= before {
		t.Fatalf("lease epoch did not advance: %d -> %d", before, after)
	}
	// Use the original initialized MCP client, without another Connect.
	got := call("alpha_get", map[string]any{"record_id": "lease-test"})
	read, ok := got.StructuredContent.(map[string]any)
	if got.IsError || !ok || read["found"] != true {
		t.Fatalf("original MCP client could not read the committed record: %+v", got)
	}
	got = call("alpha_stats", map[string]any{})
	stats, ok := got.StructuredContent.(map[string]any)
	if got.IsError || !ok || stats["writes_received"] != float64(1) || stats["writes_committed"] != float64(1) {
		t.Fatalf("write repeated after restart: %+v", got)
	}
	if err := restarted.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-restartedDone:
		if err != nil {
			t.Fatalf("healthy SIGTERM must exit successfully, got %v: %s", err, restartLogs)
		}
	case <-ctx.Done():
		t.Fatal("Regate did not exit after SIGTERM")
	}
}
