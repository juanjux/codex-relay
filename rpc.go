package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Codex's cross-platform proxy exposes its shared daemon as a raw byte stream.
// Perform the documented WebSocket handshake over that stream, not JSONL directly.
type processConn struct {
	io.ReadCloser
	writer  io.WriteCloser
	cmd     *exec.Cmd
	once    sync.Once
	exitErr error
}

func (p *processConn) Write(b []byte) (int, error) { return p.writer.Write(b) }
func (p *processConn) Close() error {
	p.once.Do(func() {
		p.writer.Close()
		p.ReadCloser.Close()
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		p.exitErr = p.cmd.Wait()
	})
	return nil
}

type localAddr struct{}

func (localAddr) Network() string                       { return "codex-proxy" }
func (localAddr) String() string                        { return "local" }
func (p *processConn) LocalAddr() net.Addr              { return localAddr{} }
func (p *processConn) RemoteAddr() net.Addr             { return localAddr{} }
func (p *processConn) SetDeadline(time.Time) error      { return nil }
func (p *processConn) SetReadDeadline(time.Time) error  { return nil }
func (p *processConn) SetWriteDeadline(time.Time) error { return nil }

func codexPath(configured string) (string, error) {
	configured = strings.TrimSpace(configured)
	if len(configured) >= 2 && configured[0] == '"' && configured[len(configured)-1] == '"' {
		configured = configured[1 : len(configured)-1]
	}
	if configured != "" {
		return configured, nil
	}
	if p, e := exec.LookPath("codex"); e == nil {
		return p, nil
	}
	home, _ := os.UserHomeDir()
	candidates := []string{filepath.Join(home, ".local", "bin", "codex"), "/opt/homebrew/bin/codex", "/usr/local/bin/codex"}
	if runtime.GOOS == "windows" {
		candidates = append(candidates, filepath.Join(os.Getenv("APPDATA"), "npm", "codex.cmd"))
	}
	for _, p := range candidates {
		if _, e := os.Stat(p); e == nil {
			return p, nil
		}
	}
	return "", errors.New("Codex CLI not found; install Codex or choose its executable in setup")
}
func proxyCommand(path string) *exec.Cmd {
	return codexCommand(path, "app-server", "proxy")
}

func startCodexDaemon(ctx context.Context, configured string) error {
	path, e := codexPath(configured)
	if e != nil {
		return e
	}
	command := codexCommand(path, "app-server", "daemon", "start")
	diagnostic := &diagnosticBuffer{}
	command.Stderr = diagnostic
	if e = command.Start(); e != nil {
		return e
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	select {
	case e := <-done:
		if e != nil {
			return fmt.Errorf("Codex could not start the local service (%v): %s", e, diagnostic.String())
		}
		return e
	case <-bounded.Done():
		_ = command.Process.Kill()
		<-done
		return bounded.Err()
	}
}

// Discovery happens before pairing, so it cannot depend on Agent.run having
// started the native daemon. Keep raw connectRPC read-only for existing sockets.
func discoverRPC(ctx context.Context, path string) (*RPC, error) {
	if !strings.HasPrefix(path, "unix://") {
		if e := startCodexDaemon(ctx, path); e != nil {
			return nil, e
		}
	}
	return connectRPC(ctx, path)
}

type rpcEnvelope struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Params json.RawMessage `json:"params"`
}
type RPC struct {
	conn    *websocket.Conn
	mu      sync.Mutex
	next    int
	pending map[int]chan rpcEnvelope
	closed  chan struct{}
	cancel  context.CancelFunc
}

func connectRPC(ctx context.Context, path string) (*RPC, error) {
	conn, e := openCodexSocket(ctx, path)
	if e != nil {
		return nil, e
	}
	return initializedRPC(ctx, conn)
}

// Open the transport without initializing a client. A desktop client must send
// its own initialize capabilities and handle its own server-initiated requests.
func openCodexSocket(ctx context.Context, path string) (*websocket.Conn, error) {
	if strings.HasPrefix(path, "unix://") {
		transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", strings.TrimPrefix(path, "unix://"))
		}}
		conn, _, e := websocket.Dial(ctx, "ws://localhost/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: transport}})
		if e != nil {
			return nil, e
		}
		return conn, nil
	}
	path, e := codexPath(path)
	if e != nil {
		return nil, e
	}
	var process *processConn
	diagnostic := &diagnosticBuffer{}
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		cmd := proxyCommand(path)
		cmd.Stderr = diagnostic
		in, e := cmd.StdinPipe()
		if e != nil {
			return nil, e
		}
		out, e := cmd.StdoutPipe()
		if e != nil {
			return nil, e
		}
		if e = cmd.Start(); e != nil {
			return nil, e
		}
		process = &processConn{ReadCloser: out, writer: in, cmd: cmd}
		return process, nil
	}}
	conn, _, e := websocket.Dial(ctx, "ws://localhost/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: transport}})
	if e != nil {
		if process != nil {
			process.Close()
		}
		if detail := diagnostic.String(); detail != "" {
			return nil, fmt.Errorf("Could not connect to the selected Codex executable: %s (%w)", detail, e)
		}
		return nil, fmt.Errorf("Could not connect to the selected Codex executable's local service: %w", e)
	}
	return conn, nil
}

