package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// The QR login against a fake remote-auth gateway that checks the cryptography for real: the
// nonce is encrypted to the key the client sent, the proof must be its SHA-256, and the token
// comes back encrypted to the same key through the ticket exchange.
func TestRemoteAuthHandshake(t *testing.T) {
	f := newFakeDiscord(t)
	f.raToken, f.raFinger = "mfa.the-token", "fp-abc123"
	f.raUser = fakeUser{ID: "111", Username: "alex"}
	env := f.env()
	var qr string
	var scanned RemoteAuthUser
	ra := &RemoteAuth{
		HTTP: env.GatewayHTTP, API: env.HTTP,
		OnQR:      func(url string) { qr = url },
		OnScanned: func(u RemoteAuthUser) { scanned = u },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := ra.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ok := <-f.raProofOK; !ok {
		t.Fatal("the fake gateway rejected the nonce proof")
	}
	if qr != "https://discord.com/ra/fp-abc123" {
		t.Errorf("qr = %q", qr)
	}
	if scanned.ID != "111" || scanned.Username != "alex" || scanned.Avatar != "avatarhash" {
		t.Errorf("scanned = %+v", scanned)
	}
	if res.Token != "mfa.the-token" || res.User.ID != "111" {
		t.Errorf("result = %+v", res)
	}
	if got := f.requestsMatching("POST", "/api/v9/users/@me/remote-auth/login"); len(got) != 1 ||
		!strings.Contains(got[0].Body, "ticket-fp-abc123") {
		t.Errorf("ticket exchange = %+v", got)
	}
}

func TestRemoteAuthCancelledOnThePhone(t *testing.T) {
	f := newFakeDiscord(t)
	f.raFinger, f.raCancel = "fp", true
	f.raUser = fakeUser{ID: "111", Username: "alex"}
	env := f.env()
	ra := &RemoteAuth{HTTP: env.GatewayHTTP, API: env.HTTP}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := ra.Run(ctx); !errors.Is(err, errRemoteAuthCancelled) {
		t.Fatalf("err = %v, want cancelled", err)
	}
}

func TestParseRemoteAuthUser(t *testing.T) {
	u, err := parseRemoteAuthUser("1:0:hash:name:with:colons")
	if err != nil || u.Username != "name:with:colons" {
		t.Fatalf("u = %+v err = %v", u, err)
	}
	if _, err := parseRemoteAuthUser("nope"); err == nil {
		t.Fatal("parsed garbage")
	}
}
