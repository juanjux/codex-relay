package main

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func xmlText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
func installAutostart() error {
	binary, e := installBinary()
	if e != nil {
		return e
	}
	home, e := os.UserHomeDir()
	if e != nil {
		return e
	}
	dir := filepath.Join(home, "Library/LaunchAgents")
	if e = os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	logs := filepath.Join(filepath.Dir(configPath()), "launch-agent.log")
	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd"><plist version="1.0"><dict><key>Label</key><string>com.example.codex-relay</string><key>ProgramArguments</key><array><string>%s</string><string>run</string></array><key>RunAtLoad</key><true/><key>KeepAlive</key><true/><key>StandardOutPath</key><string>%s</string><key>StandardErrorPath</key><string>%s</string></dict></plist>`, xmlText(binary), xmlText(logs), xmlText(logs))
	path := filepath.Join(dir, "com.example.codex-relay.plist")
	if e = os.WriteFile(path, []byte(plist), 0600); e != nil {
		return e
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	_ = exec.Command("launchctl", "bootout", domain, path).Run()
	return exec.Command("launchctl", "bootstrap", domain, path).Run()
}
