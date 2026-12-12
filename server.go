package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Server struct {
	store     *Store
	adminHash string
}

func jsonResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func readJSON(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 512<<10)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	return d.Decode(v)
}
func apiError(w http.ResponseWriter, e error) {
	code := 400
	if errors.Is(e, errNotFound) {
		code = 404
	}
	if errors.Is(e, errConflict) {
		code = 409
	}
	jsonResponse(w, code, map[string]string{"error": e.Error()})
}
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == "GET" && r.URL.Path == "/" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, downloadHTML)
		return
	}
	if (r.Method == "GET" || r.Method == "HEAD") && strings.HasPrefix(r.URL.Path, "/downloads/") {
		name, allowed := canonicalDownloadName(strings.TrimPrefix(r.URL.Path, "/downloads/"))
		if !allowed {
			http.NotFound(w, r)
			return
		}
		path := filepath.Join("/downloads", name)
		if info, e := os.Stat(path); e != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		http.ServeFile(w, r, path)
		return
	}
	if r.URL.Path == "/healthz" && r.Method == "GET" {
		jsonResponse(w, 200, map[string]string{"status": "ok", "version": version})
		return
	}
	if r.URL.Path == "/api/enroll" && r.Method == "POST" {
		var in struct {
			Code string `json:"code"`
		}
		if e := readJSON(w, r, &in); e != nil {
			apiError(w, e)
			return
		}
		d, token, e := s.store.enroll(in.Code)
		if e != nil {
			jsonResponse(w, 401, map[string]string{"error": "Invalid or expired pairing code"})
			return
		}
		jsonResponse(w, 201, Config{Device: d.ID, Token: token, Sessions: d.Sessions})
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		jsonResponse(w, 401, map[string]string{"error": "Authentication required"})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/admin/") {
		if subtle.ConstantTimeCompare([]byte(digest(token)), []byte(s.adminHash)) != 1 {
			jsonResponse(w, 401, map[string]string{"error": "Invalid credentials"})
			return
		}
		switch {
		case r.URL.Path == "/api/admin/routing" && r.Method == "PUT":
			var in RoutingPolicy
			if e := readJSON(w, r, &in); e != nil {
				apiError(w, e)
				return
			}
			if e := s.store.setPolicy(in); e != nil {
				apiError(w, e)
				return
			}
			jsonResponse(w, 200, in)
		case r.URL.Path == "/api/admin/invitations" && r.Method == "POST":
			var in struct {
				Name string `json:"name"`
			}
			if e := readJSON(w, r, &in); e != nil {
				apiError(w, e)
				return
			}
			code, e := s.store.invite(in.Name)
			if e != nil {
				apiError(w, e)
				return
			}
			jsonResponse(w, 201, map[string]string{"code": code, "name": in.Name, "expires_in": "15 minutes"})
		case strings.HasPrefix(r.URL.Path, "/api/admin/devices/") && r.Method == "DELETE":
			if e := s.store.revoke(strings.TrimPrefix(r.URL.Path, "/api/admin/devices/")); e != nil {
				apiError(w, e)
				return
			}
			jsonResponse(w, 200, map[string]bool{"revoked": true})
		default:
			http.NotFound(w, r)
		}
		return
	}
	d, e := s.store.authenticate(token)
	if e != nil {
		jsonResponse(w, 401, map[string]string{"error": "Invalid or revoked credentials"})
		return
	}
	switch {
	case r.URL.Path == "/api/routing" && r.Method == "GET":
		p, e := s.store.policy()
		if e != nil {
			apiError(w, e)
			return
		}
		jsonResponse(w, 200, p)
	case r.URL.Path == "/api/devices" && r.Method == "GET":
		devices, e := s.store.devices()
		if e != nil {
			apiError(w, e)
			return
		}
		for i := range devices {
			devices[i].Sessions = aliasesOnly(devices[i].Sessions)
		}
		jsonResponse(w, 200, devices)
	case r.URL.Path == "/api/sessions" && r.Method == "PUT":
		var in struct {
			Sessions map[string]string `json:"sessions"`
			Routing  bool              `json:"routing,omitempty"`
		}
		if e := readJSON(w, r, &in); e != nil {
			apiError(w, e)
			return
		}
		if e := s.store.register(d.ID, in.Sessions, in.Routing); e != nil {
			apiError(w, e)
			return
		}
		jsonResponse(w, 200, map[string]bool{"registered": true})
	case r.URL.Path == "/api/messages" && r.Method == "POST":
		var in SendInput
		if e := readJSON(w, r, &in); e != nil {
			apiError(w, e)
			return
		}
		m, e := s.store.send(d.ID, in)
		if e != nil {
			apiError(w, e)
			return
		}
		m.Lease = ""
		jsonResponse(w, 201, m)
	case r.URL.Path == "/api/inbox" && r.Method == "GET":
		deadline := time.NewTimer(25 * time.Second)
		defer deadline.Stop()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			m, e := s.store.claim(d.ID)
			if e != nil {
				apiError(w, e)
				return
			}
			if m != nil {
				jsonResponse(w, 200, m)
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-deadline.C:
				w.WriteHeader(204)
				return
			case <-tick.C:
			}
		}
	case strings.HasPrefix(r.URL.Path, "/api/messages/"):
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/messages/"), "/")
		id := parts[0]
		if len(parts) == 1 && r.Method == "GET" {
			m, e := s.store.message(id, d.ID)
			if e != nil {
				apiError(w, e)
				return
			}
			jsonResponse(w, 200, m)
			return
		}
		if len(parts) == 2 && r.Method == "POST" {
			var in Completion
			if e := readJSON(w, r, &in); e != nil {
				apiError(w, e)
				return
			}
			switch parts[1] {
			case "lease":
				e = s.store.renew(id, d.ID, in.Lease)
			case "complete":
				e = s.store.complete(id, d.ID, in)
			default:
				http.NotFound(w, r)
				return
			}
			if e != nil {
				apiError(w, e)
				return
			}
			jsonResponse(w, 200, map[string]bool{"ok": true})
			return
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}
func aliasesOnly(in map[string]string) map[string]string {
	out := map[string]string{}
	for k := range in {
		out[k] = "registered"
	}
	return out
}
func serveRelay(addr, dbPath, adminToken string) error {
	if len(adminToken) < 32 {
		return errors.New("admin token must contain at least 32 characters")
	}
	store, e := openStore(dbPath)
	if e != nil {
		return e
	}
	defer store.db.Close()
	if e = store.prune(); e != nil {
		return e
	}
	stopPruning := make(chan struct{})
	defer close(stopPruning)
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-stopPruning:
				return
			case <-ticker.C:
				if e := store.prune(); e != nil {
					log.Printf("Queue maintenance failed: %v", e)
				}
			}
		}
	}()
	server := http.Server{Addr: addr, Handler: &Server{store, digest(adminToken)}, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
	log.Printf("Codex Relay %s listening on %s", version, addr)
	return server.ListenAndServe()
}
