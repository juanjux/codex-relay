package main

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

func routingPolicy(tx *bolt.Tx) RoutingPolicy {
	p := RoutingPolicy{HumanName: "user", Members: []string{}}
	_ = get(tx, "settings", "routing", &p)
	return p
}
func member(p RoutingPolicy, id string) bool {
	for _, m := range p.Members {
		if m == id {
			return true
		}
	}
	return false
}
func groupAllowed(tx *bolt.Tx, m Message, device string) bool {
	return m.Group == "" || member(routingPolicy(tx), device)
}
func (s *Store) policy() (RoutingPolicy, error) {
	var p RoutingPolicy
	err := s.db.View(func(tx *bolt.Tx) error { p = routingPolicy(tx); return nil })
	return p, err
}
func (s *Store) setPolicy(p RoutingPolicy) error {
	if !validName.MatchString(p.HumanName) || len(p.Members) > 16 {
		return errors.New("invalid human name or group size (maximum 16)")
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		seen := map[string]bool{}
		for _, id := range p.Members {
			var d Device
			if seen[id] || get(tx, "devices", id, &d) != nil || d.Revoked {
				return errors.New("duplicate, unknown or revoked group member")
			}
			seen[id] = true
		}
		if err := put(tx, "settings", "routing", p); err != nil {
			return err
		}
		// Withdrawal also cancels queued/leased group work. Already accepted local
		// turns cannot be undone, but may no longer renew or upload their result.
		var cancel []Message
		if err := tx.Bucket([]byte("messages")).ForEach(func(_, v []byte) error {
			var m Message
			if err := json.Unmarshal(v, &m); err != nil {
				return err
			}
			if m.Group != "" && m.To != "ALL" && !seen[m.To] && m.State != "completed" {
				cancel = append(cancel, m)
			}
			return nil
		}); err != nil {
			return err
		}
		for _, m := range cancel {
			m.State, m.Failure, m.Lease = "completed", "Group membership removed", ""
			m.LeaseUntil = time.Time{}
			if m.Kind == "request" {
				if err := completeGroup(tx, m); err != nil {
					return err
				}
			}
			if err := put(tx, "messages", m.ID, m); err != nil {
				return err
			}
			if err := tx.Bucket([]byte("mailboxes")).Delete([]byte(m.To + "\x00" + m.ID)); err != nil {
				return err
			}
		}
		return nil
	})
}
func completeGroup(tx *bolt.Tx, m Message) error {
	var parent Message
	if err := get(tx, "messages", m.Group, &parent); err != nil {
		return err
	}
	text := strings.TrimSpace(strings.TrimPrefix(m.Result, responseLabel(m)))
	if m.Failure != "" {
		text = "Could not complete: " + m.Failure
	}
	if text == "" {
		text = "Task completed without a text response."
	}
	text = truncate(text, 8192)
	// A reply is informational. Its completion never creates another message.
	for _, a := range parent.Audience {
		if a.Device == m.To || time.Now().After(parent.Expires) {
			continue
		} // the responder already sees its own final answer
		var d Device
		if !member(routingPolicy(tx), a.Device) || get(tx, "devices", a.Device, &d) != nil || d.Revoked || !d.Routing || (d.Sessions[a.Session] == "" && a.Device != parent.From) {
			continue
		}
		reply := Message{ID: "reply-" + digest(m.ID+"/"+a.Device), From: m.To, FromSession: m.Session, To: a.Device, Session: a.Session, Kind: "reply", ReplyTo: m.ID, Group: m.Group, Text: text, Created: time.Now(), Expires: parent.Expires, State: "pending"}
		if a.Device == parent.From {
			reply.ThreadID = string(tx.Bucket([]byte("return_threads")).Get([]byte(parent.ID)))
		}
		if err := enqueue(tx, reply); err != nil {
			return err
		}
	}
	done := true
	var results []string
	for _, a := range parent.Audience {
		if a.Device == parent.From && !parent.Human {
			continue
		}
		var child Message
		id := "group-" + digest(parent.ID+"/"+a.Device)
		if id == m.ID {
			child = m
		} else if err := get(tx, "messages", id, &child); err != nil {
			return err
		}
		if child.State != "completed" {
			done = false
			continue
		}
		result := strings.TrimSpace(strings.TrimPrefix(child.Result, responseLabel(child)))
		if child.Failure != "" {
			result = "Error: " + child.Failure
		}
		results = append(results, "["+a.Device+"->ALL]\n"+truncate(result, 8192))
	}
	parent.Result = strings.Join(results, "\n\n")
	if done {
		parent.State = "completed"
	} else {
		parent.State = "processing"
	}
	return put(tx, "messages", parent.ID, parent)
}
