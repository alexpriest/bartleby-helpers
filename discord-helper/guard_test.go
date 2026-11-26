package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestGuardRefusesWhatTheHelperNeverSends(t *testing.T) {
	refused := []struct{ method, host, path string }{
		{"POST", "discord.com", "/api/v9/channels/500/typing"},
		{"POST", "discord.com", "/api/v9/channels/500/messages/9/ack"},
		{"POST", "discord.com", "/api/v9/read-states/ack-bulk"},
		{"PATCH", "discord.com", "/api/v9/users/@me/settings"},
		{"PATCH", "discord.com", "/api/v9/users/@me/settings-proto/1"},
		{"POST", "discord.com", "/api/v9/science"},
		{"POST", "discord.com", "/api/v9/metrics"},
		{"GET", "example.com", "/"},
		{"GET", "127.0.0.1", "/api/v9/users/@me"},
	}
	for _, r := range refused {
		if Forbidden(r.method, r.host, r.path) == "" {
			t.Errorf("%s %s%s was allowed", r.method, r.host, r.path)
		}
	}
	allowed := []struct{ method, host, path string }{
		{"GET", "discord.com", "/api/v9/users/@me"},
		{"POST", "discord.com", "/api/v9/channels/500/messages"},
		{"PUT", "discord.com", "/api/v9/channels/500/messages/9/reactions/👍/@me"},
		{"GET", "cdn.discordapp.com", "/attachments/500/1/a.png"},
		{"GET", "gateway-us-east1-b.discord.gg", "/"},
		{"GET", "remote-auth-gateway.discord.gg", "/"},
	}
	for _, r := range allowed {
		if reason := Forbidden(r.method, r.host, r.path); reason != "" {
			t.Errorf("%s %s%s was refused: %s", r.method, r.host, r.path, reason)
		}
	}
}

// The guard sits in front of the real transport: a refused request never reaches it.
func TestGuardStopsTheRequestBeforeTheNetwork(t *testing.T) {
	reached := false
	client := &http.Client{Transport: Guard{Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
		reached = true
		return nil, errors.New("unreachable")
	})}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", "https://discord.com/api/v9/channels/1/typing", nil)
	_, err := client.Do(req)
	if err == nil || !strings.Contains(err.Error(), "typing") || reached {
		t.Fatalf("err = %v, reached = %v", err, reached)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
