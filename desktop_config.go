package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// Older desktop clients request codex_app.enabled_tools even when their WebSocket
// server has no codex_app transport. That creates an invalid MCP table. Omit
// only the tool/enable selectors for an absent server; real server definitions,
// other configuration and all approval decisions must remain unchanged.
func normalizeDesktopAppMCP(data []byte, configured func(cwd, thread string) (bool, error)) ([]byte, bool, error) {
	var request map[string]json.RawMessage
	if json.Unmarshal(data, &request) != nil {
		return data, false, nil
	}
	var method string
	_ = json.Unmarshal(request["method"], &method)
	if method != "thread/start" && method != "thread/resume" && method != "thread/fork" {
		return data, false, nil
	}
	var params map[string]json.RawMessage
	if json.Unmarshal(request["params"], &params) != nil {
		return data, false, nil
	}
	var config map[string]json.RawMessage
	if json.Unmarshal(params["config"], &config) != nil || config == nil {
		return data, false, nil
	}

	const server = "mcp_servers.codex_app"
	// Avoid ambiguous mixtures of dotted and nested forms. They may contain a
	// real transport or deliberate server settings; fail open to the native parser.
	forms := 0
	var apply func()
	var scalarKeys []string
	for key, value := range config {
		if strings.HasPrefix(key, server+".") {
			if !validAppMCPSelector(strings.TrimPrefix(key, server+"."), value) {
				return data, false, nil
			}
			scalarKeys = append(scalarKeys, key)
		}
	}
	if len(scalarKeys) != 0 {
		forms++
		apply = func() {
			for _, key := range scalarKeys {
				delete(config, key)
			}
		}
	}
	if value, ok := config[server]; ok {
		var entry map[string]json.RawMessage
		if json.Unmarshal(value, &entry) != nil || !onlyAppMCPSelectors(entry) {
			return data, false, nil
		}
		for key := range config {
			if bytes.HasPrefix([]byte(key), []byte(server+".")) {
				return data, false, nil
			}
		}
		forms++
		apply = func() { delete(config, server) }
	}
	if value, ok := config["mcp_servers"]; ok {
		var servers map[string]json.RawMessage
		if json.Unmarshal(value, &servers) != nil {
			return data, false, nil
		}
		if entry, ok := servers["codex_app"]; ok {
			var settings map[string]json.RawMessage
			if json.Unmarshal(entry, &settings) != nil || !onlyAppMCPSelectors(settings) {
				return data, false, nil
			}
			forms++
			apply = func() {
				delete(servers, "codex_app")
				if len(servers) == 0 {
					delete(config, "mcp_servers")
				} else {
					config["mcp_servers"] = mustJSON(servers)
				}
			}
		}
	}
	if forms != 1 {
		return data, false, nil
	}
	// A request that supplies profiles may provide its own transport there.
	if value, ok := config["profile"]; ok && !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		return data, false, nil
	}
	if value, ok := config["profiles"]; ok && !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		var profiles map[string]json.RawMessage
		if json.Unmarshal(value, &profiles) != nil || len(profiles) != 0 {
			return data, false, nil
		}
	}
	var cwd, thread string
	_ = json.Unmarshal(params["cwd"], &cwd)
	_ = json.Unmarshal(params["threadId"], &thread)
	present, err := configured(cwd, thread)
	if err != nil || present {
		return data, false, err
	}
	apply()
	params["config"] = mustJSON(config)
	request["params"] = mustJSON(params)
	return mustJSON(request), true, nil
}

func jsonBoolean(raw json.RawMessage) bool {
	value := bytes.TrimSpace(raw)
	return bytes.Equal(value, []byte("true")) || bytes.Equal(value, []byte("false"))
}

func validAppMCPSelector(key string, raw json.RawMessage) bool {
	if key == "enabled" {
		return jsonBoolean(raw)
	}
	if key == "enabled_tools" {
		var tools []string
		return len(bytes.TrimSpace(raw)) != 0 && bytes.TrimSpace(raw)[0] == '[' && json.Unmarshal(raw, &tools) == nil
	}
	return false
}

func onlyAppMCPSelectors(settings map[string]json.RawMessage) bool {
	if len(settings) == 0 {
		return false
	}
	for key, value := range settings {
		if !validAppMCPSelector(key, value) {
			return false
		}
	}
	return true
}

func desktopServerMCPs(ctx context.Context, path, cwd, thread string) (map[string]json.RawMessage, error) {
	rpc, err := connectRPC(ctx, path)
	if err != nil {
		return nil, err
	}
	defer rpc.Close()
	if cwd == "" && thread != "" {
		stored, err := rpc.thread(ctx, thread)
		if err != nil {
			return nil, err
		}
		cwd = stored.Cwd
	}
	params := map[string]any{"includeLayers": false}
	if cwd != "" {
		params["cwd"] = cwd
	}
	var result struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	if err := rpc.call(ctx, "config/read", params, &result); err != nil {
		return nil, err
	}
	if result.Config == nil {
		return nil, errors.New("Codex did not return an effective configuration")
	}
	var servers map[string]json.RawMessage
	if raw, ok := result.Config["mcp_servers"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if err := json.Unmarshal(raw, &servers); err != nil {
			return nil, err
		}
	}
	return servers, nil
}
