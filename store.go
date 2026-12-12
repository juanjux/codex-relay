package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

type Store struct{ db *bolt.DB }

func openStore(path string) (*Store, error) {
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return nil, e
	}
	db, e := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if e != nil {
		return nil, e
	}
	e = db.Update(func(tx *bolt.Tx) error {
		newIndex := tx.Bucket([]byte("mailboxes")) == nil
		for _, n := range []string{"devices", "invitations", "messages", "mailboxes", "settings", "return_threads"} {
			if _, e := tx.CreateBucketIfNotExists([]byte(n)); e != nil {
				return e
			}
		}
		if newIndex {
			return tx.Bucket([]byte("messages")).ForEach(func(k, v []byte) error {
				var m Message
				if e := json.Unmarshal(v, &m); e != nil {
					return e
				}
				if m.State != "completed" {
					return indexMessage(tx, m)
				}
				return nil
			})
		}
		return nil
	})
	if e != nil {
		db.Close()
		return nil, e
	}
	return &Store{db}, nil
}
func get(tx *bolt.Tx, bucket, key string, out any) error {
	b := tx.Bucket([]byte(bucket)).Get([]byte(key))
	if b == nil {
		return errNotFound
	}
	return json.Unmarshal(b, out)
}
func put(tx *bolt.Tx, bucket, key string, v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	return tx.Bucket([]byte(bucket)).Put([]byte(key), b)
}
func indexMessage(tx *bolt.Tx, m Message) error {
	return tx.Bucket([]byte("mailboxes")).Put([]byte(m.To+"\x00"+m.ID), []byte{1})
}
func eachPending(tx *bolt.Tx, device string, fn func(Message) error) error {
	prefix := device + "\x00"
	cursor := tx.Bucket([]byte("mailboxes")).Cursor()
	for key, _ := cursor.Seek([]byte(prefix)); key != nil && strings.HasPrefix(string(key), prefix); key, _ = cursor.Next() {
		var m Message
		if e := get(tx, "messages", strings.TrimPrefix(string(key), prefix), &m); e != nil {
			return e
		}
		if e := fn(m); e != nil {
			return e
		}
	}
	return nil
}
func (s *Store) invite(name string) (string, error) {
	if !validName.MatchString(name) {
		return "", errors.New("invalid device name")
	}
	code := randomID()
	e := s.db.Update(func(tx *bolt.Tx) error {
		var d Device
		if get(tx, "devices", name, &d) == nil {
			return fmt.Errorf("device name already exists; revoke and use a new name")
		}
		return put(tx, "invitations", digest(code), Invitation{name, time.Now().Add(15 * time.Minute)})
	})
	return code, e
}
func (s *Store) enroll(code string) (Device, string, error) {
	var d Device
	token := randomID()
	e := s.db.Update(func(tx *bolt.Tx) error {
		var invite Invitation
		if get(tx, "invitations", digest(code), &invite) != nil || time.Now().After(invite.Expires) {
			return errors.New("invalid or expired pairing code")
		}
		if tx.Bucket([]byte("devices")).Get([]byte(invite.Name)) != nil {
			return errConflict
		}
		d = Device{ID: invite.Name, Name: invite.Name, TokenHash: digest(token), Sessions: map[string]string{}, LastSeen: time.Now()}
		if e := put(tx, "devices", d.ID, d); e != nil {
			return e
		}
		return tx.Bucket([]byte("invitations")).Delete([]byte(digest(code)))
	})
	return d, token, e
}
func (s *Store) authenticate(token string) (Device, error) {
	var found Device
	hash := digest(token)
	e := errNotFound
	outer := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("devices")).ForEach(func(k, v []byte) error {
			var d Device
			if er := json.Unmarshal(v, &d); er != nil {
				return er
			}
			if !d.Revoked && d.TokenHash == hash {
				found = d
				e = nil
			}
			return nil
		})
	})
	if outer != nil {
		return found, outer
	}
	return found, e
}
func (s *Store) devices() ([]Device, error) {
	out := []Device{}
	e := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("devices")).ForEach(func(k, v []byte) error {
			var d Device
			if e := json.Unmarshal(v, &d); e != nil {
				return e
			}
			d.TokenHash = ""
			out = append(out, d)
			return nil
		})
	})
	return out, e
}
func (s *Store) sessions(id string, sessions map[string]string) error {
	return s.register(id, sessions, false)
}
func (s *Store) register(id string, sessions map[string]string, routing bool) error {
	if len(sessions) > 32 {
		return errors.New("too many sessions")
	}
	for alias, thread := range sessions {
		if !validName.MatchString(alias) || len(thread) < 8 || len(thread) > 128 {
			return errors.New("invalid session mapping")
		}
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		var d Device
		if e := get(tx, "devices", id, &d); e != nil {
			return e
		}
		d.Routing = routing
		d.Sessions = sessions
		d.LastSeen = time.Now()
		return put(tx, "devices", id, d)
	})
}
func (s *Store) revoke(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		var d Device
		if e := get(tx, "devices", id, &d); e != nil {
			return e
		}
		d.Revoked = true
		return put(tx, "devices", id, d)
	})
}
func (s *Store) send(from string, in SendInput) (Message, error) {
	var result Message
	if in.ID == "" {
		in.ID = randomID()
	}
	if len(in.ID) > 128 || !validMessageID.MatchString(in.ID) || strings.HasPrefix(in.ID, "reply-") || strings.HasPrefix(in.ID, "group-") || len(in.Text) == 0 || len(in.Text) > 32768 {
		return result, errors.New("invalid message ID or text (maximum 32768 bytes)")
	}
	e := s.db.Update(func(tx *bolt.Tx) error {
		var old Message
		if get(tx, "messages", in.ID, &old) == nil {
			savedThread := string(tx.Bucket([]byte("return_threads")).Get([]byte(in.ID)))
			if savedThread != in.ReplyThread {
				return errConflict
			}
			if old.From != from || old.To != in.To || old.Session != in.Session || old.Text != in.Text || old.FromSession != in.FromSession || old.Human != in.Human {
				return errConflict
			}
			result = old
			return nil
		}
		var source Device
		if get(tx, "devices", from, &source) != nil || source.Revoked {
			return errNotFound
		}
		if in.ReplyThread == "" && in.FromSession != "" && source.Sessions[in.FromSession] == "" {
			return errors.New("source session is not registered")
		}
		if in.Human && (!source.Routing || time.Since(source.LastSeen) > 90*time.Second) {
			return errors.New("source connector must be updated and active")
		}
		if in.ReplyThread != "" {
			if !source.Routing || !validMessageID.MatchString(in.ReplyThread) || len(in.ReplyThread) < 8 {
				return errors.New("invalid reply thread or outdated source connector")
			}
			if err := tx.Bucket([]byte("return_threads")).Put([]byte(in.ID), []byte(in.ReplyThread)); err != nil {
				return err
			}
		}
		now := time.Now()
		result = Message{ID: in.ID, From: from, FromSession: in.FromSession, To: in.To, Session: in.Session, Text: in.Text, Human: in.Human, Kind: "request", Created: now, Expires: now.Add(7 * 24 * time.Hour), State: "pending"}
		policy := routingPolicy(tx)
		if in.Human {
			result.HumanName = policy.HumanName
		}
		if in.To == "ALL" {
			if !member(policy, from) {
				return errors.New("device is not a group member")
			}
			if in.FromSession == "" {
				return errors.New("broadcast requires a registered source session")
			}
			// Snapshot recipients at send time. Offline/revoked/old connectors receive nothing.
			result.Group = result.ID
			for _, id := range policy.Members {
				var d Device
				if get(tx, "devices", id, &d) != nil || d.Revoked || !d.Routing || now.Sub(d.LastSeen) > 90*time.Second || d.Sessions["main"] == "" {
					continue
				}
				if id == from && !in.Human {
					continue
				}
				result.Audience = append(result.Audience, Audience{id, "main"})
			}
			if len(result.Audience) == 0 {
				return errors.New("no connected group recipients with an updated connector")
			}
			// Include sender as a passive reader even when its Codex initiated the message.
			if !in.Human {
				result.Audience = append(result.Audience, Audience{from, in.FromSession})
			}
			for _, target := range result.Audience {
				if target.Device == from && !in.Human {
					continue
				}
				child := result
				child.ID = "group-" + digest(result.ID+"/"+target.Device)
				child.To, child.Session = target.Device, target.Session
				if child.To == from {
					child.ThreadID = in.ReplyThread
				}
				if err := enqueue(tx, child); err != nil {
					return err
				}
			}
			return put(tx, "messages", result.ID, result)
		}
		if in.To == "all" || in.To == "@todos" {
			return errors.New("use destination ALL")
		}
		return enqueue(tx, result)
	})
	return result, e
}
func enqueue(tx *bolt.Tx, m Message) error {
	var target Device
	if get(tx, "devices", m.To, &target) != nil || target.Revoked {
		return errors.New("destination device unavailable")
	}
	if m.ThreadID == "" && target.Sessions[m.Session] == "" {
		return errors.New("destination session is not registered")
	}
	if (m.Human || m.ThreadID != "") && !target.Routing {
		return errors.New("destination connector must be updated to receive human attribution")
	}
	if tx.Bucket([]byte("messages")).Get([]byte(m.ID)) != nil {
		return errConflict
	}
	pending := 0
	if err := eachPending(tx, m.To, func(v Message) error {
		if time.Now().Before(v.Expires) {
			pending++
		}
		return nil
	}); err != nil {
		return err
	}
	// Results must drain even when request queues are full; otherwise peers
	// completing simultaneous broadcasts could block one another indefinitely.
	if m.Kind != "reply" && pending >= 1000 {
		return errors.New("destination queue is full")
	}
	if err := put(tx, "messages", m.ID, m); err != nil {
		return err
	}
	return indexMessage(tx, m)
}
func (s *Store) message(id, device string) (Message, error) {
	var m Message
	e := s.db.View(func(tx *bolt.Tx) error {
		if e := get(tx, "messages", id, &m); e != nil {
			return e
		}
		if !groupAllowed(tx, m, device) || (m.From != device && m.To != device) {
			return errNotFound
		}
		return nil
	})
	if device != m.To {
		m.ThreadID = ""
	}
	m.Lease = ""
	if e == nil && m.Group != "" && m.State != "completed" && time.Now().After(m.Expires) {
		m.State = "completed"
		m.Failure = "Group delivery expired"
	}
	return m, e
}
func (s *Store) claim(device string) (*Message, error) {
	var selected *Message
	needsWrite := false
	if e := s.db.View(func(tx *bolt.Tx) error {
		var d Device
		if e := get(tx, "devices", device, &d); e != nil {
			return e
		}
		if d.Revoked {
			return errNotFound
		}
		now := time.Now()
		needsWrite = now.Sub(d.LastSeen) > 30*time.Second
		return eachPending(tx, device, func(m Message) error {
			if groupAllowed(tx, m, device) && m.To == device && m.State != "completed" && now.Before(m.Expires) && now.After(m.LeaseUntil) {
				needsWrite = true
			}
			return nil
		})
	}); e != nil {
		return nil, e
	}
	if !needsWrite {
		return nil, nil
	}
	e := s.db.Update(func(tx *bolt.Tx) error {
		now := time.Now()
		var current Device
		if e := get(tx, "devices", device, &current); e != nil {
			return e
		}
		if current.Revoked {
			return errNotFound
		}
		if e := eachPending(tx, device, func(m Message) error {
			if groupAllowed(tx, m, device) && m.To == device && m.State != "completed" && now.Before(m.Expires) && now.After(m.LeaseUntil) {
				if selected == nil || m.Created.Before(selected.Created) {
					copy := m
					selected = &copy
				}
			}
			return nil
		}); e != nil {
			return e
		}
		if now.Sub(current.LastSeen) > 30*time.Second {
			current.LastSeen = now
			if e := put(tx, "devices", device, current); e != nil {
				return e
			}
		}
		if selected == nil {
			return nil
		}
		selected.Lease = randomID()
		selected.LeaseUntil = now.Add(90 * time.Second)
		selected.State = "processing"
		return put(tx, "messages", selected.ID, selected)
	})
	return selected, e
}
func (s *Store) renew(id, device, lease string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		var m Message
		if e := get(tx, "messages", id, &m); e != nil {
			return e
		}
		if !groupAllowed(tx, m, device) || m.To != device || m.Lease != lease || (m.State == "completed" || (m.Group != "" && time.Now().After(m.Expires))) {
			return errConflict
		}
		var d Device
		if e := get(tx, "devices", device, &d); e != nil || d.Revoked {
			return errNotFound
		}
		if time.Since(d.LastSeen) > 30*time.Second {
			d.LastSeen = time.Now()
			if e := put(tx, "devices", device, d); e != nil {
				return e
			}
		}
		m.LeaseUntil = time.Now().Add(90 * time.Second)
		return put(tx, "messages", id, m)
	})
}
func (s *Store) complete(id, device string, in Completion) error {
	if len(in.Result) > 65536 || len(in.Failure) > 2048 {
		return errors.New("result too large")
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		var m Message
		if e := get(tx, "messages", id, &m); e != nil {
			return e
		}
		if !groupAllowed(tx, m, device) || m.To != device {
			return errNotFound
		}
		if m.State == "completed" {
			return nil
		}
		if m.Lease != in.Lease {
			return errConflict
		}
		m.State = "completed"
		m.Result = in.Result
		m.Failure = in.Failure
		m.Lease = ""
		m.LeaseUntil = time.Time{}
		if m.Group != "" && m.Kind == "request" {
			if e := completeGroup(tx, m); e != nil {
				return e
			}
		} else if m.Kind == "request" && (m.FromSession != "" || tx.Bucket([]byte("return_threads")).Get([]byte(m.ID)) != nil) {
			text := strings.TrimSpace(strings.TrimPrefix(in.Result, responseLabel(m)))
			if in.Failure != "" {
				text = "Could not complete: " + in.Failure
			}
			if text == "" {
				text = "Task completed without a text response."
			}
			reply := Message{ThreadID: string(tx.Bucket([]byte("return_threads")).Get([]byte(m.ID))), ID: "reply-" + m.ID, From: m.To, FromSession: m.Session, To: m.From, Session: m.FromSession, Kind: "reply", ReplyTo: m.ID, Text: text, Created: time.Now(), Expires: time.Now().Add(7 * 24 * time.Hour), State: "pending"}
			if e := put(tx, "messages", reply.ID, reply); e != nil {
				return e
			}
			if e := indexMessage(tx, reply); e != nil {
				return e
			}
		}
		if e := tx.Bucket([]byte("mailboxes")).Delete([]byte(m.To + "\x00" + m.ID)); e != nil {
			return e
		}
		return put(tx, "messages", id, m)
	})
}