func initializedRPC(ctx context.Context, conn *websocket.Conn) (*RPC, error) {
	conn.SetReadLimit(32 << 20)
	lifetime, cancel := context.WithCancel(context.Background())
	rpc := &RPC{conn: conn, pending: map[int]chan rpcEnvelope{}, closed: make(chan struct{}), cancel: cancel}
	go rpc.read(lifetime)
	var initialized any
	if e := rpc.call(ctx, "initialize", map[string]any{"clientInfo": map[string]string{"name": "codex_relay", "title": "Codex Relay", "version": version}}, &initialized); e != nil {
		rpc.Close()
		return nil, e
	}
	if e := rpc.notify(ctx, "initialized", map[string]any{}); e != nil {
		rpc.Close()
		return nil, e
	}
	return rpc, nil
}
func (r *RPC) read(ctx context.Context) {
	defer close(r.closed)
	for {
		_, b, e := r.conn.Read(ctx)
		if e != nil {
			return
		}
		var msg rpcEnvelope
		if json.Unmarshal(b, &msg) != nil {
			continue
		}
		if len(msg.ID) > 0 && msg.Method == "" {
			var id int
			if json.Unmarshal(msg.ID, &id) == nil {
				r.mu.Lock()
				ch := r.pending[id]
				r.mu.Unlock()
				if ch != nil {
					ch <- msg
					continue
				}
			}
		}
		// Never approve actions requested by the shared server on this connection.
		if len(msg.ID) > 0 && msg.Method != "" {
			if strings.HasSuffix(msg.Method, "/requestApproval") {
				_ = r.conn.Write(ctx, websocket.MessageText, mustJSON(map[string]any{"id": json.RawMessage(msg.ID), "result": map[string]string{"decision": "decline"}}))
			} else {
				_ = r.conn.Write(ctx, websocket.MessageText, mustJSON(map[string]any{"id": json.RawMessage(msg.ID), "error": map[string]any{"code": -32601, "message": "Relay does not automatically approve actions"}}))
			}
		}
	}
}
func mustJSON(v any) []byte {
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	return b
}
func (r *RPC) notify(ctx context.Context, method string, params any) error {
	return r.conn.Write(ctx, websocket.MessageText, mustJSON(map[string]any{"method": method, "params": params}))
}
func (r *RPC) call(ctx context.Context, method string, params, out any) error {
	r.mu.Lock()
	r.next++
	id := r.next
	ch := make(chan rpcEnvelope, 1)
	r.pending[id] = ch
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(r.pending, id); r.mu.Unlock() }()
	if e := r.conn.Write(ctx, websocket.MessageText, mustJSON(map[string]any{"id": id, "method": method, "params": params})); e != nil {
		return e
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.closed:
		return errors.New("Codex connection closed")
	case result := <-ch:
		if result.Error != nil {
			return fmt.Errorf("%s: %s", method, result.Error.Message)
		}
		if out != nil {
			return json.Unmarshal(result.Result, out)
		}
		return nil
	}
}
func (r *RPC) Close() { r.cancel(); _ = r.conn.CloseNow() }

type Thread struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Cwd     string `json:"cwd"`
	Preview string `json:"preview"`
	Status  struct {
		Type string `json:"type"`
	} `json:"status"`
}
type Turn struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Items  []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Phase   string `json:"phase"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"items"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (r *RPC) threads(ctx context.Context) ([]Thread, error) {
	var out struct {
		Data []Thread `json:"data"`
	}
	e := r.call(ctx, "thread/list", map[string]any{"limit": 100, "sourceKinds": []string{"cli", "vscode", "appServer"}, "modelProviders": []string{}}, &out)
	return out.Data, e
}
func (r *RPC) thread(ctx context.Context, id string) (Thread, error) {
	var out struct {
		Thread Thread `json:"thread"`
	}
	e := r.call(ctx, "thread/read", map[string]any{"threadId": id}, &out)
	return out.Thread, e
}
func (r *RPC) turns(ctx context.Context, id string) ([]Turn, error) {
	var out struct {
		Data []Turn `json:"data"`
	}
	e := r.call(ctx, "thread/turns/list", map[string]any{"threadId": id, "limit": 50, "itemsView": "full", "sortDirection": "desc"}, &out)
	return out.Data, e
}
func findTurn(turns []Turn, m Message, turnID string) *Turn {
	for i := range turns {
		t := &turns[i]
		if turnID != "" && t.ID == turnID {
			return t
		}
		if turnID == "" {
			for _, item := range t.Items {
				if item.Type == "userMessage" {
					for _, c := range item.Content {
						if strings.Contains(c.Text, marker(m.ID)) {
							return t
						}
					}
				}
			}
		}
	}
	return nil
}
func turnResult(t *Turn) (string, string, bool) {
	if t == nil || t.Status == "inProgress" {
		return "", "", false
	}
	if t.Status != "completed" {
		detail := "Codex turn " + t.Status
		if t.Error != nil {
			detail += ": " + t.Error.Message
		}
		return "", detail, true
	}
	text := ""
	for _, item := range t.Items {
		if item.Type == "agentMessage" && (item.Phase == "final_answer" || item.Phase == "") {
			text = item.Text
		}
	}
	return text, "", true
}
