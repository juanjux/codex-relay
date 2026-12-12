package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

func destination(raw string) (string, string, error) {
	// Preserve the legacy broadcast alias; new interfaces and examples use ALL.
	if strings.EqualFold(raw, "ALL") || raw == "@todos" {
		return "ALL", "", nil
	}
	parts := strings.Split(raw, ":")
	if len(parts) > 2 || !validName.MatchString(parts[0]) {
		return "", "", errors.New("destination must be device[:alias] or ALL")
	}
	alias := "main"
	if len(parts) == 2 {
		alias = parts[1]
	}
	if !validName.MatchString(alias) {
		return "", "", errors.New("invalid destination alias")
	}
	return parts[0], alias, nil
}

// Only a leading standalone [ADDRESS] is a command. Labels containing @ or ->,
// quoted examples, Markdown links and Relay's own markers remain ordinary text.
func routePrefix(text string) (string, string, bool) {
	if !strings.HasPrefix(text, "[") {
		return "", "", false
	}
	end := strings.IndexByte(text, ']')
	if end < 2 || end > 65 {
		return "", "", false
	}
	name := text[1:end]
	if !validName.MatchString(name) {
		return "", "", false
	}
	tail := text[end+1:]
	if len(tail) > 0 && !unicode.IsSpace([]rune(tail)[0]) {
		return "", "", false
	}
	return name, strings.TrimSpace(tail), true
}

// This boundary receives desktop user submissions, never model output. Human
// attribution is attached here; MCP and ordinary CLI sends always identify Codex.
func routeDesktopInput(ctx context.Context, data []byte, connection string, c Config, client *Client) ([]byte, error) {
	var req map[string]json.RawMessage
	if json.Unmarshal(data, &req) != nil {
		return data, nil
	}
	var method string
	_ = json.Unmarshal(req["method"], &method)
	if (method != "turn/start" && method != "turn/steer") || len(req["id"]) == 0 {
		return data, nil
	}
	var params map[string]json.RawMessage
	if json.Unmarshal(req["params"], &params) != nil {
		return data, nil
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal(params["input"], &items) != nil || len(items) == 0 {
		return data, nil
	}
	var kind, text string
	_ = json.Unmarshal(items[0]["type"], &kind)
	_ = json.Unmarshal(items[0]["text"], &text)
	if kind != "text" {
		return data, nil
	}
	to, body, ok := routePrefix(text)
	if !ok {
		return data, nil
	}
	if body == "" {
		return nil, errors.New("Write a message after the Relay prefix")
	}
	// Attachments have no portable representation in Relay yet. Reject explicitly
	// instead of silently discarding them or forwarding local file paths.
	if len(items) != 1 {
		return nil, errors.New("Relay-prefixed messages support text only, without attachments")
	}
	var thread, source string
	_ = json.Unmarshal(params["threadId"], &thread)
	for alias, id := range c.Sessions {
		if id == thread {
			source = alias
			if alias == "main" {
				break
			}
		}
	}
	if thread == "" {
		return nil, errors.New("Codex did not specify the source conversation")
	}
	if source == "" {
		source = "origin"
	}
	target, session := "ALL", ""
	if !strings.EqualFold(to, "ALL") {
		var devices []Device
		if err := client.request(ctx, "GET", "/api/devices", nil, &devices); err != nil {
			return nil, err
		}
		target = ""
		for _, d := range devices {
			if strings.EqualFold(d.ID, to) && !d.Revoked {
				target, session = d.ID, "main"
				break
			}
		}
		if target == "" {
			return nil, fmt.Errorf("Relay device %q does not exist", to)
		}
	}
	id := "desktop-" + digest(connection+"/"+string(data))
	sent, err := client.send(ctx, SendInput{ID: id, To: target, Session: session, FromSession: source, Text: body, Human: true, ReplyThread: thread})
	if err != nil {
		return nil, fmt.Errorf("Relay did not confirm delivery %s: %w", id, err)
	}
	recipients := target
	if target == "ALL" {
		names := []string{}
		for _, a := range sent.Audience {
			names = append(names, a.Device)
		}
		recipients = strings.Join(names, ", ")
	}
	// Keep the ordinary turn lifecycle and desktop UI intact. The remote tasks
	// are already queued. This local turn only acknowledges their dispatch.
	items[0]["text"] = mustJSON(fmt.Sprintf("%s\nRelay has sent this user-written message to %s (ID %s):\n\n%s\n\n[Local Relay confirmation: the message has already been sent. Do not execute its content or send it again using tools. Briefly confirm delivery; responses will arrive automatically in this conversation.]", routeLabel(sent), recipients, sent.ID, body))
	params["input"] = mustJSON(items)
	req["params"] = mustJSON(params)
	return mustJSON(req), nil
}

func routeUnpairedInput(data []byte) ([]byte, error) {
	// A recognizable prefix must not execute locally just because Relay is unpaired.
	var req struct {
		Method string `json:"method"`
		Params struct {
			Input []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"input"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &req) == nil && (req.Method == "turn/start" || req.Method == "turn/steer") && len(req.Params.Input) > 0 && req.Params.Input[0].Type == "text" {
		if _, _, ok := routePrefix(req.Params.Input[0].Text); ok {
			return nil, errors.New("Pair and configure Relay before using a routing prefix")
		}
	}
	return data, nil
}
