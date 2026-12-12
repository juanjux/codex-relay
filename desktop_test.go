package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestDesktopGatewayPreservesClientCapabilitiesAndApprovalDecisions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	observed := make(chan string, 2)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_, message, err := conn.Read(ctx)
		if err != nil {
			return
		}
		observed <- string(message)
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"id":"desktop-init","result":{}}`))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"id":"approval-7","method":"item/commandExecution/requestApproval","params":{}}`))
		_, message, err = conn.Read(ctx)
		if err == nil {
			observed <- string(message)
		}
		<-ctx.Done()
	}))
	defer backend.Close()
	gate := &desktopGateway{codex: "selected-cli", open: func(ctx context.Context, selected string) (*websocket.Conn, error) {
		if selected != "selected-cli" {
			t.Error("changed selected CLI")
		}
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(backend.URL, "http"), nil)
		return conn, err
	}}
	server := httptest.NewServer(gate)
	defer server.Close()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	initialize := `{"id":"desktop-init","method":"initialize","params":{"clientInfo":{"name":"desktop"},"capabilities":{"experimentalApi":true,"requestAttestation":true}}}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(initialize)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"desktop-init", "requestApproval"} {
		_, message, err := conn.Read(ctx)
		if err != nil || !json.Valid(message) || !strings.Contains(string(message), want) {
			t.Fatal("desktop protocol message lost", err)
		}
	}
	decision := `{"id":"approval-7","result":{"decision":"acceptForSession"}}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(decision)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{initialize, decision} {
		select {
		case got := <-observed:
			if got != want {
				t.Fatalf("desktop message rewritten: got %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err := gate.setTarget("different-cli"); err == nil {
		t.Fatal("changed backend of a connected desktop")
	}
	cancel()
}

func TestDesktopGatewayAndRelayUseSameServer(t *testing.T) {
	a, f := agentFixture(t)
	// The gateway opens the same transport factory as the existing agent. It must
	// not create a second app-server process or take over a separate history writer.
	gate := &desktopGateway{codex: "shared"}
	backend := f.server(t)
	gate.open = func(ctx context.Context, _ string) (*websocket.Conn, error) {
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(backend.URL, "http"), nil)
		return conn, err
	}
	server := httptest.NewServer(gate)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	desktop, err := initializedRPC(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	defer desktop.Close()
	if _, err = desktop.thread(ctx, "thread-b"); err != nil {
		t.Fatal(err)
	}
	m := Message{ID: "simultaneous-desktop", Session: "main", Kind: "request", Text: "Test"}
	job, err := a.process(ctx, m)
	if err != nil || !job.Done {
		t.Fatal(job, err)
	}
	turns, err := desktop.turns(ctx, "thread-b")
	if err != nil || findTurn(turns, m, "") == nil {
		t.Fatal("desktop did not see the Relay turn in its shared history", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starts != 1 {
		t.Fatal("unexpected extra turn", f.starts)
	}
}

func TestDesktopGatewayRejectsUnconfiguredAndCrossOriginConnections(t *testing.T) {
	gate := &desktopGateway{}
	request := httptest.NewRequest("GET", "http://localhost/desktop-rpc", nil)
	response := httptest.NewRecorder()
	gate.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatal(response.Code)
	}
	f := &fakeCodex{}
	backend := f.server(t)
	gate.codex = "shared"
	gate.open = func(ctx context.Context, _ string) (*websocket.Conn, error) {
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(backend.URL, "http"), nil)
		return conn, err
	}
	server := httptest.NewServer(gate)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{"https://untrusted.example"}}})
	if conn != nil {
		conn.CloseNow()
	}
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatal("cross-origin desktop connection accepted", err)
	}
}

func TestDesktopEnvironmentOverrideIsChildScoped(t *testing.T) {
	inherited := []string{"Path=C:\\Windows", "CODEX_APP_SERVER_WS_URL=ws://old/", "codex_app_server_force_cli=1", "UNRELATED=unchanged"}
	before := os.Getenv("CODEX_APP_SERVER_WS_URL")
	out := desktopEnvironment(inherited, "ws://127.0.0.1:1234/private/desktop-rpc")
	joined := strings.Join(out, "\n")
	if strings.Contains(joined, "ws://old/") || strings.Contains(joined, "force_cli=1") || !strings.Contains(joined, "CODEX_APP_SERVER_FORCE_CLI=0") || !strings.Contains(joined, "UNRELATED=unchanged") || inherited[1] != "CODEX_APP_SERVER_WS_URL=ws://old/" || os.Getenv("CODEX_APP_SERVER_WS_URL") != before {
		t.Fatal("incorrect or global desktop environment override")
	}
}

func TestDesktopPathMustBeExistingAbsoluteFile(t *testing.T) {
	if _, err := checkDesktopAppPath("relative.exe"); err == nil {
		t.Fatal("accepted relative executable")
	}
	if _, err := checkDesktopAppPath(t.TempDir()); err == nil {
		t.Fatal("accepted directory")
	}
	path := filepath.Join(t.TempDir(), "ChatGPT.exe")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := desktopAppPath(`"` + path + `"`); err != nil || got != path {
		t.Fatal(got, err)
	}
}

func TestDesktopRoutingFailureDoesNotExecuteOriginalRequest(t *testing.T) {
	f := &fakeCodex{}
	backend := f.server(t)
	gate := &desktopGateway{codex: "shared", route: func(ctx context.Context, data []byte, _ string) ([]byte, error) {
		var req rpcEnvelope
		_ = json.Unmarshal(data, &req)
		if req.Method == "turn/start" {
			return nil, fmt.Errorf("destination unavailable")
		}
		return data, nil
	}}
	gate.open = func(ctx context.Context, _ string) (*websocket.Conn, error) {
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(backend.URL, "http"), nil)
		return conn, err
	}
	server := httptest.NewServer(gate)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	rpc, err := initializedRPC(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.Close()
	err = rpc.call(ctx, "turn/start", map[string]any{"threadId": "thread-b", "input": []map[string]string{{"type": "text", "text": "[LAPTOP] execute remotely"}}}, nil)
	if err == nil || !strings.Contains(err.Error(), "destination unavailable") {
		t.Fatal("did not surface routing failure", err)
	}
	// A subsequent backend read proves this connection is still usable and no
	// original request slipped through behind the local JSON-RPC error.
	if _, err := rpc.thread(ctx, "thread-b"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starts != 0 {
		t.Fatal("executed locally despite failed dispatch")
	}
}
