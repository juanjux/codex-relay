package main

import (
	"os/exec"
)

func installAutostart() error {
	binary, e := installBinary()
	if e != nil {
		return e
	}
	return exec.Command("reg.exe", "add", `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`, "/v", "CodexRelay", "/t", "REG_SZ", "/d", `"`+binary+`" run`, "/f").Run()
}
