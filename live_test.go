package main

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Explicit opt-in. Only reads existing Codex state; never starts a model turn.
func TestLiveSharedCodexProtocol(t *testing.T) {
	id := os.Getenv("RELAY_LIVE_THREAD")
	if id == "" {
		t.Skip("set RELAY_LIVE_THREAD for read-only shared-daemon validation")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rpc, e := connectRPC(ctx, os.Getenv("RELAY_LIVE_CODEX"))
	if e != nil {
		t.Fatal(e)
	}
	defer rpc.Close()
	thread, e := rpc.thread(ctx, id)
	if e != nil {
		t.Fatal(e)
	}
	turns, e := rpc.turns(ctx, id)
	if e != nil {
		t.Fatal(e)
	}
	t.Logf("Shared daemon OK: thread status=%s, retrieved %d turns", thread.Status.Type, len(turns))
}

func TestLiveDesktopGatewaySharedServer(t *testing.T) {
	id := os.Getenv("RELAY_LIVE_THREAD")
	if id == "" {
		t.Skip("set RELAY_LIVE_THREAD for read-only desktop gateway validation")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	path := os.Getenv("RELAY_LIVE_CODEX")
	if path == "" {
		var err error
		path, err = codexPath("")
		if err != nil {
			t.Fatal(err)
		}
	}
	gate := &desktopGateway{codex: path}
	server := httptest.NewServer(gate)
	defer server.Close()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	desktop, err := initializedRPC(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	defer desktop.Close()
	relay, err := connectRPC(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	for _, rpc := range []*RPC{desktop, relay} {
		thread, err := rpc.thread(ctx, id)
		if err != nil || thread.ID != id {
			t.Fatal("clients did not reach the same existing thread", err)
		}
		if _, err := rpc.turns(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if !gate.isConnected() {
		t.Fatal("desktop connection not reported")
	}
	t.Log("Desktop gateway and Relay simultaneously read the existing daemon; no turn started")
}

func TestLiveDesktopReadsEffectiveMCPConfiguration(t *testing.T) {
	if os.Getenv("RELAY_LIVE_THREAD") == "" {
		t.Skip("set RELAY_LIVE_THREAD for read-only effective-config validation")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if value := os.Getenv("RELAY_LIVE_CWD"); value != "" {
		cwd = value
	}
	servers, err := desktopServerMCPs(ctx, os.Getenv("RELAY_LIVE_CODEX"), cwd, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := servers["codex_relay"]; !ok {
		t.Fatal("effective configuration did not expose the known installed MCP definition")
	}
	servers, err = desktopServerMCPs(ctx, os.Getenv("RELAY_LIVE_CODEX"), "", os.Getenv("RELAY_LIVE_THREAD"))
	if err != nil {
		t.Fatal("effective configuration for an existing thread", err)
	}
	if _, ok := servers["codex_relay"]; !ok {
		t.Fatal("thread cwd did not resolve its MCP configuration")
	}
	t.Log("Read effective MCP definitions; values were not logged")
}
