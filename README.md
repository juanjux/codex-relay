# Codex Relay / Gateway

A persistent message server and connectors for Codex CLI sessions on Linux,
macOS, and Windows. Clients use outbound HTTPS connections. Each device selects
the conversations it accepts and keeps its configuration locally. The gateway
allows the desktop app and message receiver to share the same local Codex daemon.

This repository contains source code, tests, and documentation. It does not
include configuration from a real deployment, credentials, databases, sessions,
logs, or compiled packages. All example names and addresses are fictional.
`relay.example.com` is a placeholder: configure your own server.

## Requirements and building

- Go 1.27.3 or a later version compatible with `go.mod`.
- Codex CLI with `app-server daemon` and `app-server proxy` for the connector.
- Python 3 to generate cross-platform packages.
- An HTTPS reverse proxy to expose the server beyond loopback.

```sh
go test ./...
go build -trimpath -o dist/codex-relay .
```

`go test` uses simulated servers and processes. Tests against a real daemon are
optional and skipped unless `RELAY_LIVE_THREAD` is set; they are not required to
build the project or run its unit tests.

To build Linux/Windows binaries and a universal macOS app:

```sh
python3 scripts/package.py
```

The script finds `go` on `PATH`; set `RELAY_GO` to use another executable. It
creates `dist/`, third-party notices, and SHA-256 checksums. The Dockerfile uses
the generated Linux binary and the system public CA certificate bundle; it does
not include the operator's private certificates. macOS requires version 13 or
later. Packages have no developer signature or Apple notarization: follow the
security controls and policies of the devices where you install them.

## Example server

Create a private administrator token file and a directory for the persistent
queue. The following command generates a new credential locally; do not copy an
existing token into this repository:

```sh
umask 077
mkdir -p private data
openssl rand -hex 24 > private/admin-token
./dist/codex-relay server --listen 127.0.0.1:8788 \
  --data ./data/relay.db --admin-token-file ./private/admin-token
```

Configure your own HTTPS reverse proxy, rate-limit requests, and block public
access to `/api/admin/`. Administration must remain on loopback or a protected
channel. This distribution does not include a production deployment configuration.

Generate a one-time invitation for a fictional device:

```sh
./dist/codex-relay invite --name laptop --admin-token-file ./private/admin-token
```

Invitations expire after 15 minutes. Each device receives its own credential and
can be revoked with `revoke`. Do not distribute the administrator token to clients.

## Pairing and the desktop app

1. Install Codex CLI and sign in on your own device.
2. Run the connector without arguments to open local setup.
3. Enter your HTTPS server, for example `https://relay.example.com`.
4. Paste the invitation, find conversations, select one, and save.
5. Enable MCP or startup at login only if you want to use them.

The default alias is `main`. The connector stores its credential and local
journal in the user profile; do not include them in Git or packages. Clients do
not require SSH or inbound network connections. See the [installation guide](docs/INSTALL.txt).

To share the daemon with the desktop app, quit the app completely and use
**Open Codex with Relay**. The launcher configures the transport only in its child
process; it does not modify the app or global environment variables. Keep Relay
running. Transport availability depends on the Codex desktop version and may change.

The gateway preserves approval requests and decisions. For older clients, it can
omit `codex_app` tool selectors only when that server is absent from the effective
configuration. It does not remove valid definitions, change permissions, or write
the Codex configuration file.

## CLI and MCP tools

```sh
codex-relay devices
codex-relay sessions
codex-relay bind --name main --thread EXAMPLE_THREAD_ID
codex-relay send --to laptop:main --from main --message 'Check the project version'
codex-relay send --to laptop:main --message 'Describe the project status' --wait
codex-relay message --id EXAMPLE_MESSAGE_ID
codex-relay status
```

`--from` identifies the local conversation that receives the response. Without it,
the result stays in the mailbox available through the CLI/MCP. `--message -` reads
from stdin. The MCP tools `relay_devices`, `relay_send`, and `relay_message` list
destinations, send requests, and retrieve results.

## Prefixes and groups

In desktop conversations opened through the gateway, a prefix at the beginning
of a message routes it to another device:

- `[laptop] Check the version`: direct message.
- `[ALL] Check the status`: broadcast to the configured group.

Example policy with fictional names:

```sh
codex-relay routing-policy --human-name alex --members server,workstation,laptop \
  --admin-token-file ./private/admin-token
```

The server attributes the source to the device credential. This is not a user
signature against a compromised connector. Recipients receive the request in
their configured conversation; responses return to the exact source conversation.
A group uses a snapshot of authorized members online when sending. Direct messages
can remain queued for an offline device.

Only text is supported. Attachments are explicitly rejected. Informational group
responses are distributed once and do not trigger another round of messages.
Groups support up to 16 members; each shared response is limited to 8 KiB.

## Delivery and permissions

Pending messages expire after 7 days, and results are retained for up to 30 days
from sending. The receiver waits if the conversation is busy. If a delivery is
ambiguous after an interruption, it does not automatically repeat a task that
might have changed files.

Conversation permissions are not expanded. The receiver rejects manual approval
requests on its connection; tasks requiring approval must continue in the local
client. The desktop transport preserves approval requests without answering them
on the user's behalf.

The server stores its queue and credential-verification hashes in bbolt.
Connectors keep tokens locally. Messages are not end-to-end encrypted: the server
operator and anyone with access to backups can read them. Keep databases, backups,
and credentials outside this repository.

## Compatibility

The canonical packaged guide and download are named `INSTALL.txt`. The previous
guide URL remains a technical alias serving the same English file. The legacy
broadcast destination alias is still accepted; new commands, examples, and MCP
instructions use `ALL`. These aliases do not change the message protocol.

## Third-party licenses

`docs/THIRD-PARTY-NOTICES.txt` is preserved. The `codex-relay licenses` command
prints these notices, which are also included when generating packages.
