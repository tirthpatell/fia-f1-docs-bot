package main

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"bot/pkg/logger"
	"bot/pkg/scraper"
	"bot/pkg/storage"
)

// fakeStore is a database that is unreachable for its first downChecks
// connection checks and rejects its first failWrites writes.
type fakeStore struct {
	mu         sync.Mutex
	downChecks int
	failWrites int
	checks     int
	recorded   []storage.ProcessedDocument
}

func (s *fakeStore) CheckConnection(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.checks++
	if s.checks <= s.downChecks {
		return errors.New("connection refused")
	}
	return nil
}

func (s *fakeStore) AddProcessedDocument(_ context.Context, doc storage.ProcessedDocument) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failWrites > 0 {
		s.failWrites--
		return errors.New("write failed")
	}
	s.recorded = append(s.recorded, doc)
	return nil
}

func (s *fakeStore) FilterProcessed(context.Context, []*scraper.Document) (map[string]bool, error) {
	return nil, nil
}

func (s *fakeStore) Close() error { return nil }

// quietLog gives the package the logger that main normally sets up.
func quietLog(t *testing.T) {
	t.Helper()
	if log == nil {
		log = logger.New(logger.Config{Level: logger.LevelError, OutputWriter: io.Discard})
	}
}

func TestRecordDBWait(t *testing.T) {
	want := []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 32 * time.Second, time.Minute, time.Minute,
	}
	var beforeGraceEnds time.Duration
	for i, w := range want {
		if got := recordDBWait(i + 1); got != w {
			t.Errorf("wait after %d failed checks = %v, want %v", i+1, got, w)
		}
		if i < 4 {
			beforeGraceEnds += w
		}
	}
	if got := recordDBWait(500); got != time.Minute {
		t.Errorf("wait after many failed checks = %v, want the cap of a minute", got)
	}
	// A shutdown leaves shutdownGrace to record a posted document. The
	// database must be checked again several times within it.
	if beforeGraceEnds >= shutdownGrace {
		t.Errorf("the first four waits add up to %v, want less than shutdownGrace (%v)", beforeGraceEnds, shutdownGrace)
	}
}

func TestWaitForDB(t *testing.T) {
	quietLog(t)
	short := func(int) time.Duration { return time.Millisecond }

	// Reachable again after three failed checks
	store := &fakeStore{downChecks: 3}
	var asked []int
	ok := waitForDB(context.Background(), store, func(failures int) time.Duration {
		asked = append(asked, failures)
		return time.Millisecond
	})
	if !ok || store.checks != 4 {
		t.Errorf("waitForDB = %v after %d checks, want true after 4", ok, store.checks)
	}
	if len(asked) != 3 || asked[0] != 1 || asked[2] != 3 {
		t.Errorf("waits asked for failures %v, want [1 2 3]", asked)
	}

	// Reachable at once: no waiting
	store = &fakeStore{}
	if !waitForDB(context.Background(), store, func(int) time.Duration { return time.Hour }) {
		t.Error("waitForDB = false for a reachable database")
	}

	// Gives up when the context ends
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	store = &fakeStore{downChecks: 1 << 30}
	if waitForDB(ctx, store, short) {
		t.Error("waitForDB = true for a database that never came back")
	}
}

func TestRecordProcessed(t *testing.T) {
	quietLog(t)
	doc := &scraper.Document{Title: "Doc 1", URL: "https://www.fia.com/doc1.pdf"}

	// The database is down for one check, which costs recordDBWait(1): one
	// second, where the main loop's wait would take a minute.
	store := &fakeStore{downChecks: 1}
	ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	start := time.Now()
	if !recordProcessed(ctx, store, doc) {
		t.Fatal("recordProcessed = false, want the document recorded once the database is back")
	}
	if took := time.Since(start); took < recordDBWait(1) {
		t.Errorf("recorded after %v, want the wait of %v first", took, recordDBWait(1))
	}
	if len(store.recorded) != 1 || store.recorded[0].Title != "Doc 1" {
		t.Errorf("recorded = %+v, want Doc 1", store.recorded)
	}

	// Not recorded when the context ends first
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	store = &fakeStore{downChecks: 1 << 30}
	if recordProcessed(ctx, store, doc) {
		t.Error("recordProcessed = true with the database down")
	}
}

func TestFinishContext(t *testing.T) {
	type key struct{}
	parent, cancelParent := context.WithCancel(context.WithValue(context.Background(), key{}, "v"))
	defer cancelParent()

	ctx, cancel := finishContext(parent, 150*time.Millisecond)
	defer cancel()
	if ctx.Value(key{}) != "v" {
		t.Error("the context should keep its parent's values")
	}

	// A shutdown (parent cancelled) does not stop the work at once ...
	cancelParent()
	select {
	case <-ctx.Done():
		t.Fatal("cancelled together with its parent")
	case <-time.After(30 * time.Millisecond):
	}
	// ... but it does once the grace period is over
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("still running long after the grace period")
	}

	// The returned function ends it straight away
	ctx, cancel = finishContext(context.Background(), time.Hour)
	cancel()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not end the context")
	}
}
