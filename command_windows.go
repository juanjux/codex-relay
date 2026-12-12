package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

func codexCommand(path string, args ...string) *exec.Cmd {
	if !strings.EqualFold(filepath.Ext(path), ".cmd") {
		command := exec.Command(path, args...)
		command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		return command
	}
	// npm installs a .cmd launcher. cmd.exe needs its own quoting, rather than
	// CommandLineToArgvW quoting. These arguments are fixed protocol commands and
	// local paths: never interpolate incoming messages here.
	parts := []string{`"` + path + `"`}
	for _, arg := range args {
		parts = append(parts, `"`+arg+`"`)
	}
	cmd := exec.Command("cmd.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CmdLine: `cmd.exe /d /s /c "` + strings.Join(parts, " ") + `"`}
	return cmd
}
