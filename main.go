package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"time"
)

func main() {
	if e := dispatch(os.Args[1:]); e != nil {
		log.Print(e)
		os.Exit(1)
	}
}
func dispatch(args []string) error {
	if len(args) == 0 {
		return runUI()
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "version":
		fmt.Println(version)
		return nil
	case "licenses":
		fmt.Print(thirdPartyNotices)
		return nil
	case "server":
		addr := fs.String("listen", ":8788", "HTTP listen address behind the HTTPS reverse proxy")
		data := fs.String("data", "/data/relay.db", "Durable queue database")
		secret := fs.String("admin-token-file", "", "Private file containing an administrator token")
		if e := fs.Parse(args[1:]); e != nil {
			return e
		}
		b, e := os.ReadFile(*secret)
		if e != nil {
			return e
		}
		return serveRelay(*addr, *data, strings.TrimSpace(string(b)))
	case "health":
		raw := fs.String("url", "http://127.0.0.1:8788", "Relay URL")
		if e := fs.Parse(args[1:]); e != nil {
			return e
		}
		c, e := newClient(*raw, "")
		if e != nil {
			return e
		}
		return c.request(ctx, "GET", "/healthz", nil, nil)
	case "invite", "revoke", "routing-policy":
		raw := fs.String("url", "http://127.0.0.1:8788", "Relay URL")
		tokenFile := fs.String("admin-token-file", "", "Administrator token file")
		name := fs.String("name", "", "Device name")
		members := fs.String("members", "", "Comma-separated group members (routing-policy)")
		humanName := fs.String("human-name", "user", "Human display name (routing-policy)")
		if e := fs.Parse(args[1:]); e != nil {
			return e
		}
		token, e := os.ReadFile(*tokenFile)
		if e != nil {
			return e
		}
		c, e := newClient(*raw, strings.TrimSpace(string(token)))
		if e != nil {
			return e
		}
		var out any
		if args[0] == "routing-policy" {
			list := []string{}
			if *members != "" {
				for _, name := range strings.Split(*members, ",") {
					list = append(list, strings.TrimSpace(name))
				}
			}
			e = c.request(ctx, "PUT", "/api/admin/routing", RoutingPolicy{HumanName: *humanName, Members: list}, &out)
		} else if args[0] == "invite" {
			e = c.request(ctx, "POST", "/api/admin/invitations", map[string]string{"name": *name}, &out)
		} else {
			e = c.request(ctx, "DELETE", "/api/admin/devices/"+*name, nil, &out)
		}
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(out)
	case "setup":
		return runUI()
	case "sessions":
		codex := fs.String("codex", "", "Codex executable path")
		if e := fs.Parse(args[1:]); e != nil {
			return e
		}
		ctx, done := context.WithTimeout(ctx, 60*time.Second)
		defer done()
		rpc, e := discoverRPC(ctx, *codex)
		if e != nil {
			return e
		}
		defer rpc.Close()
		threads, e := rpc.threads(ctx)
		if e != nil {
			return e
		}
		for _, t := range threads {
			fmt.Printf("%s\t%s\t%s\n", t.ID, t.Name, t.Cwd)
		}
		return nil
	case "pair":
		raw := fs.String("url", defaultURL, "Relay URL")
		code := fs.String("code", "", "One-use pairing code")
		codex := fs.String("codex", "", "Codex executable path")
		if e := fs.Parse(args[1:]); e != nil {
			return e
		}
		if _, e := os.Stat(configPath()); e == nil {
			return errors.New("already paired; preserve or explicitly remove the existing configuration first")
		}
		c, e := newClient(*raw, "")
		if e != nil {
			return e
		}
		var config Config
		if e = c.request(ctx, "POST", "/api/enroll", map[string]string{"code": *code}, &config); e != nil {
			return e
		}
		config.URL = *raw
		config.Codex = *codex
		if e = writeJSON(configPath(), config); e != nil {
			return e
		}
		fmt.Println("Paired as", config.Device)
		return nil
	case "bind":
		name := fs.String("name", "main", "Local session alias")
		thread := fs.String("thread", "", "Codex thread UUID")
		if e := fs.Parse(args[1:]); e != nil {
			return e
		}
		if !validName.MatchString(*name) || *thread == "" {
			return errors.New("valid alias and --thread required")
		}
		c, e := loadConfig(configPath())
		if e != nil {
			return e
		}
		c.Sessions[*name] = *thread
		client, e := newClient(c.URL, c.Token)
		if e != nil {
			return e
		}
		if e = client.request(ctx, "PUT", "/api/sessions", map[string]any{"routing": true, "sessions": c.Sessions}, nil); e != nil {
			return e
		}
		return writeJSON(configPath(), c)
	case "run":
		c, e := loadConfig(configPath())
		if e != nil {
			return e
		}
		a, e := newAgent(c, configPath())
		if e != nil {
			return e
		}
		e = a.run(ctx)
		if errors.Is(e, context.Canceled) {
			return nil
		}
		return e
	case "devices", "status", "send", "message", "mcp", "install-autostart":
		c, e := loadConfig(configPath())
		if e != nil {
			return e
		}
		client, e := newClient(c.URL, c.Token)
		if e != nil {
			return e
		}
		switch args[0] {
		case "mcp":
			return serveMCP(c, client)
		case "install-autostart":
			return installAutostart()
		case "status":
			return json.NewEncoder(os.Stdout).Encode(map[string]any{"device": c.Device, "url": c.URL, "sessions": c.Sessions, "config": configPath()})
		case "devices":
			var out any
			if e = client.request(ctx, "GET", "/api/devices", nil, &out); e != nil {
				return e
			}
			return json.NewEncoder(os.Stdout).Encode(out)
		case "message":
			id := fs.String("id", "", "Message ID")
			if e := fs.Parse(args[1:]); e != nil {
				return e
			}
			var out Message
			if e = client.request(ctx, "GET", "/api/messages/"+*id, nil, &out); e != nil {
				return e
			}
			return json.NewEncoder(os.Stdout).Encode(out)
		case "send":
			to := fs.String("to", "", "device[:session] or ALL")
			source := fs.String("from", "", "Local alias receiving the reply; empty means CLI mailbox only")
			text := fs.String("message", "", "Text, or '-' for stdin")
			wait := fs.Bool("wait", false, "Wait for the result")
			timeout := fs.Duration("timeout", 10*time.Minute, "Maximum wait time")
			if e := fs.Parse(args[1:]); e != nil {
				return e
			}
			if *text == "-" {
				b, e := io.ReadAll(io.LimitReader(os.Stdin, 32769))
				if e != nil {
					return e
				}
				*text = string(b)
			}
			target, alias, e := destination(*to)
			if e != nil {
				return e
			}
			m, e := client.send(ctx, SendInput{ID: randomID(), To: target, Session: alias, FromSession: *source, Text: *text})
			if e != nil {
				return e
			}
			if !*wait {
				return json.NewEncoder(os.Stdout).Encode(m)
			}
			waitCtx, done := context.WithTimeout(ctx, *timeout)
			defer done()
			for {
				if e = client.request(waitCtx, "GET", "/api/messages/"+m.ID, nil, &m); e != nil {
					return e
				}
				if m.State == "completed" {
					if m.Failure != "" {
						return errors.New(m.Failure)
					}
					fmt.Println(m.Result)
					return nil
				}
				if !pause(waitCtx, time.Second) {
					return waitCtx.Err()
				}
			}
		}
	case "help", "--help", "-h":
		fmt.Println("Codex Relay", version, "\n\nNo arguments: open setup/status in your browser.\nCommands: server, setup, pair, sessions, bind, run, send, message, devices, status,\n          mcp, install-autostart, invite, revoke, routing-policy, health, version\nUse COMMAND --help for options.")
		return nil
	default:
		return fmt.Errorf("unknown command %q; use help", args[0])
	}
	return nil
}
