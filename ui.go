package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

//go:embed web/setup.html
var setupHTML string

func openBrowser(address string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", address).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", address).Start()
	default:
		return exec.Command("xdg-open", address).Start()
	}
}
func runUI() error {
	path := configPath()
	_ = os.MkdirAll(filepath.Dir(path), 0700)
	if f, e := os.OpenFile(filepath.Join(filepath.Dir(path), "connector.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600); e == nil {
		defer f.Close()
		log.SetOutput(f)
	}
	listener, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		return e
	}
	nonce := randomID()
	prefix := "/" + nonce + "/"
	address := "http://" + listener.Addr().String() + prefix
	desktop := &desktopGateway{}
	desktop.route = func(ctx context.Context, data []byte, connection string) ([]byte, error) {
		c, err := loadConfig(path)
		if err != nil {
			// Unpaired users may still launch their desktop; ordinary frames pass through.
			return routeUnpairedInput(data)
		}
		client, err := newClient(c.URL, c.Token)
		if err != nil {
			return nil, err
		}
		bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return routeDesktopInput(bounded, data, connection, c, client)
	}
	desktopPrefs := filepath.Join(filepath.Dir(path), "desktop.json")
	var server *http.Server
	var mu sync.Mutex
	var configMu sync.Mutex
	status := "Not configured"
	var agentCancel context.CancelFunc
	var agentDone chan struct{}
	start := func(c Config) {
		if agentCancel != nil {
			agentCancel()
			<-agentDone
		}
		ctx, cancel := context.WithCancel(context.Background())
		agentCancel = cancel
		agentDone = make(chan struct{})
		mu.Lock()
		status = "Connecting"
		mu.Unlock()
		go func() {
			defer close(agentDone)
			a, e := newAgent(c, path)
			if e == nil {
				mu.Lock()
				status = "Connector active"
				mu.Unlock()
				e = a.run(ctx)
			}
			if e != nil && !errors.Is(e, context.Canceled) {
				mu.Lock()
				status = e.Error()
				mu.Unlock()
				log.Print(e)
			}
		}()
	}
	if c, e := loadConfig(path); e == nil {
		start(c)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, e := url.Parse(origin)
			if e != nil || u.Host != r.Host {
				http.Error(w, "Forbidden", 403)
				return
			}
		}
		route := strings.TrimPrefix(r.URL.Path, prefix)
		switch {
		case route == "" && r.Method == "GET":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, setupHTML)
		case route == "api/routing" && r.Method == "GET":
			c, err := loadConfig(path)
			if err != nil {
				apiError(w, err)
				return
			}
			client, err := newClient(c.URL, c.Token)
			if err != nil {
				apiError(w, err)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()
			var policy RoutingPolicy
			var devices []Device
			if err = client.request(ctx, "GET", "/api/routing", nil, &policy); err == nil {
				err = client.request(ctx, "GET", "/api/devices", nil, &devices)
			}
			if err != nil {
				apiError(w, err)
				return
			}
			jsonResponse(w, 200, map[string]any{"policy": policy, "devices": devices, "device": c.Device})
		case route == "api/state" && r.Method == "GET":
			c, e := loadConfig(path)
			var prefs struct {
				App string `json:"app"`
			}
			if b, err := os.ReadFile(desktopPrefs); err == nil {
				_ = json.Unmarshal(b, &prefs)
			}
			mu.Lock()
			current := status
			mu.Unlock()
			if e != nil {
				jsonResponse(w, 200, map[string]any{"version": version, "paired": false, "url": defaultURL, "status": current, "desktop_app": prefs.App, "desktop_connected": desktop.isConnected(), "desktop_compatibility": desktop.compatibilityUsed()})
				return
			}
			jsonResponse(w, 200, map[string]any{"version": version, "paired": true, "url": c.URL, "device": c.Device, "sessions": c.Sessions, "codex": c.Codex, "status": current, "desktop_app": prefs.App, "desktop_connected": desktop.isConnected(), "desktop_compatibility": desktop.compatibilityUsed()})
		case route == "api/quit" && r.Method == "POST":
			jsonResponse(w, 200, map[string]bool{"stopped": true})
			go func() {
				configMu.Lock()
				defer configMu.Unlock()
				if agentCancel != nil {
					agentCancel()
					<-agentDone
				}
				_ = server.Close()
			}()
		case route == "desktop-rpc":
			desktop.ServeHTTP(w, r)
		case route == "api/desktop" && r.Method == "POST":
			configMu.Lock()
			defer configMu.Unlock()
			var in struct {
				App   string `json:"app"`
				Codex string `json:"codex"`
			}
			if e := readJSON(w, r, &in); e != nil {
				apiError(w, e)
				return
			}
			app, e := desktopAppPath(in.App)
			if e == nil {
				e = ensureDesktopStopped(app)
			}
			codex, pathErr := codexPath(in.Codex)
			if e == nil {
				e = pathErr
			}
			ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
			defer cancel()
			if e == nil {
				e = startCodexDaemon(ctx, codex)
			}
			if e == nil {
				e = desktop.setTarget(codex)
			}
			if e == nil {
				e = startDesktop(app, "ws://"+listener.Addr().String()+prefix+"desktop-rpc")
			}
			if e != nil {
				apiError(w, e)
				return
			}
			// Keep automatic discovery automatic across MSIX version upgrades.
			if e = writeJSON(desktopPrefs, map[string]string{"app": strings.TrimSpace(in.App)}); e != nil {
				log.Printf("Could not save desktop app preference: %v", e)
			}
			jsonResponse(w, 200, map[string]any{"opened": true, "app": app})
		case route == "api/sessions" && r.Method == "GET":
			ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
			defer cancel()
			rpc, e := discoverRPC(ctx, r.URL.Query().Get("codex"))
			if e != nil {
				apiError(w, e)
				return
			}
			defer rpc.Close()
			threads, e := rpc.threads(ctx)
			if e != nil {
				apiError(w, e)
				return
			}
			for i := range threads {
				threads[i].Preview = ""
			}
			jsonResponse(w, 200, threads)
		case route == "api/config" && r.Method == "POST":
			configMu.Lock()
			defer configMu.Unlock()
			var in struct {
				URL       string `json:"url"`
				Code      string `json:"code"`
				Codex     string `json:"codex"`
				Thread    string `json:"thread"`
				Autostart bool   `json:"autostart"`
				MCP       bool   `json:"mcp"`
			}
			if e := readJSON(w, r, &in); e != nil {
				apiError(w, e)
				return
			}
			client, e := newClient(in.URL, "")
			if e != nil {
				apiError(w, e)
				return
			}
			if in.Thread == "" {
				apiError(w, errors.New("Select a Codex conversation"))
				return
			}
			c, e := loadConfig(path)
			if e != nil {
				if !os.IsNotExist(e) {
					apiError(w, e)
					return
				}
				if e = client.request(r.Context(), "POST", "/api/enroll", map[string]string{"code": in.Code}, &c); e != nil {
					apiError(w, e)
					return
				}
				c.URL = in.URL
			}
			if strings.TrimRight(c.URL, "/") != strings.TrimRight(in.URL, "/") {
				apiError(w, errors.New("This device is already paired with another server"))
				return
			}
			c.Codex = in.Codex
			if c.Sessions == nil {
				c.Sessions = map[string]string{}
			}
			c.Sessions["main"] = in.Thread
			// Persist credentials immediately after enrollment: the code cannot be reused.
			if e = writeJSON(path, c); e != nil {
				apiError(w, e)
				return
			}
			client.Token = c.Token
			if e = client.request(r.Context(), "PUT", "/api/sessions", map[string]any{"routing": true, "sessions": c.Sessions}, nil); e != nil {
				apiError(w, e)
				return
			}
			notes := []string{}
			if in.MCP {
				if e = installMCP(c.Codex); e != nil {
					notes = append(notes, "Could not configure MCP: "+e.Error())
				}
			}
			if in.Autostart {
				if runtime.GOOS != "windows" && agentCancel != nil {
					agentCancel()
					<-agentDone
					agentCancel = nil
				}
				if e = installAutostart(); e != nil {
					notes = append(notes, "Could not enable startup at login: "+e.Error())
					start(c)
				} else if runtime.GOOS == "windows" {
					start(c)
				} else {
					mu.Lock()
					status = "Connector configured to start at login"
					mu.Unlock()
				}
			} else {
				start(c)
			}
			jsonResponse(w, 200, map[string]any{"ok": true, "notes": notes})
		default:
			http.NotFound(w, r)
		}
	})
	fmt.Println("Codex Relay:", address)
	if e = openBrowserIfEnabled(address); e != nil {
		log.Printf("Open the local setup address in a browser: %v", e)
	}
	server = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	if e := server.Serve(listener); e != nil && !errors.Is(e, http.ErrServerClosed) {
		return e
	}
	return nil
}

func openBrowserIfEnabled(address string) error {
	if os.Getenv("CODEX_RELAY_NO_BROWSER") == "1" {
		return nil
	}
	return openBrowser(address)
}
func installMCP(configured string) error {
	path, e := codexPath(configured)
	if e != nil {
		return e
	}
	binary, e := installBinary()
	if e != nil {
		return e
	}
	command := codexCommand(path, "mcp", "add", "codex_relay", "--", binary, "mcp")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// Keep invocation errors local; stdout may include configuration details.
	done := make(chan error, 1)
	go func() { done <- command.Run() }()
	select {
	case e := <-done:
		return e
	case <-ctx.Done():
		if command.Process != nil {
			_ = command.Process.Kill()
		}
		return ctx.Err()
	}
}
