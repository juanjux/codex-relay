package main

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
)

func installBinary() (string, error) {
	config := configPath()
	dir := filepath.Join(filepath.Dir(config), "bin")
	if e := os.MkdirAll(dir, 0700); e != nil {
		return "", e
	}
	name := "codex-relay"
	if runtime.GOOS == "windows" {
		name += "-" + version + ".exe"
	}
	dest := filepath.Join(dir, name)
	source, e := os.Executable()
	if e != nil {
		return "", e
	}
	if filepath.Clean(source) == filepath.Clean(dest) {
		return dest, nil
	}
	in, e := os.Open(source)
	if e != nil {
		return "", e
	}
	defer in.Close()
	// Do not overwrite a running Windows executable. The same installed release is reusable.
	if runtime.GOOS == "windows" {
		if _, e = os.Stat(dest); e == nil {
			return dest, nil
		}
	}
	out, e := os.OpenFile(dest+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0700)
	if e != nil {
		return "", e
	}
	_, e = io.Copy(out, in)
	if e == nil {
		e = out.Sync()
	}
	closeErr := out.Close()
	if e == nil {
		e = closeErr
	}
	if e != nil {
		return "", e
	}
	if e = os.Rename(dest+".new", dest); e != nil {
		return "", e
	}
	return dest, nil
}
