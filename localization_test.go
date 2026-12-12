package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestGuideDownloadAliasAndWhitelist(t *testing.T) {
	for _, name := range []string{"INSTALL.txt", "INSTALAR.txt"} {
		canonical, allowed := canonicalDownloadName(name)
		if !allowed || canonical != "INSTALL.txt" {
			t.Fatalf("guide alias %q does not resolve to the canonical English file", name)
		}
	}
	for name := range downloadNames {
		canonical, allowed := canonicalDownloadName(name)
		if !allowed || canonical != name {
			t.Fatalf("existing canonical download %q changed", name)
		}
	}
	for _, name := range []string{"../INSTALL.txt", "docs/INSTALL.txt", "INSTALL.txt/../go.mod", "config.json", ".env"} {
		if _, allowed := canonicalDownloadName(name); allowed {
			t.Fatalf("unsafe or unlisted download %q accepted", name)
		}
	}
}

func TestDownloadPageUsesCanonicalEnglishGuide(t *testing.T) {
	w := httptest.NewRecorder()
	server := &Server{}
	server.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, `lang="en"`) || !strings.Contains(body, `href="downloads/INSTALL.txt"`) {
		t.Fatal("download page does not advertise the canonical English guide")
	}
	if strings.Contains(body, "INSTALAR.txt") {
		t.Fatal("legacy guide alias appears in the user interface")
	}
	if _, err := os.ReadFile("docs/INSTALL.txt"); err != nil {
		t.Fatal("canonical guide is missing", err)
	}
}

func TestLegacyBroadcastDestinationCompatibility(t *testing.T) {
	for _, raw := range []string{"ALL", "all", "@todos"} {
		device, alias, err := destination(raw)
		if err != nil || device != "ALL" || alias != "" {
			t.Fatalf("broadcast destination %q changed: %q, %q, %v", raw, device, alias, err)
		}
	}
}
