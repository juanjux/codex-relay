package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

func serveMCP(config Config, client *Client) error {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if e := json.Unmarshal(scanner.Bytes(), &req); e != nil {
			return e
		}
		if len(req.ID) == 0 {
			continue
		}
		response := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		var result any
		var problem error
		switch req.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.ProtocolVersion == "" {
				p.ProtocolVersion = "2024-11-05"
			}
			result = map[string]any{"protocolVersion": p.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "codex-relay", "version": version}, "instructions": "Authorized communication between devices. Use relay_send only when the user asks you to communicate or delegate a task. Each request receives an automatic response; do not respond with another send unless explicitly asked. Destinations are device:alias (or device, using main) and ALL to broadcast to connected group members. Messages carry [device->destination] labels; messages sent by the user from the app carry [user@device->destination]. Never identify yourself as human. Group responses are distributed automatically; do not forward them. If the user types an [ALL] or [DEVICE] prefix in a CLI without the desktop connector, you may send it with relay_send, but it will still be attributed to Codex; automatic human attribution requires the app to be opened from Relay."}
		case "ping":
			result = map[string]any{}
		case "tools/list":
			result = map[string]any{"tools": []any{
				map[string]any{"name": "relay_devices", "description": "List paired devices and available session aliases.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}},
				map[string]any{"name": "relay_send", "description": "Send a request to an authorized session on another device. Its final response returns to source_session. Returns an identifier that can be queried with relay_message.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"destination": map[string]string{"type": "string", "description": "device[:alias] or ALL"}, "source_session": map[string]string{"type": "string", "description": "Local alias for this conversation, usually main"}, "message": map[string]string{"type": "string"}}, "required": []string{"destination", "source_session", "message"}, "additionalProperties": false}},
				map[string]any{"name": "relay_message", "description": "Look up the status and result of a sent or received message.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"id": map[string]string{"type": "string"}}, "required": []string{"id"}, "additionalProperties": false}},
			}}
		case "tools/call":
			var p struct {
				Name      string            `json:"name"`
				Arguments map[string]string `json:"arguments"`
			}
			if e := json.Unmarshal(req.Params, &p); e != nil {
				problem = e
				break
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			var out any
			switch p.Name {
			case "relay_devices":
				problem = client.request(ctx, "GET", "/api/devices", nil, &out)
			case "relay_message":
				problem = client.request(ctx, "GET", "/api/messages/"+p.Arguments["id"], nil, &out)
			case "relay_send":
				to, alias, parseErr := destination(p.Arguments["destination"])
				source := p.Arguments["source_session"]
				if parseErr != nil || config.Sessions[source] == "" {
					problem = fmt.Errorf("destination must be device[:alias] or ALL and source_session must be a bound local alias")
				} else {
					out, problem = client.send(ctx, SendInput{ID: randomID(), To: to, Session: alias, FromSession: source, Text: p.Arguments["message"]})
				}
			default:
				problem = fmt.Errorf("unknown tool")
			}
			cancel()
			if problem != nil {
				result = map[string]any{"content": []any{map[string]string{"type": "text", "text": problem.Error()}}, "isError": true}
				problem = nil
			} else {
				b, _ := json.Marshal(out)
				result = map[string]any{"content": []any{map[string]string{"type": "text", "text": string(b)}}}
			}
		default:
			problem = fmt.Errorf("unknown method")
		}
		if problem != nil {
			response["error"] = map[string]any{"code": -32601, "message": problem.Error()}
		} else {
			response["result"] = result
		}
		if e := json.NewEncoder(os.Stdout).Encode(response); e != nil {
			return e
		}
	}
	return scanner.Err()
}
