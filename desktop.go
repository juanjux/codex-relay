package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// The desktop's CODEX_APP_SERVER_WS_URL override is present in the user's
// installed 26.930.4958.0 app. Keep it scoped to a launched child, never global.
// This gateway forwards protocol frames; the desktop owns its initialization,
// approvals, attestation and tool replies. Only selectors for an MCP server absent
// from the effective configuration are omitted for legacy desktop compatibility.
type desktopGateway struct {
	mu         sync.Mutex
	codex      string
	active     int
	connected  int
	compat     bool
	open       func(context.Context, string) (*websocket.Conn, error)
	configured func(context.Context, string, string, string) (bool, error)
	route      func(context.Context, []byte, string) ([]byte, error)
}

func (g *desktopGateway) setTarget(path string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active != 0 && g.codex != path {
		return errors.New("Close Codex desktop before changing its connection executable")
	}
	g.codex = path
	if g.active == 0 {
		g.compat = false
	}
	return nil
}

func (g *desktopGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	g.mu.Lock()
	path := g.codex
	if path == "" || g.active >= 16 {
		g.mu.Unlock()
		http.Error(w, "Desktop connection unavailable", http.StatusServiceUnavailable)
		return
	}
	g.active++
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.active--; g.mu.Unlock() }()
	open := g.open
	if open == nil {
		open = openCodexSocket
	}
	dialCtx, dialCancel := context.WithTimeout(r.Context(), 15*time.Second)
	backend, err := open(dialCtx, path)
	dialCancel()
	if err != nil {
		log.Printf("Desktop shared-server connection failed: %v", err)
		http.Error(w, "Codex shared server unavailable", http.StatusBadGateway)
		return
	}
	defer backend.CloseNow()
	frontend, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer frontend.CloseNow()
	g.mu.Lock()
	g.connected++
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.connected--; g.mu.Unlock() }()
	connectionID := randomID()
	proxyDesktopFrames(r.Context(), frontend, backend, func(data []byte) []byte {
		if g.route != nil {
			routed, err := g.route(r.Context(), data, connectionID)
			if err != nil {
				var request rpcEnvelope
				if json.Unmarshal(data, &request) == nil && len(request.ID) > 0 {
					_ = frontend.Write(r.Context(), websocket.MessageText, mustJSON(map[string]any{"id": request.ID, "error": map[string]any{"code": -32080, "message": err.Error()}}))
				}
				return nil
			}
			data = routed
		}
		probe := func(cwd, thread string) (bool, error) {
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()
			if g.configured != nil {
				return g.configured(ctx, path, cwd, thread)
			}
			servers, err := desktopServerMCPs(ctx, path, cwd, thread)
			_, present := servers["codex_app"]
			return present, err
		}
		normalized, changed, err := normalizeDesktopAppMCP(data, probe)
		if err != nil {
			log.Printf("Desktop MCP compatibility check unavailable: %v", err)
			return data
		}
		if changed {
			g.mu.Lock()
			first := !g.compat
			g.compat = true
			g.mu.Unlock()
			if first {
				log.Print("Desktop selected codex_app tools without a configured transport; omitted that selector for this connection")
			}
		}
		return normalized
	})
}

func (g *desktopGateway) isConnected() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.connected != 0
}

func (g *desktopGateway) compatibilityUsed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.compat
}

func proxyDesktopFrames(ctx context.Context, frontend, backend *websocket.Conn, prepare func([]byte) []byte) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	frontend.SetReadLimit(32 << 20)
	backend.SetReadLimit(32 << 20)
	done := make(chan struct{}, 2)
	copyFrames := func(dst, src *websocket.Conn, outgoing bool) {
		defer func() { cancel(); done <- struct{}{} }()
		for {
			kind, data, err := src.Read(ctx)
			if err != nil {
				return
			}
			if outgoing && kind == websocket.MessageText && prepare != nil {
				data = prepare(data)
				if data == nil {
					continue
				}
			}
			if err = dst.Write(ctx, kind, data); err != nil {
				return
			}
		}
	}
	go copyFrames(frontend, backend, false)
	go copyFrames(backend, frontend, true)
	<-done
	<-done
}