func (s *Store) prune() error {
	return s.db.Update(func(tx *bolt.Tx) error {
		now := time.Now()
		remove := []Message{}
		if e := tx.Bucket([]byte("messages")).ForEach(func(k, v []byte) error {
			var m Message
			if e := json.Unmarshal(v, &m); e != nil {
				return e
			}
			// Group aggregation needs sibling records until the whole group expires.
			// Keep them together for 30 days, including expired pending deliveries.
			expired := now.Sub(m.Created) > 30*24*time.Hour && now.After(m.LeaseUntil)
			if (m.Group != "" && expired) || (m.Group == "" && ((m.State == "completed" && expired) || (m.State != "completed" && now.After(m.Expires) && now.After(m.LeaseUntil)))) {
				remove = append(remove, m)
			}
			return nil
		}); e != nil {
			return e
		}
		for _, m := range remove {
			if e := tx.Bucket([]byte("mailboxes")).Delete([]byte(m.To + "\x00" + m.ID)); e != nil {
				return e
			}
			if e := tx.Bucket([]byte("return_threads")).Delete([]byte(m.ID)); e != nil {
				return e
			}
			if e := tx.Bucket([]byte("messages")).Delete([]byte(m.ID)); e != nil {
				return e
			}
		}
		keys := []string{}
		if e := tx.Bucket([]byte("invitations")).ForEach(func(k, v []byte) error {
			var invitation Invitation
			if e := json.Unmarshal(v, &invitation); e != nil {
				return e
			}
			if now.After(invitation.Expires) {
				keys = append(keys, string(k))
			}
			return nil
		}); e != nil {
			return e
		}
		for _, k := range keys {
			if e := tx.Bucket([]byte("invitations")).Delete([]byte(k)); e != nil {
				return e
			}
		}
		return nil
	})
}
