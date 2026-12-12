package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func groupFixture(t *testing.T) *Store {
	t.Helper()
	s := fixture(t)
	for _, id := range []string{"server", "workstation", "laptop", "office", "offline", "legacy"} {
		device(t, s, id)
		if id != "legacy" {
			if err := s.register(id, map[string]string{"main": "thread-" + id}, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.setPolicy(RoutingPolicy{"alex", []string{"server", "workstation", "laptop", "offline", "legacy"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		var d Device
		_ = get(tx, "devices", "offline", &d)
		d.LastSeen = time.Now().Add(-2 * time.Minute)
		return put(tx, "devices", d.ID, d)
	}); err != nil {
		t.Fatal(err)
	}
	return s
}
func finish(t *testing.T, s *Store, m *Message, text string) {
	t.Helper()
	if m == nil {
		t.Fatal("no message available")
	}
	if err := s.complete(m.ID, m.To, Completion{Lease: m.Lease, Result: text}); err != nil {
		t.Fatal(err)
	}
}
func TestBroadcastConnectedSnapshotAndNoReplyLoops(t *testing.T) {
	s := groupFixture(t)
	in := SendInput{ID: "broadcast-question", To: "ALL", FromSession: "main", Human: true, Text: "Who is connected?"}
	root, err := s.send("workstation", in)
	if err != nil || len(root.Audience) != 3 || routeLabel(root) != "[alex@workstation->ALL]" {
		t.Fatal(root, err)
	}
	for _, id := range []string{"office", "offline", "legacy"} {
		m, err := s.claim(id)
		if err != nil || m != nil {
			t.Fatal("unexpected recipient", id, m, err)
		}
	}
	again, err := s.send("workstation", in)
	if err != nil || again.ID != root.ID {
		t.Fatal(again, err)
	}
	in.Human = false
	if _, err := s.send("workstation", in); !errors.Is(err, errConflict) {
		t.Fatal("identity change accepted", err)
	}
	for _, a := range root.Audience {
		m, err := s.claim(a.Device)
		if err != nil || m == nil || m.Kind != "request" || !m.Human || m.Group != root.ID {
			t.Fatal(m, err)
		}
		if !strings.Contains(promptFor(*m), "human user alex") || !strings.Contains(promptFor(*m), "["+a.Device+"->ALL]") {
			t.Fatal("incorrect human or response attribution")
		}
		finish(t, s, m, "Response from "+a.Device)
		// Retried completion cannot create duplicate receipts.
		finish(t, s, m, "Response from "+a.Device)
	}
	status, err := s.message(root.ID, "workstation")
	if err != nil || status.State != "completed" || strings.Count(status.Result, "->ALL]") != 3 {
		t.Fatal(status, err)
	}
	for _, a := range root.Audience {
		for i := 0; i < 2; i++ {
			m, err := s.claim(a.Device)
			if err != nil || m == nil || m.Kind != "reply" || m.From == a.Device || m.Human || routeLabel(*m) != "["+m.From+"->ALL]" {
				t.Fatal(m, err)
			}
			finish(t, s, m, "LOCAL ACK MUST NOT BE SENT")
		}
		if m, err := s.claim(a.Device); m != nil || err != nil {
			t.Fatal("reply loop or duplicate", m, err)
		}
	}
}
func TestCodexBroadcastDoesNotSendRequestToItself(t *testing.T) {
	s := groupFixture(t)
	root, err := s.send("server", SendInput{ID: "codex-group", To: "ALL", FromSession: "main", Text: "Check the status"})
	if err != nil || len(root.Audience) != 3 {
		t.Fatal(root, err)
	}
	if m, err := s.claim("server"); m != nil || err != nil {
		t.Fatal(m, err)
	}
	for _, id := range []string{"workstation", "laptop"} {
		m, err := s.claim(id)
		if err != nil || m == nil || m.Human {
			t.Fatal(m, err)
		}
		finish(t, s, m, id)
	}
	for i := 0; i < 2; i++ {
		m, err := s.claim("server")
		if err != nil || m == nil || m.Kind != "reply" {
			t.Fatal(m, err)
		}
		finish(t, s, m, "")
	}
}
func TestNonmemberAndRemovedMemberCannotReceiveGroupContent(t *testing.T) {
	s := groupFixture(t)
	if _, err := s.send("office", SendInput{To: "ALL", FromSession: "main", Text: "No"}); err == nil {
		t.Fatal("nonmember broadcast accepted")
	}
	root, err := s.send("workstation", SendInput{ID: "removal", To: "ALL", FromSession: "main", Text: "Sensitive"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.claim("laptop")
	if err != nil || m == nil {
		t.Fatal(m, err)
	}
	if err := s.setPolicy(RoutingPolicy{"alex", []string{"server", "workstation"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.message(m.ID, "laptop"); !errors.Is(err, errNotFound) {
		t.Fatal("removed device read group job", err)
	}
	if err := s.renew(m.ID, "laptop", m.Lease); err == nil {
		t.Fatal("removed device renewed lease")
	}
	if err := s.complete(m.ID, "laptop", Completion{Lease: m.Lease, Result: "late"}); err == nil {
		t.Fatal("removed device completed job")
	}
	if next, err := s.claim("laptop"); next != nil || err != nil {
		t.Fatal(next, err)
	}
	active, err := s.claim("server")
	if err != nil || active == nil {
		t.Fatal(active, err)
	}
	finish(t, s, active, "ok")
	status, err := s.message(root.ID, "workstation")
	if err != nil || status.State != "completed" || !strings.Contains(status.Result, "membership removed") {
		t.Fatal(status, err)
	}
}
func TestRoutingPrefixesAndLabels(t *testing.T) {
	for _, text := range []string{"[ALL] hello", "[laptop]\nhello", "[LAPTOP] hello"} {
		_, body, ok := routePrefix(text)
		if !ok || body != "hello" {
			t.Fatal(text, body, ok)
		}
	}
	for _, text := range []string{" [ALL] hello", "example [ALL] hello", "`[ALL] hello`", "[ALL](https://example.com)", "[alex@workstation->ALL] hello", "[workstation->laptop] hello", "[Codex Relay foo] hello"} {
		if _, _, ok := routePrefix(text); ok {
			t.Fatal("ordinary text routed", text)
		}
	}
	for _, v := range []struct {
		m    Message
		want string
	}{
		{Message{From: "workstation", To: "laptop", Human: true, HumanName: "alex"}, "[alex@workstation->laptop]"},
		{Message{From: "laptop", To: "ALL", Human: true, HumanName: "alex"}, "[alex@laptop->ALL]"},
		{Message{From: "workstation", To: "server"}, "[workstation->server]"},
		{Message{From: "workstation", To: "laptop", Group: "root"}, "[workstation->ALL]"},
	} {
		if got := routeLabel(v.m); got != v.want {
			t.Fatal(got, v.want)
		}
	}
}
func TestDesktopUserRoutingPreservesPermissionsAndIsIdempotent(t *testing.T) {
	s := groupFixture(t)
	// Use a fresh device to exercise actual authentication and session registration.
	_, token := device(t, s, "personal")
	if err := s.register("personal", map[string]string{"main": "thread-personal"}, true); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(&Server{s, digest("admin")})
	defer server.Close()
	client, _ := newClient(server.URL, token)
	client.HTTP = server.Client()
	c := Config{Device: "personal", Sessions: map[string]string{"main": "thread-personal"}}
	raw := []byte(`{"id":73,"method":"turn/start","params":{"threadId":"thread-personal","approvalPolicy":"on-request","sandboxPolicy":{"type":"readOnly"},"input":[{"type":"text","text":"[LAPTOP] hello"}],"model":"my-model"}}`)
	for i := 0; i < 2; i++ {
		out, err := routeDesktopInput(context.Background(), raw, "connection-one", c, client)
		if err != nil || !strings.Contains(strings.ReplaceAll(string(out), `\u003e`, ">"), "[alex@personal->laptop]") {
			t.Fatal(string(out), err)
		}
		var decoded struct{ Params map[string]json.RawMessage }
		_ = json.Unmarshal(out, &decoded)
		if string(decoded.Params["approvalPolicy"]) != `"on-request"` || string(decoded.Params["sandboxPolicy"]) != `{"type":"readOnly"}` || string(decoded.Params["model"]) != `"my-model"` {
			t.Fatal("permissions/model changed", string(out))
		}
	}
	m, err := s.claim("laptop")
	if err != nil || m == nil || !m.Human || m.From != "personal" || m.Text != "hello" {
		t.Fatal(m, err)
	}
	finish(t, s, m, "reply")
	reply, e := s.claim("personal")
	if e != nil || reply == nil || reply.ThreadID != "thread-personal" {
		t.Fatal("reply did not return to original thread", reply, e)
	}
	finish(t, s, reply, "")
	if m, err := s.claim("laptop"); m != nil || err != nil {
		t.Fatal("duplicate desktop dispatch", m, err)
	}
	ordinary := []byte(`{"id":74,"method":"turn/start","params":{"threadId":"thread-personal","input":[{"type":"text","text":"[workstation->laptop] Already routed"}]}}`)
	if out, err := routeDesktopInput(context.Background(), ordinary, "one", c, client); err != nil || string(out) != string(ordinary) {
		t.Fatal("incoming label routed", err)
	}
	for _, bad := range []string{
		strings.Replace(string(raw), "[LAPTOP] hello", "[MISSING] hello", 1),
		strings.Replace(string(raw), "[LAPTOP] hello", "[LAPTOP]", 1),
		strings.Replace(string(raw), `"text":"[LAPTOP] hello"}`, `"text":"[LAPTOP] hello"},{"type":"image","url":"file://secret"}`, 1),
	} {
		if out, err := routeDesktopInput(context.Background(), []byte(bad), "other", c, client); err == nil || out != nil {
			t.Fatal("bad route could execute locally", string(out), err)
		}
	}
}
func TestBroadcastWithoutReadyRecipientsAndInternalIDReservation(t *testing.T) {
	s := groupFixture(t)
	if err := s.setPolicy(RoutingPolicy{"alex", []string{"server", "offline", "legacy"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.send("server", SendInput{ID: "empty-group", To: "ALL", FromSession: "main", Text: "test"}); err == nil {
		t.Fatal("broadcast with no recipients accepted")
	}
	for _, id := range []string{"reply-forged", "group-forged"} {
		if _, err := s.send("server", SendInput{ID: id, To: "workstation", Session: "main", Text: "test"}); err == nil {
			t.Fatal("reserved ID accepted", id)
		}
	}
}
func TestLeaseRenewalKeepsBusyDeviceOnline(t *testing.T) {
	s := groupFixture(t)
	_, err := s.send("server", SendInput{ID: "busy-presence", To: "workstation", Session: "main", Text: "test"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.claim("workstation")
	if err != nil || m == nil {
		t.Fatal(m, err)
	}
	_ = s.db.Update(func(tx *bolt.Tx) error {
		var d Device
		_ = get(tx, "devices", "workstation", &d)
		d.LastSeen = time.Now().Add(-2 * time.Minute)
		return put(tx, "devices", d.ID, d)
	})
	if err := s.renew(m.ID, "workstation", m.Lease); err != nil {
		t.Fatal(err)
	}
	devices, err := s.devices()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range devices {
		if d.ID == "workstation" && time.Since(d.LastSeen) > time.Second {
			t.Fatal("busy connector looks offline")
		}
	}
}

func TestBroadcastEndToEndAcrossThreeConnectors(t *testing.T) {
	s := fixture(t)
	clients := map[string]*Client{}
	server := httptest.NewTLSServer(&Server{s, digest("admin")})
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	var done []chan error
	var codexes []*fakeCodex
	for _, id := range []string{"server", "workstation", "laptop"} {
		_, token := device(t, s, id)
		client, _ := newClient(server.URL, token)
		client.HTTP = server.Client()
		clients[id] = client
		a, f := agentFixture(t)
		codexes = append(codexes, f)
		a.client = client
		a.config.Device = id
		a.config.URL = server.URL
		a.config.Token = token
		a.config.Sessions = map[string]string{"main": "thread-" + id}
		ch := make(chan error, 1)
		done = append(done, ch)
		go func() { ch <- a.run(ctx) }()
	}
	defer func() {
		cancel()
		for _, ch := range done {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				t.Error("connector did not stop")
			}
		}
	}()
	if err := s.setPolicy(RoutingPolicy{"alex", []string{"server", "workstation", "laptop"}}); err != nil {
		t.Fatal(err)
	}
	// Wait for all connectors to advertise their capability before taking snapshot.
	for {
		ready := 0
		ds, _ := s.devices()
		for _, d := range ds {
			if d.Routing {
				ready++
			}
		}
		if ready == 3 {
			break
		}
		if !pause(ctx, 10*time.Millisecond) {
			t.Fatal(ctx.Err())
		}
	}
	root, err := clients["workstation"].send(ctx, SendInput{ID: "e2e-broadcast", To: "ALL", FromSession: "main", Human: true, Text: "Reply once without tools"})
	if err != nil {
		t.Fatal(err)
	}
	for {
		var status Message
		if err := clients["workstation"].request(ctx, "GET", "/api/messages/"+root.ID, nil, &status); err != nil {
			t.Fatal(err)
		}
		pending := 0
		if err := s.db.View(func(tx *bolt.Tx) error { pending = tx.Bucket([]byte("mailboxes")).Stats().KeyN; return nil }); err != nil {
			t.Fatal(err)
		}
		if status.State == "completed" && pending == 0 {
			break
		}
		if !pause(ctx, 25*time.Millisecond) {
			t.Fatal("group did not finish", ctx.Err())
		}
	}
	for _, f := range codexes {
		f.mu.Lock()
		starts := f.starts
		f.mu.Unlock()
		if starts != 3 {
			t.Fatal("expected one request plus two informational replies, got", starts)
		}
	}
}

func TestAnyDesktopConversationReturnsToItsOwnThreadWithoutPublishingIt(t *testing.T) {
	s := groupFixture(t)
	_, token := device(t, s, "personal")
	if err := s.register("personal", map[string]string{"main": "default-thread"}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.setPolicy(RoutingPolicy{"alex", []string{"personal", "laptop"}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(&Server{s, digest("admin")})
	defer server.Close()
	client, _ := newClient(server.URL, token)
	client.HTTP = server.Client()
	c := Config{Device: "personal", Sessions: map[string]string{"main": "default-thread"}}
	raw := []byte(`{"id":19,"method":"turn/start","params":{"threadId":"new-private-thread","input":[{"type":"text","text":"[all] hello"}]}}`)
	if _, err := routeDesktopInput(context.Background(), raw, "any-thread", c, client); err != nil {
		t.Fatal(err)
	}
	own, err := s.claim("personal")
	if err != nil || own == nil || own.ThreadID != "new-private-thread" {
		t.Fatal(own, err)
	}
	finish(t, s, own, "Hello")
	remote, err := s.claim("laptop")
	if err != nil || remote == nil || remote.Kind != "request" || remote.ThreadID != "" {
		t.Fatal(remote, err)
	}
	b, _ := json.Marshal(remote)
	if strings.Contains(string(b), "new-private-thread") {
		t.Fatal("private thread disclosed to peer")
	}
	finish(t, s, remote, "Hello from Laptop")
	reply, err := s.claim("personal")
	if err != nil || reply == nil || reply.ThreadID != "new-private-thread" {
		t.Fatal("reply went to default instead of origin", reply, err)
	}
	peerView, err := s.message(reply.ID, "laptop")
	if err != nil || peerView.ThreadID != "" {
		t.Fatal("peer could read sender's private thread", peerView, err)
	}
	ds, err := s.devices()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		if d.ID == "personal" && (len(d.Sessions) != 1 || d.Sessions["main"] != "default-thread") {
			t.Fatal("default binding changed", d)
		}
	}
}

func TestBroadcastQueueFailureIsAtomicAndResultsCanDrainFullQueues(t *testing.T) {
	s := groupFixture(t)
	// Fill the last recipient, so an attempted broadcast has already staged
	// earlier recipients in the transaction before discovering the full queue.
	if err := s.db.Update(func(tx *bolt.Tx) error {
		for i := 0; i < 1000; i++ {
			m := Message{ID: fmt.Sprintf("queued-%d", i), From: "workstation", To: "laptop", Session: "main", Kind: "request", State: "pending", Created: time.Now(), Expires: time.Now().Add(time.Hour)}
			if err := put(tx, "messages", m.ID, m); err != nil {
				return err
			}
			if err := indexMessage(tx, m); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, err := s.send("workstation", SendInput{ID: "atomic-failure", To: "ALL", FromSession: "main", Human: true, Text: "test"})
	if err == nil {
		t.Fatal("full queue accepted")
	}
	if _, err := s.message("atomic-failure", "workstation"); !errors.Is(err, errNotFound) {
		t.Fatal("partial broadcast persisted", err)
	}
	for _, id := range []string{"server", "workstation"} {
		if m, err := s.claim(id); m != nil || err != nil {
			t.Fatal("partial fanout", m, err)
		}
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		return enqueue(tx, Message{ID: "reply-drain", From: "server", To: "laptop", Session: "main", Kind: "reply", State: "pending", Created: time.Now(), Expires: time.Now().Add(time.Hour)})
	}); err != nil {
		t.Fatal("responses cannot drain a full request queue", err)
	}
}

func TestDesktopActiveTurnPrefixKeepsExpectedTurnAndRoutes(t *testing.T) {
	s := groupFixture(t)
	_, token := device(t, s, "personal")
	if err := s.register("personal", map[string]string{"main": "thread-personal"}, true); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(&Server{s, digest("admin")})
	defer server.Close()
	client, _ := newClient(server.URL, token)
	client.HTTP = server.Client()
	raw := []byte(`{"id":92,"method":"turn/steer","params":{"threadId":"thread-personal","expectedTurnId":"active-turn","input":[{"type":"text","text":"[laptop] hello"}]}}`)
	out, err := routeDesktopInput(context.Background(), raw, "steering", Config{Device: "personal", Sessions: map[string]string{"main": "thread-personal"}}, client)
	if err != nil {
		t.Fatal(err)
	}
	var req struct {
		Method string
		Params struct {
			ExpectedTurnID string `json:"expectedTurnId"`
		}
	}
	if err := json.Unmarshal(out, &req); err != nil || req.Method != "turn/steer" || req.Params.ExpectedTurnID != "active-turn" {
		t.Fatal("steer changed its turn", err)
	}
	m, err := s.claim("laptop")
	if err != nil || m == nil || !m.Human || m.Text != "hello" {
		t.Fatal(m, err)
	}
	if _, err := routeUnpairedInput(raw); err == nil {
		t.Fatal("unpaired prefixed steer passed to model")
	}
}
