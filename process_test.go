package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Real subprocess pipes and WebSocket upgrade, with no model calls.
func TestMain(m *testing.M) {
	if os.Getenv("RELAY_TEST_CODEX_HELPER") == "1" && len(os.Args) > 1 && os.Args[1] == "app-server" {
		os.Exit(codexHelper())
	}
	os.Exit(m.Run())
}
func codexHelper() int {
	args := strings.Join(os.Args[1:], " ")
	if args == "app-server daemon start" {
		if os.Getenv("RELAY_TEST_START_ERROR") != "" {
			fmt.Fprintln(os.Stderr, "daemon start failed: selected binary cannot start its local server")
			return 7
		}
		if e := os.WriteFile(os.Getenv("RELAY_TEST_READY"), []byte("started"), 0600); e != nil {
			return 6
		}
		fmt.Println(`{"status":"started"}`)
		return 0
	}
	if args == "app-server proxy" {
		if _, e := os.Stat(os.Getenv("RELAY_TEST_READY")); e != nil {
			fmt.Fprintln(os.Stderr, "shared daemon is not running")
			return 23
		}
		conn, e := net.Dial("tcp", os.Getenv("RELAY_TEST_ADDRESS"))
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			return 24
		}
		defer conn.Close()
		go func() { _, _ = io.Copy(conn, os.Stdin) }()
		_, _ = io.Copy(os.Stdout, conn)
		return 0
	}
	fmt.Fprintln(os.Stderr, "unsupported fixture command")
	return 2
}
func subprocessFixture(t *testing.T) (string, *fakeCodex) {
	t.Helper()
	f := &fakeCodex{}
	server := f.server(t)
	binary, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	t.Setenv("RELAY_TEST_CODEX_HELPER", "1")
	t.Setenv("RELAY_TEST_READY", filepath.Join(t.TempDir(), "daemon-ready"))
	t.Setenv("RELAY_TEST_ADDRESS", strings.TrimPrefix(server.URL, "http://"))
	return binary, f
}
func TestDiscoveryStartsDaemonBeforeOpeningProxy(t *testing.T) {
	binary, _ := subprocessFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rpc, e := discoverRPC(ctx, binary)
	if e != nil {
		t.Fatal(e)
	}
	defer rpc.Close()
	thread, e := rpc.thread(ctx, "thread-b")
	if e != nil || thread.ID != "thread-b" {
		t.Fatal(thread, e)
	}
	if _, e = os.Stat(os.Getenv("RELAY_TEST_READY")); e != nil {
		t.Fatal("daemon not started before discovery")
	}
}
func TestRawProxyFailureIncludesActualChildDiagnostic(t *testing.T) {
	binary, _ := subprocessFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rpc, e := connectRPC(ctx, binary)
	if rpc != nil {
		rpc.Close()
		t.Fatal("connected before daemon start")
	}
	if e == nil || !strings.Contains(e.Error(), "shared daemon is not running") {
		t.Fatal("child diagnostic lost", e)
	}
}
func TestDaemonStartupFailureIsReportedWithoutOpeningProxy(t *testing.T) {
	binary, _ := subprocessFixture(t)
	t.Setenv("RELAY_TEST_START_ERROR", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, e := discoverRPC(ctx, binary)
	if e == nil || !strings.Contains(e.Error(), "selected binary cannot start its local server") {
		t.Fatal(e)
	}
	if _, e = os.Stat(os.Getenv("RELAY_TEST_READY")); e == nil {
		t.Fatal("continued after failed startup")
	}
}
func TestQuotedWindowsExecutablePathIsAccepted(t *testing.T) {
	input := `"` + strings.Join([]string{"C:", "Users", "test-user", "AppData", "Local", "OpenAI", "Codex", "bin", "example-build", "codex.exe"}, string(rune(92))) + `"`
	got, e := codexPath("  " + input + "  ")
	if e != nil || got != strings.Trim(input, `"`) {
		t.Fatal(got, e)
	}
}
func TestDiagnosticBufferIsBoundedAndRedactsCredentials(t *testing.T) {
	b := &diagnosticBuffer{}
	_, _ = b.Write([]byte("error Bearer abc123secret and sk-exampleSecretKey123\n"))
	_, _ = b.Write([]byte(strings.Repeat("x", 20000)))
	text := b.String()
	if strings.Contains(text, "abc123secret") || strings.Contains(text, "sk-example") || len(text) > 2051 || len(b.data) > 8192 {
		t.Fatal("unsafe diagnostic")
	}
}
func TestThreadDiscoveryIncludesDesktopSourcesAndAllProviders(t *testing.T) {
	binary, _ := subprocessFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rpc, e := discoverRPC(ctx, binary)
	if e != nil {
		t.Fatal(e)
	}
	defer rpc.Close()
	threads, e := rpc.threads(ctx)
	if e != nil || len(threads) != 1 || threads[0].ID != "desktop-thread" {
		t.Fatal(threads, e)
	}
}
