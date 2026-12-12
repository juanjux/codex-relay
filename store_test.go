package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func fixture(t *testing.T) *Store {
	t.Helper()
	s, e := openStore(filepath.Join(t.TempDir(), "relay.db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = s.db.Close() })
	return s
}
func device(t *testing.T, s *Store, name string) (Device, string) {
	t.Helper()
	code, e := s.invite(name)
	if e != nil {
		t.Fatal(e)
	}
	d, token, e := s.enroll(code)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.sessions(d.ID, map[string]string{"main": "thread-" + name}); e != nil {
		t.Fatal(e)
	}
	return d, token
}
func sendFixture(t *testing.T, s *Store, source bool) Message {
	t.Helper()
	from := ""
	if source {
		from = "main"
	}
	m, e := s.send("a", SendInput{ID: "request-123", To: "b", Session: "main", FromSession: from, Text: "Check the local test fixture"})
	if e != nil {
		t.Fatal(e)
	}
	return m
}

func TestPairingSingleUseAndRevocation(t *testing.T) {
	s := fixture(t)
	code, e := s.invite("laptop")
	if e != nil {
		t.Fatal(e)
	}
	d, token, e := s.enroll(code)
	if e != nil {
		t.Fatal(e)
	}
	if _, _, e = s.enroll(code); e == nil {
		t.Fatal("pairing code reused")
	}
	if _, e = s.authenticate(token); e != nil {
		t.Fatal(e)
	}
	if _, e = s.authenticate("wrong"); e == nil {
		t.Fatal("invalid credential accepted")
	}
	if e = s.revoke(d.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = s.authenticate(token); e == nil {
		t.Fatal("revoked device authenticated")
	}
}
func TestExpiredInvitationRejected(t *testing.T) {
	s := fixture(t)
	code, e := s.invite("laptop")
	if e != nil {
		t.Fatal(e)
	}
	_ = s.db.Update(func(tx *bolt.Tx) error {
		return put(tx, "invitations", digest(code), Invitation{"laptop", time.Now().Add(-time.Second)})
	})
	if _, _, e = s.enroll(code); e == nil {
		t.Fatal("expired code accepted")
	}
}
func TestQueueSurvivesRestartAndIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relay.db")
	s, e := openStore(path)
	if e != nil {
		t.Fatal(e)
	}
	device(t, s, "a")
	device(t, s, "b")
	m := sendFixture(t, s, false)
	_ = s.db.Close()
	s, e = openStore(path)
	if e != nil {
		t.Fatal(e)
	}
	defer s.db.Close()
	again := sendFixture(t, s, false)
	if again.ID != m.ID {
		t.Fatal("duplicate ID changed")
	}
	claimed, e := s.claim("b")
	if e != nil || claimed == nil || claimed.ID != m.ID {
		t.Fatal(claimed, e)
	}
	if other, e := s.claim("b"); e != nil || other != nil {
		t.Fatal("message claimed twice", other, e)
	}
}
func TestOnlyOneConcurrentLease(t *testing.T) {
	s := fixture(t)
	device(t, s, "a")
	device(t, s, "b")
	sendFixture(t, s, false)
	var wg sync.WaitGroup
	results := make(chan *Message, 10)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, e := s.claim("b")
			if e != nil {
				t.Error(e)
			}
			results <- m
		}()
	}
	wg.Wait()
	close(results)
	count := 0
	for m := range results {
		if m != nil {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("%d leases", count)
	}
}
func TestExpiredLeaseReclaimedAndOldCompletionRejected(t *testing.T) {
	s := fixture(t)
	device(t, s, "a")
	device(t, s, "b")
	sendFixture(t, s, false)
	first, _ := s.claim("b")
	_ = s.db.Update(func(tx *bolt.Tx) error {
		first.LeaseUntil = time.Now().Add(-time.Second)
		return put(tx, "messages", first.ID, first)
	})
	second, _ := s.claim("b")
	if second == nil || second.Lease == first.Lease {
		t.Fatal("lease not replaced")
	}
	if e := s.complete(first.ID, "b", Completion{Lease: first.Lease}); !errors.Is(e, errConflict) {
		t.Fatal("old lease completed", e)
	}
}
func TestReplyExactlyOnceWithoutPingPong(t *testing.T) {
	s := fixture(t)
	device(t, s, "a")
	device(t, s, "b")
	sendFixture(t, s, true)
	m, _ := s.claim("b")
	completion := Completion{Lease: m.Lease, Result: "Verified"}
	if e := s.complete(m.ID, "b", completion); e != nil {
		t.Fatal(e)
	}
	if e := s.complete(m.ID, "b", completion); e != nil {
		t.Fatal(e)
	}
	reply, _ := s.claim("a")
	if reply == nil || reply.Kind != "reply" || reply.ReplyTo != m.ID {
		t.Fatal(reply)
	}
	if e := s.complete(reply.ID, "a", Completion{Lease: reply.Lease, Result: "Read"}); e != nil {
		t.Fatal(e)
	}
	if more, _ := s.claim("b"); more != nil {
		t.Fatal("reply generated another automatic message")
	}
	if more, _ := s.claim("a"); more != nil {
		t.Fatal("duplicate reply")
	}
}
func TestOtherDevicesCannotReadOrCompleteMessages(t *testing.T) {
	s := fixture(t)
	device(t, s, "a")
	device(t, s, "b")
	device(t, s, "c")
	m := sendFixture(t, s, false)
	if _, e := s.message(m.ID, "c"); !errors.Is(e, errNotFound) {
		t.Fatal(e)
	}
	leased, _ := s.claim("b")
	if e := s.complete(m.ID, "c", Completion{Lease: leased.Lease}); !errors.Is(e, errNotFound) {
		t.Fatal(e)
	}
}
func TestDestinationAndSourceBindingsRequired(t *testing.T) {
	s := fixture(t)
	device(t, s, "a")
	device(t, s, "b")
	for _, input := range []SendInput{{ID: "one", To: "b", Session: "unknown", Text: "test"}, {ID: "two", To: "b", Session: "main", FromSession: "unknown", Text: "test"}, {ID: "three", To: "b", Session: "main", Text: strings.Repeat("a", 32769)}} {
		if _, e := s.send("a", input); e == nil {
			t.Fatal("invalid message accepted", input.ID)
		}
	}
}
func TestHTTPSAndNoCredentialRedirect(t *testing.T) {
	for _, url := range []string{"http://example.com", "https://" + strings.Join([]string{"test-user", "test-password"}, ":") + "@example.invalid", "https://example.invalid?example=1"} {
		if e := validateURL(url); e == nil {
			t.Fatal("invalid URL accepted", url)
		}
	}
	for _, url := range []string{"https://example.com/relay", "http://127.0.0.1:9000", "http://[::1]:9000"} {
		if e := validateURL(url); e != nil {
			t.Fatal(e)
		}
	}
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("redirect was followed") }))
	defer destination.Close()
	source := httptest.NewServer(http.RedirectHandler(destination.URL, 302))
	defer source.Close()
	client, _ := newClient(source.URL, "secret")
	if e := client.request(context.Background(), "GET", "/anything", nil, nil); e == nil {
		t.Fatal("redirect accepted")
	}
}
func TestHTTPAuthenticationAndSenderCannotBeForged(t *testing.T) {
	s := fixture(t)
	_, token := device(t, s, "a")
	device(t, s, "b")
	server := httptest.NewServer(&Server{s, digest("admin-secret")})
	defer server.Close()
	client, _ := newClient(server.URL, "wrong")
	if e := client.request(context.Background(), "GET", "/api/devices", nil, nil); e == nil {
		t.Fatal("unauthenticated access")
	}
	client.Token = token
	var devices []Device
	if e := client.request(context.Background(), "GET", "/api/devices", nil, &devices); e != nil {
		t.Fatal(e)
	}
	b, _ := json.Marshal(devices)
	if strings.Contains(string(b), "token_hash") || strings.Contains(string(b), "thread-a") {
		t.Fatal("private metadata leaked")
	}
	if e := client.request(context.Background(), "POST", "/api/messages", map[string]string{"from": "admin", "id": "forged", "to": "b", "session": "main", "text": "do something"}, nil); e == nil {
		t.Fatal("forged sender accepted")
	}
}

func TestPendingIndexRebuildAfterUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relay.db")
	s, e := openStore(path)
	if e != nil {
		t.Fatal(e)
	}
	device(t, s, "a")
	device(t, s, "b")
	sendFixture(t, s, false)
	if e = s.db.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket([]byte("mailboxes")) }); e != nil {
		t.Fatal(e)
	}
	s.db.Close()
	s, e = openStore(path)
	if e != nil {
		t.Fatal(e)
	}
	defer s.db.Close()
	m, e := s.claim("b")
	if e != nil || m == nil || m.ID != "request-123" {
		t.Fatal(m, e)
	}
}
func TestPruningRemovesExpiredMessagesAndKeepsActiveLease(t *testing.T) {
	s := fixture(t)
	device(t, s, "a")
	device(t, s, "b")
	m := sendFixture(t, s, false)
	if e := s.db.Update(func(tx *bolt.Tx) error {
		m.Expires = time.Now().Add(-time.Hour)
		m.LeaseUntil = time.Now().Add(time.Minute)
		return put(tx, "messages", m.ID, m)
	}); e != nil {
		t.Fatal(e)
	}
	if e := s.prune(); e != nil {
		t.Fatal(e)
	}
	if _, e := s.message(m.ID, "a"); e != nil {
		t.Fatal("active lease was deleted", e)
	}
	_ = s.db.Update(func(tx *bolt.Tx) error {
		m.LeaseUntil = time.Now().Add(-time.Second)
		return put(tx, "messages", m.ID, m)
	})
	if e := s.prune(); e != nil {
		t.Fatal(e)
	}
	if _, e := s.message(m.ID, "a"); !errors.Is(e, errNotFound) {
		t.Fatal("expired message retained", e)
	}
	if m, e := s.claim("b"); e != nil || m != nil {
		t.Fatal(m, e)
	}
}
func TestRevocationAlsoBlocksAnAlreadyWaitingInbox(t *testing.T) {
	s := fixture(t)
	device(t, s, "a")
	device(t, s, "b")
	sendFixture(t, s, false)
	if e := s.revoke("b"); e != nil {
		t.Fatal(e)
	}
	if _, e := s.claim("b"); e == nil {
		t.Fatal("revoked device received queued work")
	}
}
