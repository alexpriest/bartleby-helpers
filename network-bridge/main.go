// bartleby-bridge is Bartleby's helper for the chat networks mautrix's bridgev2 connectors reach:
// Telegram, Signal, Messenger, Instagram, LinkedIn and X. One process carries one network
// account (--network NAME).
//
// It embeds the network's bridgev2 connector, with a local adapter (adapter.go) where a Matrix
// homeserver would be: nothing here speaks Matrix, and no homeserver, appservice or Matrix
// encryption code is linked. Like bartleby-wa it speaks newline-delimited JSON on stdout, takes
// newline-delimited JSON commands on stdin in `serve` mode, and writes everything it receives
// into messages.sqlite, which Bartleby reads read-only.
//
// What it never does: send a read receipt, a typing indicator or presence. The adapter never
// queues an ephemeral event, and ImplicitReadReceipts is forced off for every connector
// (privateNetwork in networks.go).
//
// Spec: docs/network-bridge-spec.md.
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
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/rs/zerolog"
	_ "modernc.org/sqlite"
)

// Version is the helper's own version; Protocol is the wire contract's.
const (
	Version  = "0.1.0"
	Protocol = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bartleby-bridge", flag.ContinueOnError)
	fs.SetOutput(stderr)
	networkName := fs.String("network", "", "the network: "+strings.Join(compiledNetworks(), ", "))
	dir := fs.String("dir", "", "directory holding bridge.db and messages.sqlite (default ~/Library/Application Support/Bartleby/Networks/<network>)")
	configPath := fs.String("config", "", "optional JSON file of secrets, e.g. Telegram's api_id and api_hash")
	limit := fs.Int("limit", 50, "rows to print for chats and messages")
	historySince, historyBackfill := addHistoryFlags(fs)
	out := NewEmitter(stdout)
	rest, err := parseInterleaved(fs, args)
	if err != nil {
		return 2
	}
	if len(rest) == 0 {
		out.Error("", "usage: bartleby-bridge --network NAME [--dir DIR] [--config FILE] version|status|serve|chats|messages CHAT|logout")
		return 2
	}
	verb, verbArgs := rest[0], rest[1:]
	if verb == "version" {
		v := map[string]any{"event": "version", "version": Version, "protocol": Protocol, "networks": compiledNetworks()}
		if *networkName != "" {
			v["network"] = *networkName
		}
		out.Emit(v)
		return 0
	}
	n, ok := networks[*networkName]
	if !ok {
		out.Error("", fmt.Sprintf("unknown network %q; this binary carries: %s", *networkName, strings.Join(compiledNetworks(), ", ")))
		return 2
	}
	if *dir == "" {
		*dir = defaultDir(n.Name)
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		out.Error("", err.Error())
		return 1
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	switch verb {
	case "chats", "messages":
		// Reads touch only messages.sqlite: no bridge, no network, no lock.
		return readVerb(ctx, out, n, *dir, verb, verbArgs, *limit)
	case "status", "serve", "logout":
	default:
		out.Error("", "unknown verb: "+verb)
		return 2
	}

	secrets, err := loadSecrets(*configPath)
	if err != nil {
		out.Error("", err.Error())
		return 2
	}
	if verb == "status" {
		// Status is passive: no lock (it may run beside serve), no bridge, nothing created.
		if err := checkStores(*dir); err != nil {
			out.Emit(map[string]any{"event": "error", "id": "", "code": "store_mismatch", "error": err.Error()})
			return 1
		}
		st, err := PassiveStatus(n, *dir, secrets)
		if err != nil {
			out.Error("", err.Error())
			return 1
		}
		out.Emit(st)
		return 0
	}
	unlock, err := lockDir(*dir)
	if err != nil {
		out.Error("", err.Error())
		return 1
	}
	defer unlock()

	if err := checkStores(*dir); err != nil {
		if verb == "logout" {
			// Logging out is how a mismatched pair is cleared.
			if err := removeStores(*dir); err != nil {
				out.Error("", err.Error())
				return 1
			}
			out.Emit(map[string]any{"event": "logged_out", "reason": "requested"})
			return 0
		}
		out.Emit(map[string]any{"event": "error", "id": "", "code": "store_mismatch", "error": err.Error()})
		return 1
	}

	history := HistoryLimit{SinceMS: *historySince, Backfill: *historyBackfill}
	h, err := Open(ctx, n, *dir, secrets, history, out, newLogger(stderr))
	if err != nil {
		out.Error("", err.Error())
		return 1
	}
	code := 0
	switch verb {
	case "serve":
		code = h.Serve(ctx, stdin)
	case "logout":
		code = h.Logout(ctx, "")
	}
	h.Close()
	if h.wipe {
		if err := removeStores(*dir); err != nil {
			out.Error("", "logged out, but the databases were not removed: "+err.Error())
			return 1
		}
	}
	return code
}

// Set at build time with -ldflags "-X main.builtinTelegramAPIID=… -X main.builtinTelegramAPIHash=…".
var (
	builtinTelegramAPIID   string
	builtinTelegramAPIHash string
)

func loadSecrets(path string) (Secrets, error) {
	var s Secrets
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return s, fmt.Errorf("read --config: %w", err)
		}
		// Accept the spec's plain names as well as the prefixed ones.
		var loose struct {
			Secrets
			APIID   json.Number `json:"api_id"`
			APIHash string      `json:"api_hash"`
		}
		if err := json.Unmarshal(raw, &loose); err != nil {
			return s, fmt.Errorf("parse --config: %w", err)
		}
		s = loose.Secrets
		if s.TelegramAPIID == 0 && loose.APIID != "" {
			id, err := loose.APIID.Int64()
			if err != nil {
				return s, fmt.Errorf("parse --config api_id: %w", err)
			}
			s.TelegramAPIID = int(id)
		}
		if s.TelegramAPIHash == "" {
			s.TelegramAPIHash = loose.APIHash
		}
	}
	// Build-time defaults (scripts/build-app.sh passes them with -ldflags -X), so the shipped
	// helper carries Bartleby's one registered Telegram app without a config file.
	if s.TelegramAPIID == 0 && builtinTelegramAPIID != "" {
		if id, err := strconv.Atoi(builtinTelegramAPIID); err == nil {
			s.TelegramAPIID = id
		}
	}
	if s.TelegramAPIHash == "" {
		s.TelegramAPIHash = builtinTelegramAPIHash
	}
	if v := os.Getenv("BARTLEBY_TELEGRAM_API_ID"); v != "" {
		id, err := strconv.Atoi(v)
		if err != nil {
			return s, errors.New("BARTLEBY_TELEGRAM_API_ID is not a number")
		}
		s.TelegramAPIID = id
	}
	if v := os.Getenv("BARTLEBY_TELEGRAM_API_HASH"); v != "" {
		s.TelegramAPIHash = v
	}
	return s, nil
}

