package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Explicit opt-in, isolated CODEX_HOME, custom loopback provider, no turn/start.
// This exercises the real Rust config parser and chat creation without inference
// or access to the user's credentials, sessions, settings or running daemon.
func TestNativeDesktopNewChatMCPSelectors(t *testing.T) {
	binary := os.Getenv("RELAY_NATIVE_CODEX")
	if binary == "" {
		t.Skip("set RELAY_NATIVE_CODEX for isolated native app-server validation")
	}
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing-transport-%v", existing), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			home := t.TempDir()
			config := "model=\"relay-offline-model\"\nmodel_provider=\"relay_offline\"\n[features]\ncode_mode_host=false\n[model_providers.relay_offline]\nname=\"Relay isolated validation\"\nbase_url=\"http://127.0.0.1:1\"\nwire_api=\"responses\"\n"
			if existing {
				config += "\n[mcp_servers.codex_app]\ncommand=\"/relay-validation-unused\"\nenabled=false\n"
			}
			if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, binary, "app-server", "--stdio")
			cmd.Dir = home
			for _, value := range os.Environ() {
				if !strings.HasPrefix(value, "CODEX_") && !strings.HasPrefix(value, "OPENAI_") {
					cmd.Env = append(cmd.Env, value)
				}
			}
			cmd.Env = append(cmd.Env, "CODEX_HOME="+home, "CODEX_SQLITE_HOME="+home)
			diagnostic := &diagnosticBuffer{}
			cmd.Stderr = diagnostic
			input, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			output, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err = cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = input.Close()
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}()
			messages := make(chan rpcEnvelope, 64)
			go func() {
				defer close(messages)
				scanner := bufio.NewScanner(output)
				scanner.Buffer(make([]byte, 4096), 32<<20)
				for scanner.Scan() {
					var message rpcEnvelope
					if json.Unmarshal(scanner.Bytes(), &message) == nil {
						select {
						case messages <- message:
						case <-ctx.Done():
							return
						}
					}
				}
			}()
			call := func(data []byte, id string) rpcEnvelope {
				t.Helper()
				if _, err := fmt.Fprintln(input, string(data)); err != nil {
					t.Fatal(err)
				}
				for {
					select {
					case message, ok := <-messages:
						if !ok {
							t.Fatal("isolated native server exited", diagnostic.String())
						}
						if string(message.ID) == id {
							return message
						}
					case <-ctx.Done():
						t.Fatal(ctx.Err(), diagnostic.String())
					}
				}
			}
			response := call([]byte(`{"id":1,"method":"initialize","params":{"clientInfo":{"name":"relay_offline_test","version":"0.1.3"},"capabilities":{"experimentalApi":true}}}`), "1")
			if response.Error != nil {
				t.Fatal(response.Error.Message)
			}
			_, _ = fmt.Fprintln(input, `{"method":"initialized","params":{}}`)
			request := mustJSON(map[string]any{"id": 2, "method": "thread/start", "params": map[string]any{"cwd": home, "ephemeral": true, "approvalPolicy": "never", "config": map[string]any{"profiles": map[string]any{}, "mcp_servers.codex_app.enabled_tools": []string{"app_tool"}}}})
			response = call(request, "2")
			if !existing && (response.Error == nil || !strings.Contains(response.Error.Message, "invalid transport") || !strings.Contains(response.Error.Message, "mcp_servers.codex_app")) {
				t.Fatal("did not reproduce the missing-transport regression")
			}
			fixed, changed, err := normalizeDesktopAppMCP(request, func(string, string) (bool, error) { return existing, nil })
			if err != nil || changed == existing {
				t.Fatal(changed, err)
			}
			var second map[string]json.RawMessage
			_ = json.Unmarshal(fixed, &second)
			second["id"] = json.RawMessage("3")
			response = call(mustJSON(second), "3")
			if response.Error != nil {
				t.Fatal("native chat creation failed after compatibility check", response.Error.Message)
			}
			if len(response.Result) == 0 {
				t.Fatal("native server returned no created chat")
			}
		})
	}
}
