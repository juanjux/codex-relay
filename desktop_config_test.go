package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestDesktopOmitsOnlySelectorsForAbsentAppMCP(t *testing.T) {
	configs := []string{
		`{"mcp_servers.codex_app.enabled_tools":["app_tool"],"model_reasoning_effort":"low"}`,
		`{"profiles":{},"mcp_servers.codex_app.enabled_tools":["app_tool"],"model_reasoning_effort":"low"}`,
		`{"mcp_servers.codex_app.enabled":true,"mcp_servers.codex_app.enabled_tools":[],"model_reasoning_effort":"low"}`,
		`{"mcp_servers.codex_app":{"enabled":false,"enabled_tools":[]},"model_reasoning_effort":"low"}`,
		`{"mcp_servers":{"codex_app":{"enabled_tools":["app_tool"]},"other":{"command":"keep-me"}},"model_reasoning_effort":"low"}`,
	}
	for _, method := range []string{"thread/start", "thread/resume", "thread/fork"} {
		for _, config := range configs {
			t.Run(method+config, func(t *testing.T) {
				request := []byte(`{"id":9007199254740993,"method":"` + method + `","params":{"cwd":"/test/project","threadId":"thread-test","approvalPolicy":"never","permissions":":read-only","config":` + config + `}}`)
				out, changed, err := normalizeDesktopAppMCP(request, func(cwd, thread string) (bool, error) {
					if cwd != "/test/project" || thread != "thread-test" {
						t.Fatal("lost effective-config context")
					}
					return false, nil
				})
				if err != nil || !changed {
					t.Fatal(changed, err)
				}
				if strings.Contains(string(out), "codex_app") || !strings.Contains(string(out), "9007199254740993") || !strings.Contains(string(out), `"approvalPolicy":"never"`) || !strings.Contains(string(out), `"permissions":":read-only"`) || !strings.Contains(string(out), `"model_reasoning_effort":"low"`) {
					t.Fatal("removed unrelated configuration or changed permissions", string(out))
				}
				if strings.Contains(config, "keep-me") && !strings.Contains(string(out), "keep-me") {
					t.Fatal("removed another MCP server")
				}
			})
		}
	}
}

func TestDesktopKeepsConfiguredAppMCPAndFailsOpenOnProbeError(t *testing.T) {
	request := []byte(`{"id":"desktop-1","method":"thread/start","params":{"config":{"mcp_servers.codex_app.enabled_tools":["tool"]}}}`)
	for _, probe := range []func(string, string) (bool, error){
		func(string, string) (bool, error) { return true, nil },
		func(string, string) (bool, error) { return false, errors.New("configuration unavailable") },
	} {
		out, changed, _ := normalizeDesktopAppMCP(request, probe)
		if changed || string(out) != string(request) {
			t.Fatal("changed an existing server or unverified configuration")
		}
	}
}

func TestDesktopNeverChangesTransportsOtherSettingsOrApprovalMessages(t *testing.T) {
	configs := []string{
		`{"mcp_servers.codex_app":{"enabled":false,"command":""}}`,
		`{"mcp_servers.codex_app":{"enabled_tools":[],"url":"https://test.invalid/mcp"}}`,
		`{"mcp_servers.codex_app.command":"custom-server","mcp_servers.codex_app.enabled_tools":[]}`,
		`{"mcp_servers.codex_app":{"enabled":false},"mcp_servers.codex_app.enabled_tools":[]}`,
		`{"mcp_servers.codex_app.enabled_tools":"bad-type"}`,
		`{"mcp_servers.codex_app.enabled_tools":[17]}`,
		`{"mcp_servers.codex_app.enabled_tools":null}`,
		`{"mcp_servers.codex_app.enabled":"false"}`,
		`{"profiles":{"work":{"mcp_servers":{}}},"mcp_servers.codex_app.enabled_tools":[]}`,
		`{"mcp_servers.other.enabled_tools":[]}`,
		`{}`,
	}
	for _, config := range configs {
		request := []byte(`{"id":1,"method":"thread/start","params":{"config":` + config + `}}`)
		out, changed, err := normalizeDesktopAppMCP(request, func(string, string) (bool, error) {
			t.Fatal("probed a configuration that must not be rewritten", config)
			return false, nil
		})
		if err != nil || changed || string(out) != string(request) {
			t.Fatal("changed a non-selector request", config, err)
		}
	}
	for _, method := range []string{"initialize", "config/value/write", "item/commandExecution/requestApproval", "turn/start"} {
		request := []byte(`{"id":"approval-7","method":"` + method + `","params":{"config":{"mcp_servers.codex_app.enabled_tools":[]},"decision":"acceptForSession"}}`)
		out, changed, err := normalizeDesktopAppMCP(request, func(string, string) (bool, error) {
			t.Fatal("probed unrelated RPC")
			return false, nil
		})
		if err != nil || changed || string(out) != string(request) {
			t.Fatal("changed an unrelated RPC", method)
		}
	}
}

func TestDesktopGatewayCreatesChatWithoutMissingMCPTransport(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var message map[string]json.RawMessage
			_ = json.Unmarshal(data, &message)
			if len(message["id"]) == 0 {
				continue
			}
			response := map[string]any{"id": message["id"], "result": map[string]any{"thread": map[string]string{"id": "new-desktop-chat"}}}
			if strings.Contains(string(data), "codex_app") {
				delete(response, "result")
				response["error"] = map[string]any{"code": -32602, "message": "failed to load configuration: invalid transport in mcp_servers.codex_app"}
			}
			_ = conn.Write(ctx, websocket.MessageText, mustJSON(response))
		}
	}))
	defer backend.Close()
	gate := &desktopGateway{codex: "shared", configured: func(context.Context, string, string, string) (bool, error) { return false, nil }}
	gate.open = func(ctx context.Context, _ string) (*websocket.Conn, error) {
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(backend.URL, "http"), nil)
		return conn, err
	}
	server := httptest.NewServer(gate)
	defer server.Close()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	rpc, err := initializedRPC(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.Close()
	var out struct {
		Thread Thread `json:"thread"`
	}
	err = rpc.call(ctx, "thread/start", map[string]any{"config": map[string]any{"mcp_servers.codex_app.enabled_tools": []string{"app_tool"}}}, &out)
	if err != nil || out.Thread.ID != "new-desktop-chat" || !gate.compatibilityUsed() {
		t.Fatal("new chat failed through desktop gateway", err)
	}
}
