package main

var downloadNames = map[string]bool{
	"THIRD-PARTY-NOTICES.txt":        true,
	"codex-relay-windows-amd64.exe":  true,
	"codex-relay-windows-arm64.exe":  true,
	"CodexRelay-macos-universal.zip": true,
	"codex-relay-linux-amd64":        true,
	"codex-relay-linux-arm64":        true,
	"SHA256SUMS":                     true,
	"INSTALL.txt":                    true,
}

func canonicalDownloadName(name string) (string, bool) {
	// Retain the former guide URL only as an alias to the English guide.
	if name == "INSTALAR.txt" {
		name = "INSTALL.txt"
	}
	return name, downloadNames[name]
}

const downloadHTML = `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Codex Relay</title><style>body{font:17px system-ui;max-width:700px;margin:60px auto;padding:20px;background:#101827;color:#e8eef8;line-height:1.7}a{color:#93c5fd}li{margin:12px 0}</style><h1>Codex Relay</h1><p>Messages between your Codex sessions. Download the connector, open Codex CLI, and pair this device using the one-time code generated on the server.</p><ul><li><a href="downloads/CodexRelay-macos-universal.zip">macOS · universal app (Apple Silicon and Intel)</a></li><li><a href="downloads/codex-relay-windows-amd64.exe">Windows · x64</a></li><li><a href="downloads/codex-relay-windows-arm64.exe">Windows · ARM64</a></li><li><a href="downloads/codex-relay-linux-amd64">Linux · x64</a> / <a href="downloads/codex-relay-linux-arm64">ARM64</a></li></ul><p><a href="downloads/INSTALL.txt">Installation instructions</a> · <a href="downloads/SHA256SUMS">SHA-256 checksums</a></p><p>Version ` + version + `. The macOS and Windows packages do not yet have a developer signature. Install them only where the device policy permits this integration.</p></html>`
