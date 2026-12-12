package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func installAutostart() error {
	binary, e := installBinary()
	if e != nil {
		return e
	}
	home, e := os.UserHomeDir()
	if e != nil {
		return e
	}
	dir := filepath.Join(home, ".config/systemd/user")
	if e = os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	unit := fmt.Sprintf("[Unit]\nDescription=Codex Relay connector\n\n[Service]\nExecStart=%q run\nRestart=on-failure\nRestartSec=10\n\n[Install]\nWantedBy=default.target\n", binary)
	if e = os.WriteFile(filepath.Join(dir, "codex-relay.service"), []byte(unit), 0600); e != nil {
		return e
	}
	if e = exec.Command("systemctl", "--user", "daemon-reload").Run(); e != nil {
		return e
	}
	return exec.Command("systemctl", "--user", "enable", "--now", "codex-relay.service").Run()
}
