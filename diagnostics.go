package main

import (
	"regexp"
	"strings"
	"sync"
)

// A child process can exit before the WebSocket handshake. Preserve its actual
// diagnostic instead of returning an opaque EOF; never capture unbounded output.
type diagnosticBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (b *diagnosticBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	count := len(p)
	if len(b.data) < 8192 {
		remaining := 8192 - len(b.data)
		if len(p) > remaining {
			p = p[:remaining]
		}
		b.data = append(b.data, p...)
	}
	return count, nil
}

var secretDiagnostic = regexp.MustCompile("(?i)(sk-[a-z0-9_-]{8,}|bearer[[:space:]]+[a-z0-9._-]+)")

func (b *diagnosticBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	text := secretDiagnostic.ReplaceAllString(strings.TrimSpace(string(b.data)), "[credential omitted]")
	if len(text) > 2048 {
		text = text[:2048] + "…"
	}
	return text
}
