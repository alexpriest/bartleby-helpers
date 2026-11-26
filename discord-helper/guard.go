package main

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Env is everything that decides where the helper's traffic goes. ProductionEnv is Discord;
// tests build one that points every request at a local fake and refuses anything else, so no
// test can reach a real server.
type Env struct {
	// HTTP carries REST calls, the ticket exchange and CDN downloads.
	HTTP *http.Client
	// GatewayHTTP performs websocket handshakes (gateway and QR login). It must be HTTP/1.1.
	GatewayHTTP *http.Client
	// GatewayURL, when set, is the gateway to dial; otherwise the helper asks Discord.
	GatewayURL string
	// RemoteAuthURL, when set, replaces RemoteAuthGatewayURL.
	RemoteAuthURL string
	// LoadMainPage fetches discord.com/channels/@me before connecting, as Discord's web client
	// (and mautrix-discord) does, to learn the current build number and gateway.
	LoadMainPage bool
	// BackfillPause spaces the first login's history requests, so 100 channels are not fetched in
	// one burst.
	BackfillPause time.Duration
}

// ProductionEnv talks to Discord through the guard.
func ProductionEnv() Env {
	rest := http.DefaultTransport.(*http.Transport).Clone()
	ws := http.DefaultTransport.(*http.Transport).Clone()
	// coder/websocket hijacks the connection after the upgrade, which HTTP/2 cannot do.
	ws.ForceAttemptHTTP2 = false
	ws.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	return Env{
		HTTP:          &http.Client{Timeout: 2 * time.Minute, Transport: Guard{Next: rest}},
		GatewayHTTP:   &http.Client{Transport: Guard{Next: ws}},
		LoadMainPage:  true,
		BackfillPause: 300 * time.Millisecond,
	}
}

// Guard is the helper's rules as code rather than as a comment: every HTTP request the helper
// makes, REST, CDN and websocket handshake alike, goes through it, and it refuses
//
//   - any host that is not Discord's,
//   - a typing indicator (POST …/typing),
//   - a read acknowledgement (POST …/ack, …/read-states/…),
//   - a change to the person's settings or presence (…/users/@me/settings…), and
//   - Discord's client telemetry (/science, /metrics, /track).
//
// Nothing in the helper calls any of these; the guard is what makes a future change that does
// fail loudly instead of quietly telling people the person is typing or has read their message.
type Guard struct {
	Next http.RoundTripper
}

// allowedHosts are the only hosts the helper may reach.
var allowedHosts = []string{
	"discord.com", "discordapp.com", "cdn.discordapp.com", "media.discordapp.net",
	"remote-auth-gateway.discord.gg", "gateway.discord.gg",
}

func (g Guard) RoundTrip(r *http.Request) (*http.Response, error) {
	if reason := Forbidden(r.Method, r.URL.Hostname(), r.URL.Path); reason != "" {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, fmt.Errorf("bartleby-discord refused %s %s: %s", r.Method, r.URL.Path, reason)
	}
	return g.Next.RoundTrip(r)
}

// Forbidden names the rule a request breaks, or "" when it may go.
func Forbidden(method, host, path string) string {
	if !hostAllowed(host) {
		return "not a Discord host"
	}
	p := strings.ToLower(strings.TrimSuffix(path, "/"))
	switch {
	case strings.HasSuffix(p, "/typing"):
		return "typing indicators are never sent"
	case strings.HasSuffix(p, "/ack") || strings.Contains(p, "/read-states") || strings.HasSuffix(p, "/ack-bulk"):
		return "read acknowledgements are never sent"
	case strings.Contains(p, "/users/@me/settings") && method != http.MethodGet:
		return "the person's settings and presence are never changed"
	case strings.HasSuffix(p, "/science") || strings.HasSuffix(p, "/metrics") || strings.HasSuffix(p, "/track"):
		return "client telemetry is never sent"
	}
	return ""
}

func hostAllowed(host string) bool {
	host = strings.ToLower(host)
	for _, h := range allowedHosts {
		if host == h {
			return true
		}
	}
	// Discord hands out regional gateways (gateway-us-east1-b.discord.gg) in READY's
	// resume_gateway_url.
	return strings.HasSuffix(host, ".discord.gg") && strings.HasPrefix(host, "gateway")
}
