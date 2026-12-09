package twittermeow

import (
	"context"
	"encoding/base64"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/cookies"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
)

// Bartleby: all requests, including socket handoff requests, use an in-memory transport.
func limitedTestClient(t *testing.T, h http.Header) (*Client, *atomic.Int32) {
	t.Helper()
	c := NewClient(cookies.NewCookies(nil), nil, zerolog.Nop())
	var calls atomic.Int32
	c.SetLoginHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		code := http.StatusOK
		if calls.Add(1) == 1 {
			code = http.StatusTooManyRequests
		}
		return &http.Response{StatusCode: code, Header: h, Body: http.NoBody}, nil
	}))
	return c, &calls
}

func TestBartlebyRateLimit(t *testing.T) {
	for _, name := range []string{"seconds", "date", "reset", "both", "fallback"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := make(http.Header)
				delay := 10 * time.Second
				switch name {
				case "seconds":
					h.Set("Retry-After", "10")
				case "date":
					h.Set("Retry-After", time.Now().Add(delay).UTC().Format(http.TimeFormat))
				case "both":
					h.Set("Retry-After", "3")
					fallthrough
				case "reset":
					h.Set("X-Rate-Limit-Reset", strconv.FormatInt(time.Now().Add(delay).Unix(), 10))
				default:
					delay = 15 * time.Minute
				}
				c, calls := limitedTestClient(t, h)
				request := func() error {
					_, _, err := c.MakeRequestFull(t.Context(), MakeRequestParams{Method: "GET", URL: "https://example.invalid"})
					return err
				}
				if request() == nil {
					t.Fatal("expected 429")
				}
				done := make(chan error, 1)
				go func() { done <- request() }()
				time.Sleep(delay - time.Millisecond)
				synctest.Wait()
				if calls.Load() != 1 {
					t.Fatalf("%d requests before reset", calls.Load())
				}
				time.Sleep(time.Millisecond)
				if err := <-done; err != nil || calls.Load() != 2 {
					t.Fatalf("after reset: calls=%d err=%v", calls.Load(), err)
				}
			})
		})
	}
}

func TestBartlebyHandoffKeepsSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, calls := limitedTestClient(t, http.Header{"Retry-After": {"3"}})
		c.SetXChatConnectHandler(func(ctx context.Context) error {
			_, _, err := c.MakeRequestFull(ctx, MakeRequestParams{Method: "GET", URL: "https://example.invalid"})
			return err
		})
		attempts := 0
		c.xchat.tokenProvider = func(context.Context, bool) (string, error) { return "fake", nil }
		c.xchat.connectionRunner = func(ctx context.Context, _ string, _ zerolog.Logger, ready func(context.Context) error) (bool, error) {
			attempts++
			if err := ready(ctx); err != nil {
				return false, err
			}
			<-ctx.Done()
			return false, ctx.Err()
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := c.StartXChatWebsocket(ctx); err != nil {
			t.Fatal(err)
		}
		if attempts != 1 || calls.Load() != 2 {
			t.Fatalf("socket attempts=%d catch-up calls=%d", attempts, calls.Load())
		}
	})
}

func TestBartlebyGapRepairStopsForRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, calls := limitedTestClient(t, http.Header{"Retry-After": {"2"}})
		run := c.NewGapRepairRun()
		ctx, ok := run.Context(t.Context())
		if !ok {
			t.Fatal("first repair skipped")
		}
		request := func(ctx context.Context) error {
			_, _, err := c.MakeRequestFull(ctx, MakeRequestParams{Method: "GET", URL: "https://example.invalid"})
			return err
		}
		if request(ctx) == nil {
			t.Fatal("expected 429")
		}
		time.Sleep(3 * time.Second)
		if _, ok := run.Context(t.Context()); ok {
			t.Error("later repair allowed in same run")
		}
		if request(ctx) == nil || calls.Load() != 1 {
			t.Error("in-flight repair issued another request")
		}
		if _, ok := c.NewGapRepairRun().Context(t.Context()); !ok {
			t.Fatal("next run still disabled")
		}
	})
}

// Bartleby: old, equal, and malformed events must not trigger historical repairs.
func TestBartlebyInboxActivity(t *testing.T) {
	sequence := "100"
	data, err := payload.Encode(&payload.MessageEvent{SequenceId: &sequence})
	if err != nil {
		t.Fatal(err)
	}
	item := response.XChatInboxItem{LatestMessageEvents: []string{"invalid!"}}
	if InboxItemNewerThan(&item, "99") {
		t.Fatal("malformed event triggered repair")
	}
	item.LatestReadEventsPerParticipant = []response.XChatParticipantReadEvent{{LatestMarkConversationReadEvent: base64.StdEncoding.EncodeToString(data)}}
	if !InboxItemNewerThan(&item, "99") || InboxItemNewerThan(&item, "100") || InboxItemNewerThan(&item, "101") {
		t.Fatal("repair eligibility does not match numeric checkpoint")
	}
}
