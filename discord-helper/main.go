// bartleby-discord is Bartleby's Discord helper: an on-device Discord client for the person's
// DMs and group DMs.
//
// It speaks the network bridge contract (docs/network-bridge-spec.md): the same verbs, NDJSON
// events and commands, directory layout, lock and messages.sqlite schema as bartleby-bridge, so
// Bartleby drives it with the same code. mautrix-discord is not a bridgev2 connector, so this is
// a direct client on Beeper's fork of discordgo, which carries the user-account support (the
// browser client's identify, headers and heartbeats).
//
// What it never does: send a typing indicator, acknowledge (mark read) a message, change the
// person's presence or settings, or send anything Bartleby did not explicitly ask it to send. It
// identifies with the fork's defaults, which include presence "invisible"; see README.md for
// exactly what that sends. guard.go refuses the REST calls that would break those rules.
//
// Guild (server) channels are out of scope for this first cut: their messages are never stored.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
)

// Version is the helper's own version. Bartleby's contract test asserts the bundled binary
// reports the version build-app.sh names.
const Version = "0.1.0"

// Protocol is the bridge contract's protocol version.
const Protocol = 2

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, ProductionEnv()))
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, env Env) int {
	fs := flag.NewFlagSet("bartleby-discord", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	network := fs.String("network", NetworkName, "the network; this helper serves only discord")
	dir := fs.String("dir", "", "directory holding session.json, messages.sqlite and media/")
	_ = fs.String("config", "", "optional JSON config (Discord needs no secrets from it)")
	limit := fs.Int("limit", 50, "rows to print for chats and messages")
	out := NewEmitter(stdout)
	rest, err := parseInterleaved(fs, args)
	if err != nil {
		return 2
	}
	if *network != NetworkName {
		out.Error("", fmt.Sprintf("this helper serves --network %s, not %q", NetworkName, *network))
		return 2
	}
	if len(rest) == 0 {
		out.Error("", "usage: bartleby-discord [--network discord] [--dir DIR] version|status|serve|chats|messages CHAT|logout")
		return 2
	}
	verb, verbArgs := rest[0], rest[1:]
	if verb == "version" {
		out.Emit(map[string]any{
			"event": "version", "version": Version, "protocol": Protocol,
			"network": NetworkName, "networks": []string{NetworkName},
		})
		return 0
	}
	if *dir == "" {
		*dir = defaultDir()
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		out.Error("", err.Error())
		return 1
	}

	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer cancel()

	switch verb {
	case "status":
		return statusVerb(out, *dir)
	case "chats", "messages":
		// Reads touch only messages.sqlite: no session, no network, no lock.
		return readVerb(ctx, out, *dir, verb, verbArgs, *limit)
	case "serve", "logout":
	default:
		out.Error("", "unknown verb: "+verb)
		return 2
	}

	unlock, err := lockDir(*dir)
	if err != nil {
		out.Error("", err.Error())
		return 1
	}
	defer unlock()

	if verb == "logout" {
		sess, _ := LoadSession(*dir)
		return logoutVerb(ctx, out, *dir, sess, env)
	}

	h, code := Open(ctx, *dir, out, env)
	if h == nil {
		return code
	}
	defer h.Close()
	return h.Serve(ctx, stdin)
}

// parseInterleaved accepts flags before or after the verb. Everything after a bare "--" is
// positional.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return positional, nil
		}
		if args[0] == "--" {
			return append(positional, args[1:]...), nil
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}

func defaultDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return filepath.Join(home, "Library", "Application Support", "Bartleby", "Networks", NetworkName)
}

func statusVerb(out *Emitter, dir string) int {
	sess, err := LoadSession(dir)
	if err != nil {
		out.Error("", err.Error())
		return 1
	}
	status := map[string]any{"event": "status", "network": NetworkName, "version": Version, "logged_in": sess.LoggedIn()}
	if sess != nil {
		status["remote_id"] = sess.UserID
		status["remote_name"] = sess.Username
	}
	out.Emit(status)
	return 0
}

func readVerb(ctx context.Context, out *Emitter, dir, verb string, args []string, limit int) int {
	path := filepath.Join(dir, MessagesFileName)
	if _, err := os.Stat(path); err != nil {
		out.Error("", "no messages.sqlite in "+dir)
		return 1
	}
	store, err := OpenMessageStore(path)
	if err != nil {
		out.Error("", err.Error())
		return 1
	}
	defer store.Close()
	if verb == "chats" {
		chats, err := store.Chats(ctx, limit)
		if err != nil {
			out.Error("", err.Error())
			return 1
		}
		for _, c := range chats {
			out.Emit(map[string]any{"event": "chat", "chat": c})
		}
		return 0
	}
	if len(args) != 1 {
		out.Error("", "usage: bartleby-discord messages CHAT")
		return 2
	}
	rows, err := store.Messages(ctx, args[0], limit)
	if err != nil {
		out.Error("", err.Error())
		return 1
	}
	for _, m := range rows {
		out.Emit(map[string]any{"event": "message", "message": m})
	}
	return 0
}

// Emitter writes one JSON object per line. Gateway handlers, the downloader and the command
// loop all write, so every write takes the lock.
type Emitter struct {
	mu  sync.Mutex
	enc *json.Encoder
}

func NewEmitter(w io.Writer) *Emitter {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return &Emitter{enc: enc}
}

func (e *Emitter) Emit(v any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.enc.Encode(v)
}

func (e *Emitter) Error(id, message string) {
	e.Emit(map[string]any{"event": "error", "id": id, "error": message})
}

func (e *Emitter) ErrorCode(id, code, message string) {
	e.Emit(map[string]any{"event": "error", "id": id, "code": code, "error": message})
}

// lockDir makes sure only one process holds an account at a time: two gateway sessions with one
// token look like two clients, and two writers would fight over messages.sqlite.
func lockDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errors.New("another Discord helper is already running for this account")
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func bgctx() context.Context { return context.Background() }
