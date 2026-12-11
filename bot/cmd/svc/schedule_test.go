package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"bot/pkg/scraper"
)

var t0 = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func TestPollScheduleIdle(t *testing.T) {
	p := newPollSchedule(30*time.Second, 10*time.Second)
	if p.isActive(t0) {
		t.Fatal("a fresh schedule must not be active")
	}
	if got := p.interval(t0); got != 30*time.Second {
		t.Errorf("idle interval = %v, want 30s", got)
	}
	if !p.wantFullPage(t0) {
		t.Error("idle checks must read the full page")
	}
	p.fullPageTried(t0)
	if !p.wantFullPage(t0.Add(30 * time.Second)) {
		t.Error("idle checks must always read the full page")
	}
}

func TestPollScheduleActive(t *testing.T) {
	p := newPollSchedule(30*time.Second, 10*time.Second)
	p.fullPageTried(t0)
	p.sawNewDocument(t0)

	if got := p.interval(t0); got != 10*time.Second {
		t.Fatalf("active interval = %v, want 10s", got)
	}
	// Checks every 10 s: light, light, full, light, light, full ...
	var pattern []bool
	for i := 1; i <= 6; i++ {
		now := t0.Add(time.Duration(i) * 10 * time.Second)
		full := p.wantFullPage(now)
		if full {
			p.fullPageTried(now)
		}
		pattern = append(pattern, full)
	}
	want := []bool{false, false, true, false, false, true}
	for i := range want {
		if pattern[i] != want[i] {
			t.Fatalf("full-page pattern = %v, want %v", pattern, want)
		}
	}

	// A check that starts a little early still counts as the full-page one
	p.fullPageTried(t0)
	if !p.wantFullPage(t0.Add(26 * time.Second)) {
		t.Error("a full-page read due within half an active interval should run now")
	}

	// The faster checks stop a day after the last new document
	if p.isActive(t0.Add(activeWindow + time.Second)) {
		t.Error("still active after the active window")
	}
	if !p.isActive(t0.Add(activeWindow - time.Second)) {
		t.Error("should stay active until the window ends")
	}
}

func TestPollScheduleActiveOff(t *testing.T) {
	for _, active := range []time.Duration{0, 30 * time.Second, time.Minute} {
		p := newPollSchedule(30*time.Second, active)
		p.sawNewDocument(t0)
		if p.isActive(t0) {
			t.Errorf("active=%v: must not be active (off, or not faster than the full interval)", active)
		}
	}
}

func TestPollScheduleSeed(t *testing.T) {
	p := newPollSchedule(300*time.Second, 10*time.Second)
	p.seed(time.Time{}, t0)
	if p.isActive(t0) {
		t.Error("a zero publish time must not turn the faster checks on")
	}
	// Newest document published two hours ago: an event is in progress
	p.seed(t0.Add(-2*time.Hour), t0)
	if !p.isActive(t0) {
		t.Error("a recent document at startup should turn the faster checks on")
	}
	// A later seed never overrides what was seen
	p.seed(t0.Add(-100*time.Hour), t0)
	if !p.isActive(t0) {
		t.Error("seed must not replace an existing time")
	}

	old := newPollSchedule(300*time.Second, 10*time.Second)
	old.seed(t0.Add(-3*24*time.Hour), t0)
	if old.isActive(t0) {
		t.Error("an old newest document must leave the bot at the slow rate")
	}

	// A publish time in the future (clock or parsing trouble) is capped
	future := newPollSchedule(300*time.Second, 10*time.Second)
	future.seed(t0.Add(48*time.Hour), t0)
	if future.isActive(t0.Add(activeWindow + time.Second)) {
		t.Error("a future publish time must not extend the active window")
	}
}

