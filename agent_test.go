package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Real WebSocket protocol and RPC client, deterministic Codex fixture with no model calls.
type fakeCodex struct {
	mu     sync.Mutex
	turns  []map[string]any
	starts int
	busy   bool
}

func (f *fakeCodex) server(t *testing.T) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, e := websocket.Accept(w, r, nil)
		if e != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		for {
			_, b, e := conn.Read(ctx)
			if e != nil {
				return
			}
			var req struct {
				ID     json.RawMessage            `json:"id"`
				Method string                     `json:"method"`
				Params map[string]json.RawMessage `json:"params"`
			}
			if json.Unmarshal(b, &req) != nil {
				return
			}
			if len(req.ID) == 0 {
				continue
			}
			f.mu.Lock()
			var result any
			switch req.Method {
			case "initialize", "thread/resume":
				result = map[string]any{}
			case "thread/read":
				state := "idle"
				if f.busy {
					state = "active"
				}
				result = map[string]any{"thread": map[string]any{"id": "thread-b", "status": map[string]string{"type": state}}}
			case "thread/turns/list":
				result = map[string]any{"data": f.turns}
			case "thread/list":
				var kinds []string
				var providers []string
				_ = json.Unmarshal(req.Params["sourceKinds"], &kinds)
				_ = json.Unmarshal(req.Params["modelProviders"], &providers)
				includesDesktop := false
				for _, kind := range kinds {
					if kind == "appServer" {
						includesDesktop = true
					}
				}
				if includesDesktop && providers != nil && len(providers) == 0 {
					result = map[string]any{"data": []map[string]string{{"id": "desktop-thread", "name": "Desktop conversation"}}}
				} else {
					result = map[string]any{"data": []any{}}
				}
			case "turn/start":
				f.starts++
				id := fmt.Sprintf("turn-%d", f.starts)
				var content []map[string]string
				_ = json.Unmarshal(req.Params["input"], &content)
				items := []any{map[string]any{"type": "userMessage", "content": content}, map[string]any{"type": "agentMessage", "phase": "commentary", "text": "working"}, map[string]any{"type": "agentMessage", "phase": "final_answer", "text": "Verified on the destination"}}
				turn := map[string]any{"id": id, "status": "completed", "items": items}
				f.turns = append([]map[string]any{turn}, f.turns...)
				result = map[string]any{"turn": turn}
			default:
				result = map[string]any{}
			}
			reply := mustJSON(map[string]any{"id": req.ID, "result": result})
			f.mu.Unlock()
			if conn.Write(ctx, websocket.MessageText, reply) != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	return server
}
func agentFixture(t *testing.T) (*Agent, *fakeCodex) {
	t.Helper()
	f := &fakeCodex{}
	server := f.server(t)
	path := filepath.Join(t.TempDir(), "config.json")
	c := Config{URL: "http://localhost:9999", Token: "token", Device: "b", Sessions: map[string]string{"main": "thread-b"}}
	a, e := newAgent(c, path)
	if e != nil {
		t.Fatal(e)
	}
	a.bootstrap = func(context.Context, string) error { return nil }
	a.dial = func(ctx context.Context, _ string) (*RPC, error) {
		conn, _, e := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
		if e != nil {
			return nil, e
		}
		return initializedRPC(ctx, conn)
	}
	return a, f
}
func TestAgentRunsOneTurnAndRecoversWithoutExecutingAgain(t *testing.T) {
	a, f := agentFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	m := Message{ID: "message-1", From: "a", To: "b", Session: "main", Kind: "request", Text: "Check the fixture"}
	job, e := a.process(ctx, m)
	if e != nil || !job.Done || job.Result != "Verified on the destination" {
		t.Fatal(job, e)
	}
	delete(a.jobs, m.ID)
	a.jobs[m.ID] = Job{Started: true}
	job, e = a.process(ctx, m)
	if e != nil || !job.Done {
		t.Fatal(job, e)
	}
	if f.starts != 1 {
		t.Fatal("task ran twice", f.starts)
	}
}
func TestAgentCannotReplayAmbiguousDelivery(t *testing.T) {
	a, f := agentFixture(t)
	a.jobs["ambiguous"] = Job{Started: true}
	m := Message{ID: "ambiguous", Session: "main"}
	job, e := a.process(context.Background(), m)
	if e != nil || !job.Done || !strings.Contains(job.Failure, "Interrupted during delivery") {
		t.Fatal(job, e)
	}
	if f.starts != 0 {
		t.Fatal("ambiguous task replayed")
	}
}
func TestBusySessionIsNotInterrupted(t *testing.T) {
	a, f := agentFixture(t)
	f.busy = true
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, e := a.process(ctx, Message{ID: "busy-test", Session: "main"})
	if e == nil {
		t.Fatal("expected context cancellation")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starts != 0 {
		t.Fatal("started turn in a busy session")
	}
}
func TestMissingLocalBindingNeverRunsCodex(t *testing.T) {
	a, f := agentFixture(t)
	job, e := a.process(context.Background(), Message{ID: "unbound", Session: "missing"})
	if e != nil || !job.Done || job.Failure == "" {
		t.Fatal(job, e)
	}
	if f.starts != 0 {
		t.Fatal("unbound session executed")
	}
}

func TestReplyDeliveryDoesNotUploadLocalAcknowledgement(t *testing.T) {
	a, f := agentFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	job, e := a.process(ctx, Message{ID: "reply-privacy", Session: "main", Kind: "reply", Text: "Peer result"})
	if e != nil || !job.Done || job.Result != "" {
		t.Fatal(job, e)
	}
	if f.starts != 1 {
		t.Fatal("reply not delivered")
	}
}
func TestEndToEndDeliveryAndReturnWithDurableRelay(t *testing.T) {
	store := fixture(t)
	_, tokenA := device(t, store, "a")
	_, tokenB := device(t, store, "b")
	relay := httptest.NewTLSServer(&Server{store, digest("admin-token")})
	defer relay.Close()
	sender, _ := newClient(relay.URL, tokenA)
	sender.HTTP = relay.Client()
	receiver, _ := newClient(relay.URL, tokenB)
	receiver.HTTP = relay.Client()
	receiver.HTTP.Timeout = 35 * time.Second
	a, _ := agentFixture(t)
	a.client = receiver
	a.config.URL = relay.URL
	a.config.Token = tokenB
	a.config.Device = "b"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.run(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("agent did not stop")
		}
	}()
	m, e := sender.send(ctx, SendInput{ID: "end-to-end", To: "b", Session: "main", FromSession: "main", Text: "Test an offline-capable message and its reply"})
	if e != nil {
		t.Fatal(e)
	}
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		var status Message
		if e = sender.request(ctx, "GET", "/api/messages/"+m.ID, nil, &status); e != nil {
			t.Fatal(e)
		}
		if status.State == "completed" {
			if status.Result != "Verified on the destination" {
				t.Fatal(status)
			}
			var reply Message
			if e = sender.request(ctx, "GET", "/api/inbox", nil, &reply); e != nil {
				t.Fatal(e)
			}
			if reply.Kind != "reply" || reply.ReplyTo != m.ID || reply.Session != "main" {
				t.Fatal(reply)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("message was not completed")
}

func TestApprovalRequestCannotApproveOrHijackClientRPC(t *testing.T) {
	decisions := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, e := websocket.Accept(w, r, nil)
		if e != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		_, first, e := conn.Read(ctx)
		if e != nil {
			return
		}
		var req map[string]any
		_ = json.Unmarshal(first, &req)
		_ = conn.Write(ctx, websocket.MessageText, mustJSON(map[string]any{"id": req["id"], "method": "item/commandExecution/requestApproval", "params": map[string]any{}}))
		_, response, e := conn.Read(ctx)
		if e != nil {
			return
		}
		var answer struct {
			Result struct {
				Decision string `json:"decision"`
			} `json:"result"`
		}
		_ = json.Unmarshal(response, &answer)
		decisions <- answer.Result.Decision
		_ = conn.Write(ctx, websocket.MessageText, mustJSON(map[string]any{"id": req["id"], "result": map[string]any{}}))
		for {
			if _, _, e = conn.Read(ctx); e != nil {
				return
			}
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, _, e := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if e != nil {
		t.Fatal(e)
	}
	rpc, e := initializedRPC(ctx, conn)
	if e != nil {
		t.Fatal(e)
	}
	defer rpc.Close()
	if decision := <-decisions; decision != "decline" {
		t.Fatal("unexpected approval decision", decision)
	}
}
