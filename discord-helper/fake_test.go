package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeDiscord is the only Discord any test talks to: one local httptest server standing in for
// discord.com's REST API, the CDN, the gateway and the QR login gateway. Tests use the production
// URLs; rewriteTransport sends them here and refuses every host it does not know, so no test can
// reach a real server even by mistake.
type fakeDiscord struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	tokens   map[string]fakeUser // valid token → whose
	requests []fakeRequest
	history  map[string][]map[string]any // channel → messages, newest first
	channels map[string]map[string]any
	cdn      map[string][]byte
	nextID   int64

	// Gateway.
	ready      func(token string) map[string]any
	identifies chan map[string]any
	gwOut      chan gwFrame
	gwConns    int
	resumed    chan struct{}
	gwClose    chan websocket.StatusCode
	// gatewayRejects closes every identify with 4004 while REST still accepts the token.
	gatewayRejects bool

	// QR login.
	raToken      string
	raUser       fakeUser
	raFinger     string
	raCancel     bool
	raPubKey     *rsa.PublicKey
	raProofOK    chan bool
	ticketIssued string
}

type fakeUser struct{ ID, Username, GlobalName string }

type fakeRequest struct {
	Method, Path string
	Body         string
}

type gwFrame struct {
	t string
	d any
}

func newFakeDiscord(t *testing.T) *fakeDiscord {
	t.Helper()
	f := &fakeDiscord{
		t: t, tokens: map[string]fakeUser{}, history: map[string][]map[string]any{},
		channels: map[string]map[string]any{}, cdn: map[string][]byte{}, nextID: 1400000000000000000,
		identifies: make(chan map[string]any, 8), gwOut: make(chan gwFrame, 64),
		resumed: make(chan struct{}, 4), gwClose: make(chan websocket.StatusCode, 4),
		raProofOK: make(chan bool, 1),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/gw/", f.serveGateway)
	mux.HandleFunc("/ra/", f.serveRemoteAuth)
	mux.HandleFunc("/cdn/", f.serveCDN)
	mux.HandleFunc("/", f.serveREST)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// env is the production Env with its transports pointed here. The Guard stays in front, where it
// is in production.
func (f *fakeDiscord) env() Env {
	target, _ := url.Parse(f.srv.URL)
	rt := &rewriteTransport{target: target, next: &http.Transport{}}
	return Env{
		HTTP:        &http.Client{Timeout: 20 * time.Second, Transport: Guard{Next: rt}},
		GatewayHTTP: &http.Client{Transport: Guard{Next: rt}},
		GatewayURL:  "wss://gateway.discord.gg/",
	}
}

type rewriteTransport struct {
	target *url.URL
	next   http.RoundTripper
}

var fakeHostPrefix = map[string]string{
	"discord.com":                    "",
	"cdn.discordapp.com":             "/cdn",
	"gateway.discord.gg":             "/gw",
	"remote-auth-gateway.discord.gg": "/ra",
}

func (r *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	prefix, ok := fakeHostPrefix[req.URL.Hostname()]
	if !ok {
		return nil, fmt.Errorf("test transport: refusing real host %q", req.URL.Host)
	}
	out := req.Clone(req.Context())
	u := *req.URL
	u.Scheme, u.Host = "http", r.target.Host
	u.Path = prefix + req.URL.Path
	if u.RawPath != "" {
		u.RawPath = prefix + req.URL.RawPath
	}
	if prefix != "" && !strings.HasSuffix(u.Path, "/") && req.URL.Path == "" {
		u.Path += "/"
	}
	out.URL, out.Host = &u, r.target.Host
	return r.next.RoundTrip(out)
}

func (f *fakeDiscord) addToken(token string, u fakeUser) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens[token] = u
}

func (f *fakeDiscord) record(r *http.Request, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, fakeRequest{Method: r.Method, Path: r.URL.Path, Body: body})
}

func (f *fakeDiscord) requestsMatching(method, prefix string) []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeRequest
	for _, r := range f.requests {
		if r.Method == method && strings.HasPrefix(r.Path, prefix) {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeDiscord) allRequests() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRequest(nil), f.requests...)
}

func (f *fakeDiscord) newID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID += 1 << 22
	return fmt.Sprint(f.nextID)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeDiscord) userFor(r *http.Request) (fakeUser, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.tokens[r.Header.Get("Authorization")]
	return u, ok
}