// newLogger writes bridgev2's and the connector's logs to stderr, never stdout, which is the
// wire. BARTLEBY_BRIDGE_LOG sets the level (default info).
func newLogger(w io.Writer) zerolog.Logger {
	level, err := zerolog.ParseLevel(os.Getenv("BARTLEBY_BRIDGE_LOG"))
	if err != nil || os.Getenv("BARTLEBY_BRIDGE_LOG") == "" {
		level = zerolog.InfoLevel
	}
	return zerolog.New(w).Level(level).With().Timestamp().Logger()
}

func readVerb(ctx context.Context, out *Emitter, n *Network, dir, verb string, args []string, limit int) int {
	b, m := storeFiles(dir)
	if !m {
		if b {
			out.Emit(map[string]any{"event": "error", "id": "", "code": "store_mismatch", "error": errStoreMismatch.Error()})
			return 1
		}
		return 0
	}
	store, err := OpenMessageStore(filepath.Join(dir, "messages.sqlite"), n.Name)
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
		out.Error("", "usage: bartleby-bridge --network NAME messages CHAT")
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

func defaultDir(network string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", network)
	}
	return filepath.Join(home, "Library", "Application Support", "Bartleby", "Networks", network)
}

// Emitter writes one JSON object per line. bridgev2 calls the adapter from many goroutines, so
// every write takes the lock.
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

// lockDir makes sure only one process holds a network account at a time: two connections with
// one session make most networks drop the first.
func lockDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errors.New("another bridge helper is already running for this account")
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
