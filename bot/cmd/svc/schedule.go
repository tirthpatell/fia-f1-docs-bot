package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"bot/pkg/scraper"
)

// pollSchedule decides when to check fia.com for documents and which request
// to use. It is used from the polling goroutine only.
//
// The full documents page is read every `full` interval. While an event is
// producing documents (a new one was seen within activeWindow) the bot checks
// every `active` interval instead, using the small per-event endpoint for the
// checks in between full-page reads. That cuts the average wait to notice a
// document from half the full interval to half the active one, at a fraction
// of the cost of reading the full page that often.
type pollSchedule struct {
	full   time.Duration // SCRAPE_INTERVAL
	active time.Duration // SCRAPE_INTERVAL_ACTIVE; 0 turns faster checks off

	lastFull     time.Time     // start of the last full-page read, whether or not it worked
	lastNewDoc   time.Time     // when a new document was last seen
	blockedPause time.Duration // current pause after a 403/429; 0 if none
	blockedUntil time.Time
	// eventEndpointDown is set when the small per-event endpoint stops giving
	// a usable answer and cleared when it works again. See listDocuments.
	eventEndpointDown bool
}

func newPollSchedule(full, active time.Duration) *pollSchedule {
	return &pollSchedule{full: full, active: active}
}

// isActive reports whether the faster checks are on.
func (p *pollSchedule) isActive(now time.Time) bool {
	return p.active > 0 && p.active < p.full &&
		!p.lastNewDoc.IsZero() && now.Sub(p.lastNewDoc) < activeWindow
}

// interval is the time between checks right now.
func (p *pollSchedule) interval(now time.Time) time.Duration {
	if p.isActive(now) {
		return p.active
	}
	return p.full
}

// wantFullPage reports whether the check starting now should read the full
// page rather than the per-event endpoint.
func (p *pollSchedule) wantFullPage(now time.Time) bool {
	if !p.isActive(now) || p.lastFull.IsZero() {
		return true
	}
	// Half an active interval of slack, so timer jitter cannot push a
	// full-page read that is due to the following check.
	return now.Sub(p.lastFull) >= p.full-p.active/2
}

// fullPageTried records a full-page read that is starting now. Failed reads
// count too: otherwise a page that keeps failing would be requested on every
// fast check.
func (p *pollSchedule) fullPageTried(now time.Time) { p.lastFull = now }

func (p *pollSchedule) sawNewDocument(now time.Time) { p.lastNewDoc = now }

// seed sets the time of the last new document from the newest listed
// document's publish time, if nothing has been seen yet. Without it a restart
// in the middle of a race weekend would drop back to the slow rate.
func (p *pollSchedule) seed(newestPublished, now time.Time) {
	if !p.lastNewDoc.IsZero() || newestPublished.IsZero() {
		return
	}
	if newestPublished.After(now) {
		newestPublished = now
	}
	p.lastNewDoc = newestPublished
}

// blocked records a 403/429 and returns how long to stop checking: the
// server's Retry-After if it is longer (up to maxRetryAfter), otherwise a
// pause that doubles on every refusal in a row.
func (p *pollSchedule) blocked(retryAfter time.Duration, now time.Time) time.Duration {
	pause := min(max(p.blockedPause*2, minBlockedPause), maxBlockedPause)
	p.blockedPause = pause
	pause = max(pause, min(retryAfter, maxRetryAfter))
	p.blockedUntil = now.Add(pause)
	return pause
}

// unblocked resets the pause after a request that worked.
func (p *pollSchedule) unblocked() { p.blockedPause = 0 }

// nextCheck is when the check after the one that started at `started` should
// begin: one interval later, or once a block pause is over.
func (p *pollSchedule) nextCheck(started, now time.Time) time.Time {
	next := started.Add(p.interval(now))
	if next.Before(p.blockedUntil) {
		next = p.blockedUntil
	}
	return next
}

// documentLister is the part of the scraper the polling loop uses.
type documentLister interface {
	HasActiveEvent() bool
	FetchActiveEventDocuments(ctx context.Context, limit int) ([]*scraper.Document, error)
	FetchLatestDocuments(ctx context.Context, limit int) ([]*scraper.Document, error)
}

// Where a check's document list came from.
const (
	sourceNone  = ""      // the check was skipped
	sourceEvent = "event" // the small per-event endpoint
	sourcePage  = "page"  // the full documents page
)

// listDocuments makes the request the check starting at now calls for.
//
// While an event is producing documents, most checks use the small per-event
// endpoint; the full page is still read every SCRAPE_INTERVAL because only it
// shows a change of event. The full page is never read more often than that,
// with one exception: the first time the small endpoint stops giving a usable
// answer (the scraper then drops the event), the full page is read once to
// find the event again. A fast check with nothing to ask is skipped
// (sourceNone): that is the case while there is no event to ask about (none
// is active, or the active one has no documents yet), and while the small
// endpoint keeps failing after that one extra full-page read.
func listDocuments(ctx context.Context, sc documentLister, sched *pollSchedule, limit int, now time.Time) ([]*scraper.Document, string, error) {
	if !sched.wantFullPage(now) {
		if !sc.HasActiveEvent() {
			return nil, sourceNone, nil
		}
		docs, err := sc.FetchActiveEventDocuments(ctx, limit)
		if !errors.Is(err, scraper.ErrNoActiveEvent) {
			if err == nil {
				sched.eventEndpointDown = false
			}
			return docs, sourceEvent, err
		}
		if sched.eventEndpointDown {
			return nil, sourceNone, nil
		}
		sched.eventEndpointDown = true
	}
	// Timed from the attempt, not from success: a full page that keeps
	// failing is retried every SCRAPE_INTERVAL, not on every fast check.
	sched.fullPageTried(now)
	docs, err := sc.FetchLatestDocuments(ctx, limit)
	return docs, sourcePage, err
}

const (
	firstRetryDelay = 30 * time.Second
	// A failed document is retried only while the listing still shows it, so
	// the cap stays at the five minutes between checks the bot ran with before.
	maxRetryDelay = 5 * time.Minute
)

// retryTracker spaces out attempts on documents whose processing failed:
// 30 s, 1 min, 2 min ... up to 5 min apart. Safe for concurrent use.
type retryTracker struct {
	mu      sync.Mutex
	entries map[string]retryEntry
}

type retryEntry struct {
	failures int
	next     time.Time
}

func newRetryTracker() *retryTracker {
	return &retryTracker{entries: make(map[string]retryEntry)}
}

// due reports whether the document may be attempted now.
func (r *retryTracker) due(key string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[key]
	return !ok || !now.Before(e.next)
}

// failures is how many attempts on the document have failed so far.
func (r *retryTracker) failures(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.entries[key].failures
}

// failed records a failed attempt and schedules the next one.
func (r *retryTracker) failed(key string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.entries[key]
	e.failures++
	delay := maxRetryDelay
	if shift := e.failures - 1; shift < 8 { // 30 s << 8 is already past the cap
		delay = min(firstRetryDelay<<shift, maxRetryDelay)
	}
	e.next = now.Add(delay)
	r.entries[key] = e
}

// clear forgets a document after it was handled.
func (r *retryTracker) clear(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, key)
}
