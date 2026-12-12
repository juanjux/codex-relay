package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"
)

type Job struct {
	Turn    string `json:"turn"`
	Started bool   `json:"started"`
	Done    bool   `json:"done"`
	Result  string `json:"result"`
	Failure string `json:"failure"`
}
type Agent struct {
	config    Config
	path      string
	client    *Client
	jobs      map[string]Job
	dial      func(context.Context, string) (*RPC, error)
	bootstrap func(context.Context, string) error
}

func newAgent(c Config, path string) (*Agent, error) {
	client, e := newClient(c.URL, c.Token)
	if e != nil {
		return nil, e
	}
	a := &Agent{config: c, path: path, client: client, jobs: map[string]Job{}, dial: connectRPC, bootstrap: startCodexDaemon}
	b, e := os.ReadFile(a.journal())
	if e == nil {
		if e = json.Unmarshal(b, &a.jobs); e != nil {
			return nil, e
		}
	} else if !os.IsNotExist(e) {
		return nil, e
	}
	return a, nil
}
func (a *Agent) journal() string             { return filepath.Join(filepath.Dir(a.path), "jobs.json") }
func (a *Agent) save(id string, j Job) error { a.jobs[id] = j; return writeJSON(a.journal(), a.jobs) }
func (a *Agent) run(ctx context.Context) error {
	lock, e := openStore(filepath.Join(filepath.Dir(a.path), "agent-lock.db"))
	if e != nil {
		return errors.New("another connector is already running, or its state directory cannot be opened")
	}
	defer lock.db.Close()
	if !strings.HasPrefix(a.config.Codex, "unix://") {
		if e := a.bootstrap(ctx, a.config.Codex); e != nil {
			return e
		}
	}
	if e := a.client.request(ctx, "PUT", "/api/sessions", map[string]any{"routing": true, "sessions": a.config.Sessions}, nil); e != nil {
		return e
	}
	for ctx.Err() == nil {
		if updated, e := loadConfig(a.path); e == nil && updated.Device == a.config.Device && updated.URL == a.config.URL {
			if !reflect.DeepEqual(updated.Sessions, a.config.Sessions) {
				if e = a.client.request(ctx, "PUT", "/api/sessions", map[string]any{"routing": true, "sessions": updated.Sessions}, nil); e != nil {
					return e
				}
			}
			a.config = updated
		}
		var m Message
		e := a.client.request(ctx, "GET", "/api/inbox", nil, &m)
		if errors.Is(e, io.EOF) {
			continue
		}
		if e != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("Relay connection unavailable: %v; retrying", e)
			if !pause(ctx, 5*time.Second) {
				return ctx.Err()
			}
			continue
		}
		work, cancel := context.WithCancel(ctx)
		renewed := make(chan struct{})
		go func() {
			defer close(renewed)
			ticker := time.NewTicker(20 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-work.Done():
					return
				case <-ticker.C:
					if e := a.client.request(work, "POST", "/api/messages/"+m.ID+"/lease", Completion{Lease: m.Lease}, nil); e != nil {
						log.Printf("Lease renewal failed for %s; suspending delivery", m.ID)
						cancel()
						return
					}
				}
			}
		}()
		log.Printf("Processing %s from %s to local session %s", m.ID, m.From, m.Session)
		job, e := a.process(work, m)
		if e == nil {
			e = a.client.request(work, "POST", "/api/messages/"+m.ID+"/complete", Completion{Lease: m.Lease, Result: job.Result, Failure: job.Failure}, nil)
		}
		cancel()
		<-renewed
		if e != nil {
			log.Printf("Message %s retained for recovery: %v", m.ID, e)
			if !pause(ctx, 5*time.Second) {
				return ctx.Err()
			}
		}
	}
	return ctx.Err()
}
func pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
func (a *Agent) process(ctx context.Context, m Message) (Job, error) {
	job := a.jobs[m.ID]
	if job.Done {
		return job, nil
	}
	threadID := m.ThreadID
	if threadID == "" {
		threadID = a.config.Sessions[m.Session]
	}
	if threadID == "" {
		job.Done = true
		job.Failure = "Destination session is not bound on this device"
		return job, a.save(m.ID, job)
	}
	rpcCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	rpc, e := a.dial(rpcCtx, a.config.Codex)
	cancel()
	if e != nil {
		return job, e
	}
	defer rpc.Close()
	for ctx.Err() == nil {
		callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		turns, e := rpc.turns(callCtx, threadID)
		cancel()
		if e != nil {
			return job, e
		}
		found := findTurn(turns, m, job.Turn)
		if found != nil {
			if job.Turn == "" {
				job.Turn = found.ID
				if e = a.save(m.ID, job); e != nil {
					return job, e
				}
			}
			if m.Kind == "reply" {
				job.Done = true
				job.Result = ""
				return job, a.save(m.ID, job)
			}
			if result, failure, done := turnResult(found); done {
				job.Done = true
				job.Result = truncate(result, 65536)
				job.Failure = truncate(failure, 2048)
				return job, a.save(m.ID, job)
			}
		} else if job.Started {
			// An ambiguous start must never be replayed automatically: it may have run tools.
			job.Done = true
			job.Failure = "Interrupted during delivery; cannot establish whether Codex accepted it. Inspect the selected conversation before retrying."
			return job, a.save(m.ID, job)
		} else {
			callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			thread, e := rpc.thread(callCtx, threadID)
			cancel()
			if e != nil {
				return job, e
			}
			if thread.Status.Type != "active" {
				callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				e = rpc.call(callCtx, "thread/resume", map[string]any{"threadId": threadID}, nil)
				if e == nil {
					// Persist intent before crossing the RPC boundary; recover via the unique marker.
					job.Started = true
					e = a.save(m.ID, job)
					if e == nil {
						var out struct {
							Turn Turn `json:"turn"`
						}
						e = rpc.call(callCtx, "turn/start", map[string]any{"threadId": threadID, "input": []map[string]string{{"type": "text", "text": promptFor(m)}}}, &out)
						if e == nil {
							job.Turn = out.Turn.ID
							e = a.save(m.ID, job)
						}
					}
				}
				cancel()
				if e != nil {
					return job, e
				}
				if m.Kind == "reply" {
					job.Done = true
					job.Result = ""
					return job, a.save(m.ID, job)
				}
			}
		}
		if !pause(ctx, 2*time.Second) {
			return job, ctx.Err()
		}
	}
	return job, ctx.Err()
}
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max-len("\n[truncated]")]
	return strings.ToValidUTF8(s, "") + "\n[truncated]"
}
