package twittermeow

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Bartleby: HTTP, socket upgrades and every repair for one login share a reset time.
var ErrHTTPRateLimited = errors.New("HTTP 429 from X")

type xRateLimit struct {
	sync.Mutex
	until      time.Time
	generation uint64
}

type limitedTransport struct {
	limit *xRateLimit
	next  http.RoundTripper
}

func (tr limitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := tr.limit.wait(req.Context()); err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	resp, err := tr.next.RoundTrip(req)
	if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		until := rateReset(resp.Header, time.Now())
		tr.limit.Lock()
		tr.limit.generation++
		if until.After(tr.limit.until) {
			tr.limit.until = until
		}
		tr.limit.Unlock()
	}
	return resp, err
}

func rateReset(h http.Header, now time.Time) time.Time {
	var until time.Time
	if epoch, err := strconv.ParseInt(h.Get("X-Rate-Limit-Reset"), 10, 64); err == nil {
		until = time.Unix(epoch, 0)
	}
	retry := h.Get("Retry-After")
	var after time.Time
	if seconds, err := strconv.ParseUint(retry, 10, 32); err == nil {
		after = now.Add(time.Duration(seconds) * time.Second)
	} else if date, err := http.ParseTime(retry); err == nil {
		after = date
	}
	if after.After(until) {
		until = after
	}
	if until.IsZero() {
		return now.Add(15 * time.Minute)
	}
	return until
}

func (limit *xRateLimit) wait(ctx context.Context) error {
	for {
		limit.Lock()
		delay := time.Until(limit.until)
		generation := limit.generation
		limit.Unlock()
		if run, ok := ctx.Value(repairRunKey{}).(GapRepairRun); ok && (run.stopped || generation != run.generation) {
			return ErrHTTPRateLimited
		}
		if delay <= 0 {
			return ctx.Err()
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Bartleby: retain the first 429 across every page and retry in the same repair run.
type repairRunKey struct{}
type GapRepairRun struct {
	limit      *xRateLimit
	generation uint64
	stopped    bool
}

func (c *Client) NewGapRepairRun() GapRepairRun {
	c.rateLimit.Lock()
	defer c.rateLimit.Unlock()
	return GapRepairRun{&c.rateLimit, c.rateLimit.generation, time.Now().Before(c.rateLimit.until)}
}
func (run GapRepairRun) Context(ctx context.Context) (context.Context, bool) {
	run.limit.Lock()
	defer run.limit.Unlock()
	if run.stopped || run.generation != run.limit.generation {
		return ctx, false
	}
	return context.WithValue(ctx, repairRunKey{}, run), true
}