func (f *fakeDiscord) serveREST(w http.ResponseWriter, r *http.Request) {
	var body string
	var multipartPayload map[string]any
	var multipartFile string
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			part, err := mr.NextPart()
			if err != nil {
				break
			}
			raw, _ := io.ReadAll(part)
			if part.FormName() == "payload_json" {
				_ = json.Unmarshal(raw, &multipartPayload)
				body = string(raw)
			} else {
				multipartFile = part.FileName()
			}
		}
	} else {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
	}
	f.record(r, body)
	p := strings.TrimPrefix(r.URL.Path, "/api/v9")

	if p == "/users/@me/remote-auth/login" && r.Method == http.MethodPost {
		var in struct{ Ticket string }
		_ = json.Unmarshal([]byte(body), &in)
		f.mu.Lock()
		ok, pub, token := in.Ticket != "" && in.Ticket == f.ticketIssued, f.raPubKey, f.raToken
		f.mu.Unlock()
		if !ok || pub == nil {
			writeJSON(w, 400, map[string]any{"message": "Invalid ticket", "code": 50035})
			return
		}
		enc, _ := rsa.EncryptOAEP(sha256.New(), rand.Reader, pub, []byte(token), nil)
		writeJSON(w, 200, map[string]any{"encrypted_token": base64.StdEncoding.EncodeToString(enc)})
		return
	}

	me, ok := f.userFor(r)
	if !ok {
		writeJSON(w, 401, map[string]any{"message": "401: Unauthorized", "code": 0})
		return
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/users/@me" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"id": me.ID, "username": me.Username, "global_name": me.GlobalName})
	case p == "/auth/logout" && r.Method == http.MethodPost:
		w.WriteHeader(204)
	case len(parts) == 2 && parts[0] == "channels" && r.Method == http.MethodGet:
		f.mu.Lock()
		ch, ok := f.channels[parts[1]]
		f.mu.Unlock()
		if !ok {
			writeJSON(w, 404, map[string]any{"message": "Unknown Channel", "code": 10003})
			return
		}
		writeJSON(w, 200, ch)
	case len(parts) == 3 && parts[0] == "channels" && parts[2] == "messages" && r.Method == http.MethodGet:
		f.mu.Lock()
		msgs := f.history[parts[1]]
		f.mu.Unlock()
		if msgs == nil {
			msgs = []map[string]any{}
		}
		if after := r.URL.Query().Get("after"); after != "" {
			var newer []map[string]any
			for _, m := range msgs {
				if snowflakeLess(after, m["id"].(string)) {
					newer = append(newer, m)
				}
			}
			msgs = newer
		}
		writeJSON(w, 200, msgs)
	case len(parts) == 3 && parts[0] == "channels" && parts[2] == "messages" && r.Method == http.MethodPost:
		var in map[string]any
		if multipartPayload != nil {
			in = multipartPayload
		} else {
			_ = json.Unmarshal([]byte(body), &in)
		}
		id := f.newID()
		msg := map[string]any{
			"id": id, "channel_id": parts[1], "type": 0, "content": in["content"],
			"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			"author":    map[string]any{"id": me.ID, "username": me.Username},
		}
		if ref, ok := in["message_reference"].(map[string]any); ok {
			msg["type"] = 19
			msg["message_reference"] = ref
		}
		if multipartFile != "" {
			msg["attachments"] = []map[string]any{{
				"id": "att" + id, "filename": multipartFile, "content_type": "image/png", "size": 4,
				"url": "https://cdn.discordapp.com/attachments/" + parts[1] + "/att" + id + "/" + multipartFile,
			}}
		}
		writeJSON(w, 200, msg)
	case len(parts) == 4 && parts[0] == "channels" && parts[2] == "messages" && r.Method == http.MethodPatch:
		var in map[string]any
		_ = json.Unmarshal([]byte(body), &in)
		writeJSON(w, 200, map[string]any{
			"id": parts[3], "channel_id": parts[1], "type": 0, "content": in["content"],
			"timestamp":        "2026-11-20T10:00:00Z",
			"edited_timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			"author":           map[string]any{"id": me.ID, "username": me.Username},
		})
	case len(parts) == 4 && parts[0] == "channels" && parts[2] == "messages" && r.Method == http.MethodDelete:
		w.WriteHeader(204)
	case len(parts) == 7 && parts[2] == "messages" && parts[4] == "reactions" && (r.Method == http.MethodPut || r.Method == http.MethodDelete):
		w.WriteHeader(204)
	default:
		writeJSON(w, 404, map[string]any{"message": "404: Not Found", "code": 0})
	}
}