func TestPollScheduleBlocked(t *testing.T) {
	p := newPollSchedule(30*time.Second, 10*time.Second)
	if got := p.blocked(0, t0); got != minBlockedPause {
		t.Errorf("first pause = %v, want %v", got, minBlockedPause)
	}
	if got := p.nextCheck(t0, t0); !got.Equal(t0.Add(minBlockedPause)) {
		t.Errorf("next check = %v, want the end of the pause", got)
	}
	if got := p.blocked(0, t0); got != 2*minBlockedPause {
		t.Errorf("second pause = %v, want it doubled", got)
	}
	for range 10 {
		p.blocked(0, t0)
	}
	if got := p.blocked(0, t0); got != maxBlockedPause {
		t.Errorf("pause = %v, want it capped at %v", got, maxBlockedPause)
	}
	// The server's Retry-After wins when it is longer
	if got := p.blocked(45*time.Minute, t0); got != 45*time.Minute {
		t.Errorf("pause = %v, want the 45m Retry-After", got)
	}
	// ... but only up to a limit, so a bad header cannot stop the bot for days
	if got := p.blocked(72*time.Hour, t0); got != maxRetryAfter {
		t.Errorf("pause = %v, want it capped at %v", got, maxRetryAfter)
	}
	// After a request that works the pause starts over
	p.unblocked()
	if got := p.blocked(0, t0); got != minBlockedPause {
		t.Errorf("pause after recovery = %v, want %v", got, minBlockedPause)
	}
}

func TestPollScheduleNextCheckFixedRate(t *testing.T) {
	p := newPollSchedule(30*time.Second, 10*time.Second)
	// A fetch that took 4 s: the next check is still 30 s after the start
	if got := p.nextCheck(t0, t0.Add(4*time.Second)); !got.Equal(t0.Add(30 * time.Second)) {
		t.Errorf("next check = %v, want 30s after the start", got)
	}
}

func TestRetryTracker(t *testing.T) {
	r := newRetryTracker()
	if !r.due("doc", t0) {
		t.Fatal("an unknown document is due")
	}

	now := t0
	wantDelays := []time.Duration{
		30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
		10 * time.Minute, 10 * time.Minute,
	}
	for i, want := range wantDelays {
		r.failed("doc", now)
		if r.due("doc", now.Add(want-time.Second)) {
			t.Fatalf("failure %d: due before %v", i+1, want)
		}
		if !r.due("doc", now.Add(want)) {
			t.Fatalf("failure %d: not due after %v", i+1, want)
		}
		now = now.Add(want)
	}
	// Many more failures must not overflow the delay
	for range 100 {
		r.failed("doc", now)
	}
	if r.due("doc", now.Add(maxRetryDelay-time.Second)) || !r.due("doc", now.Add(maxRetryDelay)) {
		t.Error("delay after many failures should be the cap")
	}

	if !r.due("other", now) {
		t.Error("one document's failures must not hold back another")
	}
	if r.failures("doc") == 0 || r.failures("other") != 0 {
		t.Errorf("failures = %d and %d, want some and none", r.failures("doc"), r.failures("other"))
	}
	r.clear("doc")
	if !r.due("doc", now) || r.failures("doc") != 0 {
		t.Error("a cleared document is due and has no failures")
	}
}

// fakeLister stands in for the scraper. Like the real one, it only has an
// event to ask about after a full-page read that found documents, and loses
// it when the small endpoint stops giving a usable answer.
type fakeLister struct {
	pageErr       error // full-page reads fail with this
	pageHasEvent  bool  // a full-page read that works finds an event with documents
	eventErr      error // small-endpoint reads fail with this ...
	eventFailures int   // ... this many times (0 = always)

	hasEvent bool
	calls    []string
}

func (f *fakeLister) HasActiveEvent() bool { return f.hasEvent }

func (f *fakeLister) FetchActiveEventDocuments(context.Context, int) ([]*scraper.Document, error) {
	f.calls = append(f.calls, sourceEvent)
	if !f.hasEvent {
		return nil, scraper.ErrNoActiveEvent
	}
	if f.eventErr != nil {
		if f.eventFailures == 1 {
			defer func() { f.eventErr = nil }()
		}
		f.eventFailures--
		if errors.Is(f.eventErr, scraper.ErrNoActiveEvent) {
			f.hasEvent = false
		}
		return nil, f.eventErr
	}
	return []*scraper.Document{{Title: "doc"}}, nil
}