func desktopEnvironment(inherited []string, endpoint string) []string {
	env := make([]string, 0, len(inherited)+2)
	for _, value := range inherited {
		key, _, _ := strings.Cut(value, "=")
		if strings.EqualFold(key, "CODEX_APP_SERVER_WS_URL") || strings.EqualFold(key, "CODEX_APP_SERVER_FORCE_CLI") {
			continue
		}
		env = append(env, value)
	}
	return append(env, "CODEX_APP_SERVER_WS_URL="+endpoint, "CODEX_APP_SERVER_FORCE_CLI=0")
}

func desktopAppPath(configured string) (string, error) {
	configured = strings.Trim(strings.TrimSpace(configured), `"`)
	if configured != "" {
		return checkDesktopAppPath(configured)
	}
	if runtime.GOOS == "windows" {
		// The installer registers an MSIX app; AppData/OpenAI/Codex contains only
		// downloaded runtimes. Query the current user's installed app package.
		cmd := codexCommand("powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", `(Get-AppxPackage -Name OpenAI.Codex | Sort-Object Version -Descending | Select-Object -First 1 -ExpandProperty InstallLocation)`)
		out, err := boundedDesktopOutput(cmd)
		if err == nil && strings.TrimSpace(out) != "" {
			return checkDesktopAppPath(filepath.Join(strings.TrimSpace(out), "app", "ChatGPT.exe"))
		}
	}
	if runtime.GOOS == "darwin" {
		home, _ := os.UserHomeDir()
		for _, base := range []string{"/Applications", filepath.Join(home, "Applications")} {
			for _, name := range []string{"ChatGPT", "Codex"} {
				path := filepath.Join(base, name+".app", "Contents", "MacOS", name)
				if path, err := checkDesktopAppPath(path); err == nil {
					return path, nil
				}
			}
		}
	}
	return "", errors.New("Desktop app not found. Specify the path to ChatGPT.exe or the Codex executable")
}

func checkDesktopAppPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("The desktop app path must be absolute")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", errors.New("Select the desktop app executable")
	}
	return path, nil
}

func boundedDesktopOutput(cmd *exec.Cmd) (string, error) {
	out := &diagnosticBuffer{}
	cmd.Stdout = out
	if err := cmd.Start(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case err := <-done:
		return out.String(), err
	case <-timer.C:
		_ = cmd.Process.Kill()
		<-done
		return "", errors.New("Desktop app discovery timed out; specify its path manually")
	}
}

func ensureDesktopStopped(app string) error {
	if runtime.GOOS == "darwin" {
		cmd := exec.Command("/usr/bin/pgrep", "-x", filepath.Base(app))
		out, err := boundedDesktopOutput(cmd)
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				return nil // pgrep: no matching process.
			}
			return fmt.Errorf("Could not check whether Codex is still running: %w", err)
		}
		if strings.TrimSpace(out) != "" {
			return errors.New("Quit Codex desktop completely with ⌘Q, then click Open Codex with Relay again. You can leave it open afterward")
		}
		return nil
	}
	if runtime.GOOS != "windows" {
		return nil
	}
	// Electron's single-instance handoff does not change an existing process's
	// environment. Require an explicit exit instead of pretending it reconnected.
	name := filepath.Base(app)
	if strings.ContainsAny(name, "\r\n\"") {
		return errors.New("Invalid desktop executable name")
	}
	cmd := codexCommand("tasklist.exe", "/FI", "IMAGENAME eq "+name, "/FO", "CSV", "/NH")
	out, err := boundedDesktopOutput(cmd)
	if err != nil {
		return fmt.Errorf("Could not check whether Codex is still running: %w", err)
	}
	if strings.Contains(strings.ToLower(out), strings.ToLower(`"`+name+`"`)) {
		return errors.New("Quit Codex desktop completely, then click Open Codex with Relay again. You can leave it open afterward")
	}
	return nil
}

func startDesktop(app, endpoint string) error {
	cmd := exec.Command(app)
	cmd.Env = desktopEnvironment(os.Environ(), endpoint)
	// This is a GUI application: do not set the Windows HideWindow startup flag.
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