func (f *fakeDiscord) serveCDN(w http.ResponseWriter, r *http.Request) {
	f.record(r, "")
	f.mu.Lock()
	data, ok := f.cdn[strings.TrimPrefix(r.URL.Path, "/cdn")]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(data)
}

// serveGateway speaks enough of the gateway for a user client: hello, identify → READY (or a
// 4004 close for a token it does not know), resume → RESUMED, heartbeat acks, then whatever
// dispatches the test pushes.
func (f *fakeDiscord) serveGateway(w http.ResponseWriter, r *http.Request) {
	f.record(r, "")
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(-1)
	f.mu.Lock()
	f.gwConns++
	f.mu.Unlock()
	ctx := r.Context()
	write := func(v any) error {
		raw, _ := json.Marshal(v)
		return conn.Write(ctx, websocket.MessageText, raw)
	}
	if write(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 41250}}) != nil {
		return
	}
	_, raw, err := conn.Read(ctx)
	if err != nil {
		return
	}
	var first struct {
		Op int             `json:"op"`
		D  json.RawMessage `json:"d"`
	}
	_ = json.Unmarshal(raw, &first)
	seq := 1
	switch first.Op {
	case 2:
		var ident map[string]any
		_ = json.Unmarshal(first.D, &ident)
		f.identifies <- ident
		token, _ := ident["token"].(string)
		f.mu.Lock()
		_, valid := f.tokens[token]
		valid = valid && !f.gatewayRejects
		f.mu.Unlock()
		if !valid {
			_ = conn.Close(4004, "Authentication failed.")
			return
		}
		if write(map[string]any{"op": 0, "s": seq, "t": "READY", "d": f.ready(token)}) != nil {
			return
		}
	case 6:
		f.resumed <- struct{}{}
		if write(map[string]any{"op": 0, "s": seq, "t": "RESUMED", "d": map[string]any{}}) != nil {
			return
		}
	default:
		return
	}
	go func() {
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var p struct {
				Op int `json:"op"`
			}
			_ = json.Unmarshal(raw, &p)
			if p.Op == 1 || p.Op == 40 {
				_ = write(map[string]any{"op": 11})
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case code := <-f.gwClose:
			_ = conn.Close(code, "")
			return
		case fr := <-f.gwOut:
			seq++
			if write(map[string]any{"op": 0, "s": seq, "t": fr.t, "d": fr.d}) != nil {
				return
			}
		}
	}
}

func (f *fakeDiscord) push(t string, d any) { f.gwOut <- gwFrame{t: t, d: d} }

// serveRemoteAuth plays Discord's side of the QR login, checking the client's proof with real
// cryptography: it encrypts a nonce to the key the client sent and accepts only SHA-256 of it.
func (f *fakeDiscord) serveRemoteAuth(w http.ResponseWriter, r *http.Request) {
	f.record(r, "")
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := r.Context()
	write := func(v any) error {
		raw, _ := json.Marshal(v)
		return conn.Write(ctx, websocket.MessageText, raw)
	}
	read := func() map[string]any {
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return nil
			}
			var p map[string]any
			_ = json.Unmarshal(raw, &p)
			if p["op"] == "heartbeat" {
				_ = write(map[string]any{"op": "heartbeat_ack"})
				continue
			}
			return p
		}
	}
	_ = write(map[string]any{"op": "hello", "heartbeat_interval": 41250, "timeout_ms": 120000})
	init := read()
	if init == nil || init["op"] != "init" {
		return
	}
	der, err := base64.StdEncoding.DecodeString(init["encoded_public_key"].(string))
	if err != nil {
		return
	}
	pubAny, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return
	}
	pub := pubAny.(*rsa.PublicKey)
	f.mu.Lock()
	f.raPubKey = pub
	f.mu.Unlock()
	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce)
	enc, _ := rsa.EncryptOAEP(sha256.New(), rand.Reader, pub, nonce, nil)
	_ = write(map[string]any{"op": "nonce_proof", "encrypted_nonce": base64.StdEncoding.EncodeToString(enc)})
	proof := read()
	sum := sha256.Sum256(nonce)
	ok := proof != nil && proof["op"] == "nonce_proof" && proof["proof"] == base64.RawURLEncoding.EncodeToString(sum[:])
	f.raProofOK <- ok
	if !ok {
		_ = conn.Close(4003, "invalid nonce proof")
		return
	}
	_ = write(map[string]any{"op": "pending_remote_init", "fingerprint": f.raFinger})
	payload := fmt.Sprintf("%s:0:avatarhash:%s", f.raUser.ID, f.raUser.Username)
	encUser, _ := rsa.EncryptOAEP(sha256.New(), rand.Reader, pub, []byte(payload), nil)
	_ = write(map[string]any{"op": "pending_ticket", "encrypted_user_payload": base64.StdEncoding.EncodeToString(encUser)})
	if f.raCancel {
		_ = write(map[string]any{"op": "cancel"})
		return
	}
	f.mu.Lock()
	f.ticketIssued = "ticket-" + f.raFinger
	f.mu.Unlock()
	_ = write(map[string]any{"op": "pending_login", "ticket": "ticket-" + f.raFinger})
	_ = read() // until the client closes
}