func (f *fakeLister) FetchLatestDocuments(context.Context, int) ([]*scraper.Document, error) {
	f.calls = append(f.calls, sourcePage)
	if f.pageErr != nil {
		return nil, f.pageErr
	}
	f.hasEvent = f.pageHasEvent
	if !f.pageHasEvent {
		return nil, nil
	}
	return []*scraper.Document{{Title: "doc"}}, nil
}

// runChecks runs n fast checks 10 s apart, starting 10 s after t0, and
// returns where each one got its list from.
func runChecks(t *testing.T, f *fakeLister, p *pollSchedule, n int) []string {
	t.Helper()
	var sources []string
	for i := 1; i <= n; i++ {
		now := t0.Add(time.Duration(i) * 10 * time.Second)
		_, source, _ := listDocuments(context.Background(), f, p, 15, now)
		if source == sourceNone {
			source = "skip"
		}
		sources = append(sources, source)
	}
	return sources
}

func TestListDocuments(t *testing.T) {
	// Every case is in the fast mode (a new document at t0), with a full
	// page due every 60 s and fast checks every 10 s.
	cases := []struct {
		name   string
		lister fakeLister
		want   string
	}{
		{
			name:   "event known: small endpoint between full-page reads",
			lister: fakeLister{hasEvent: true, pageHasEvent: true},
			want:   "[event event event event event page event event]",
		},
		{
			// A full page that keeps failing must not be requested on every
			// fast check; the small endpoint keeps the checks going.
			name:   "full page failing",
			lister: fakeLister{hasEvent: true, pageErr: errors.New("timeout")},
			want:   "[event event event event event page event event]",
		},
		{
			// No event to ask about (none active, or no documents yet): the
			// fast checks are skipped, the full page keeps its own schedule.
			name:   "no event",
			lister: fakeLister{},
			want:   "[skip skip skip skip skip page skip skip]",
		},
		{
			// The small endpoint gives one unusable answer: one full-page
			// read finds the event again and the fast checks carry on.
			name: "small endpoint fails once",
			lister: fakeLister{hasEvent: true, pageHasEvent: true, eventFailures: 1,
				eventErr: fmt.Errorf("%w: no document rows", scraper.ErrNoActiveEvent)},
			want: "[page event event event event event page event]",
		},
		{
			// The small endpoint stays unusable although the full page keeps
			// finding the event: after the one extra full-page read the bot
			// must not read the full page on every fast check. It asks the
			// small endpoint once after each scheduled full-page read.
			name: "small endpoint stays unusable",
			lister: fakeLister{hasEvent: true, pageHasEvent: true,
				eventErr: fmt.Errorf("%w: no document rows", scraper.ErrNoActiveEvent)},
			want: "[page skip skip skip skip skip page skip]",
		},
		{
			// The small endpoint loses the event and the full page has none
			// either (the event changed and has no documents yet).
			name: "small endpoint loses the event, full page has none",
			lister: fakeLister{hasEvent: true,
				eventErr: fmt.Errorf("%w: no document rows", scraper.ErrNoActiveEvent)},
			want: "[page skip skip skip skip skip page skip]",
		},
		{
			// Other small-endpoint failures do not fall back to the full page
			name:   "small endpoint failing",
			lister: fakeLister{hasEvent: true, pageHasEvent: true, eventErr: errors.New("timeout")},
			want:   "[event event event event event page event event]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPollSchedule(60*time.Second, 10*time.Second)
			p.fullPageTried(t0)
			p.sawNewDocument(t0)
			got := fmt.Sprint(runChecks(t, &tc.lister, p, 8))
			if got != tc.want {
				t.Errorf("checks = %v, want %v", got, tc.want)
			}
		})
	}
}

// When the bot is not in the fast mode every check reads the full page, even
// if it fails.
func TestListDocumentsIdle(t *testing.T) {
	p := newPollSchedule(60*time.Second, 10*time.Second)
	f := &fakeLister{pageErr: errors.New("timeout")}
	for i := range 3 {
		now := t0.Add(time.Duration(i) * 60 * time.Second)
		if _, source, err := listDocuments(context.Background(), f, p, 15, now); source != sourcePage || err == nil {
			t.Fatalf("check %d: source %q, err %v; want a failed full-page read", i, source, err)
		}
	}
}
