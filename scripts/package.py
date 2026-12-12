#!/usr/bin/python3
"""Cross-compile standalone clients and a universal macOS app from Linux."""
import hashlib
import os
from pathlib import Path
import plistlib
import shutil
import struct
import subprocess
import zipfile

ROOT = Path(__file__).resolve().parents[1]
DIST = ROOT / "dist"
GO = os.environ.get("RELAY_GO") or shutil.which("go")
if not GO:
    raise SystemExit("Go is required: add it to PATH or set RELAY_GO to its executable.")
env = dict(os.environ)
env.pop("GOROOT", None)
env["CGO_ENABLED"] = "0"
env.setdefault("GOMAXPROCS", "2")
env.setdefault("GOFLAGS", "-p=2")
DIST.mkdir(exist_ok=True)
modules = subprocess.check_output([GO, "list", "-m", "-f", "{{.Path}} {{.Dir}}", "github.com/coder/websocket", "go.etcd.io/bbolt", "golang.org/x/sys"], cwd=ROOT, env=env, text=True)
notices = ["Codex Relay - third-party licenses\n\nGo runtime\n" + (Path(GO).resolve().parents[1] / "LICENSE").read_text()]
for line in modules.splitlines():
    name, directory = line.split(" ", 1)
    license_path = next(Path(directory).glob("LICENSE*"))
    notices.append("\n\n" + name + "\n" + license_path.read_text())
(ROOT / "docs/THIRD-PARTY-NOTICES.txt").write_text("".join(notices))
(DIST / "THIRD-PARTY-NOTICES.txt").write_text("".join(notices))
for system, arch in (("linux", "amd64"), ("linux", "arm64"), ("windows", "amd64"), ("windows", "arm64"), ("darwin", "amd64"), ("darwin", "arm64")):
    output = DIST / f"codex-relay-{system}-{arch}{'.exe' if system == 'windows' else ''}"
    subprocess.run([GO, "build", "-trimpath", "-ldflags=-s -w", "-o", str(output), "."], cwd=ROOT, env=dict(env, GOOS=system, GOARCH=arch), check=True)
    print("Built", output.name, flush=True)

bundle = DIST / "Codex Relay.app"
contents = bundle / "Contents"
(contents / "MacOS").mkdir(parents=True, exist_ok=True)
binary = contents / "MacOS/codex-relay"
# Mach-O universal container. Each Go-linked slice retains its own embedded signature.
slices = [(0x01000007, 3, (DIST / "codex-relay-darwin-amd64").read_bytes()),
          (0x0100000C, 0, (DIST / "codex-relay-darwin-arm64").read_bytes())]
offset = 16384
records = []
for cpu, subtype, data in slices:
    records.append((cpu, subtype, offset, len(data), 14))
    offset = (offset + len(data) + 16383) // 16384 * 16384
with binary.open("wb") as stream:
    stream.write(struct.pack(">II", 0xCAFEBABE, len(slices)))
    for record in records:
        stream.write(struct.pack(">IIIII", *record))
    for record, (_, _, data) in zip(records, slices):
        stream.seek(record[2])
        stream.write(data)
binary.chmod(0o755)
with (contents / "Info.plist").open("wb") as stream:
    plistlib.dump({"CFBundleName": "Codex Relay", "CFBundleDisplayName": "Codex Relay",
                  "CFBundleIdentifier": "com.example.codex-relay", "CFBundleExecutable": "codex-relay",
                  "CFBundlePackageType": "APPL", "CFBundleShortVersionString": "0.1.4",
                  "CFBundleVersion": "5", "LSMinimumSystemVersion": "13.0", "LSUIElement": True}, stream)
(contents / "Resources").mkdir(exist_ok=True)
shutil.copyfile(DIST / "THIRD-PARTY-NOTICES.txt", contents / "Resources/THIRD-PARTY-NOTICES.txt")
with zipfile.ZipFile(DIST / "CodexRelay-macos-universal.zip", "w", compression=zipfile.ZIP_DEFLATED) as archive:
    for path in bundle.rglob("*"):
        if path.is_file():
            archive.write(path, path.relative_to(DIST))
shutil.copyfile("/etc/ssl/certs/ca-certificates.crt", DIST / "ca-certificates.crt")
shutil.copyfile(ROOT / "docs/INSTALL.txt", DIST / "INSTALL.txt")
files = [p for p in DIST.iterdir() if p.is_file() and p.name not in ("SHA256SUMS", "ca-certificates.crt", "codex-relay")]
(DIST / "SHA256SUMS").write_text("".join(f"{hashlib.sha256(p.read_bytes()).hexdigest()}  {p.name}\n" for p in sorted(files)))
print("Created macOS universal .app ZIP and SHA256SUMS", flush=True)