// ---- serve harness ----

type served struct {
	t      *testing.T
	stdin  *io.PipeWriter
	events chan map[string]any
	exit   chan int
	seen   []map[string]any
	mu     sync.Mutex
}

func startServe(t *testing.T, dir string, env Env) *served {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &served{t: t, stdin: inW, events: make(chan map[string]any, 1024), exit: make(chan int, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		code := run(ctx, []string{"--network", "discord", "--dir", dir, "serve"}, inR, outW, env)
		_ = outW.Close()
		s.exit <- code
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for sc.Scan() {
			var evt map[string]any
			if err := json.Unmarshal(sc.Bytes(), &evt); err != nil {
				t.Errorf("stdout line is not JSON: %q", sc.Text())
				continue
			}
			s.events <- evt
		}
		close(s.events)
	}()
	t.Cleanup(func() {
		_ = inW.Close()
		select {
		case <-s.exit:
		case <-time.After(10 * time.Second):
			t.Errorf("serve did not exit after stdin closed")
		}
		cancel()
	})
	return s
}

func (s *served) send(cmd map[string]any) {
	s.t.Helper()
	raw, _ := json.Marshal(cmd)
	if _, err := s.stdin.Write(append(raw, '\n')); err != nil {
		s.t.Fatalf("write command: %v", err)
	}
}

// waitFor returns the first event, seen or still to come, that matches.
func (s *served) waitFor(what string, match func(map[string]any) bool) map[string]any {
	s.t.Helper()
	s.mu.Lock()
	for _, e := range s.seen {
		if match(e) {
			s.mu.Unlock()
			return e
		}
	}
	s.mu.Unlock()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case e, ok := <-s.events:
			if !ok {
				s.t.Fatalf("stdout closed waiting for %s; saw %v", what, s.seen)
			}
			s.mu.Lock()
			s.seen = append(s.seen, e)
			s.mu.Unlock()
			if match(e) {
				return e
			}
		case <-deadline:
			s.t.Fatalf("timed out waiting for %s; saw %v", what, s.seen)
		}
	}
}

func isEvent(name string) func(map[string]any) bool {
	return func(e map[string]any) bool { return e["event"] == name }
}

func isResult(id string) func(map[string]any) bool {
	return func(e map[string]any) bool { return e["event"] == "result" && e["id"] == id }
}

func isState(state string) func(map[string]any) bool {
	return func(e map[string]any) bool { return e["event"] == "bridge_state" && e["state_event"] == state }
}

func (s *served) waitExit() int {
	s.t.Helper()
	select {
	case code := <-s.exit:
		s.exit <- code
		return code
	case <-time.After(15 * time.Second):
		s.t.Fatal("serve did not exit")
		return -1
	}
}

// seedLoggedIn writes the files a logged-in account leaves behind.
func seedLoggedIn(t *testing.T, dir, token, userID string) {
	t.Helper()
	if err := SaveSession(dir, &Session{Token: token, UserID: userID, Username: "me"}); err != nil {
		t.Fatal(err)
	}
	s, err := OpenMessageStore(filepath.Join(dir, MessagesFileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetMeta(context.Background(), metaRemoteID, userID); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
}

func readStore(t *testing.T, dir string) *MessageStore {
	t.Helper()
	s, err := OpenMessageStore(filepath.Join(dir, MessagesFileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}
