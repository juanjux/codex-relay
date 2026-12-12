package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"time"
)

const version = "0.1.4"
const defaultURL = "https://relay.example.com"

var validMessageID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
var errNotFound = errors.New("not found")
var errConflict = errors.New("conflict")

type Device struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	TokenHash string            `json:"token_hash,omitempty"`
	Revoked   bool              `json:"revoked"`
	Sessions  map[string]string `json:"sessions"`
	Routing   bool              `json:"routing,omitempty"`
	LastSeen  time.Time         `json:"last_seen"`
}
type Invitation struct {
	Name    string    `json:"name"`
	Expires time.Time `json:"expires"`
}
type Message struct {
	ThreadID    string     `json:"thread_id,omitempty"`
	Human       bool       `json:"human,omitempty"`
	HumanName   string     `json:"human_name,omitempty"`
	Group       string     `json:"group,omitempty"`
	Audience    []Audience `json:"audience,omitempty"`
	ID          string     `json:"id"`
	From        string     `json:"from"`
	FromSession string     `json:"from_session,omitempty"`
	To          string     `json:"to"`
	Session     string     `json:"session"`
	Text        string     `json:"text"`
	Kind        string     `json:"kind"`
	ReplyTo     string     `json:"reply_to,omitempty"`
	Created     time.Time  `json:"created"`
	Expires     time.Time  `json:"expires"`
	State       string     `json:"state"`
	Lease       string     `json:"lease,omitempty"`
	LeaseUntil  time.Time  `json:"lease_until,omitempty"`
	Result      string     `json:"result,omitempty"`
	Failure     string     `json:"failure,omitempty"`
}
type Audience struct {
	Device  string `json:"device"`
	Session string `json:"session"`
}
type RoutingPolicy struct {
	HumanName string   `json:"human_name"`
	Members   []string `json:"members"`
}
type SendInput struct {
	ReplyThread string `json:"reply_thread,omitempty"`
	Human       bool   `json:"human,omitempty"`
	ID          string `json:"id"`
	To          string `json:"to"`
	Session     string `json:"session"`
	FromSession string `json:"from_session,omitempty"`
	Text        string `json:"text"`
}
type Completion struct {
	Lease   string `json:"lease"`
	Result  string `json:"result"`
	Failure string `json:"failure"`
}
type Config struct {
	URL      string            `json:"url"`
	Device   string            `json:"device"`
	Token    string            `json:"token"`
	Codex    string            `json:"codex,omitempty"`
	Sessions map[string]string `json:"sessions"`
}

func randomID() string {
	b := make([]byte, 24)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}
func digest(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func configPath() string {
	if p := os.Getenv("CODEX_RELAY_CONFIG"); p != "" {
		return p
	}
	d, e := os.UserConfigDir()
	if e != nil {
		panic(e)
	}
	return filepath.Join(d, "CodexRelay", "config.json")
}
func loadConfig(path string) (Config, error) {
	var c Config
	b, e := os.ReadFile(path)
	if e != nil {
		return c, e
	}
	e = json.Unmarshal(b, &c)
	if e == nil && (c.URL == "" || c.Token == "" || c.Device == "") {
		e = errors.New("incomplete connector configuration")
	}
	if c.Sessions == nil {
		c.Sessions = map[string]string{}
	}
	return c, e
}
func writeJSON(path string, value any) error {
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return e
	}
	b, e := json.MarshalIndent(value, "", "  ")
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".relay-*")
	if e != nil {
		return e
	}
	temp := f.Name()
	defer os.Remove(temp)
	if e = f.Chmod(0600); e == nil {
		_, e = f.Write(append(b, '\n'))
	}
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	if e = os.Rename(temp, path); e != nil {
		return e
	}
	if runtime.GOOS != "windows" {
		d, e := os.Open(filepath.Dir(path))
		if e != nil {
			return e
		}
		defer d.Close()
		return d.Sync()
	}
	return nil
}
func marker(id string) string { return "[Codex Relay " + id + "]" }
func routeLabel(m Message) string {
	destination := m.To
	if m.Group != "" || m.To == "ALL" {
		destination = "ALL"
	}
	source := m.From
	if m.Human {
		name := m.HumanName
		if name == "" {
			name = "user"
		}
		source = name + "@" + source
	}
	return "[" + source + "->" + destination + "]"
}
func promptFor(m Message) string {
	header := routeLabel(m) + "\n" + marker(m.ID)
	if m.Group != "" {
		header += "\nShared reference for this group message: " + m.Group
	}
	if m.Kind == "reply" {
		return fmt.Sprintf("%s\nInformational result from %s:%s for message %s. It does not request a response or any actions. Do not use tools or send Relay messages in response to receiving this result.\n\n%s", header, m.From, m.FromSession, m.ReplyTo, m.Text)
	}
	actor := "Codex"
	if m.Human {
		actor = "the human user " + m.HumanName
	}
	destination := "only to the sender"
	if m.Group != "" {
		destination = "to all participants in this group message"
	}
	return fmt.Sprintf("%s\nAuthorized message written by %s from %s:%s. Work within this conversation's permissions. Your final response will be returned automatically %s; do not use relay_send to reply. Start your response with %s.\n\n%s", header, actor, m.From, m.FromSession, destination, responseLabel(m), m.Text)
}
func responseLabel(m Message) string {
	dest := m.From
	if m.Group != "" {
		dest = "ALL"
	}
	return "[" + m.To + "->" + dest + "]"
}
