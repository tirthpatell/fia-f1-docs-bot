package summary

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseModels(t *testing.T) {
	models, err := parseModels("gemini-3.1-flash-lite-preview:thinking, gemini-3.1-flash-lite:minimal,gemini-2.5-flash-lite , gemini-3.5-flash:LOW,m:medium,m:high")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []struct {
		name  string
		level thinkingLevel
	}{
		{"gemini-3.1-flash-lite-preview", levelMedium}, // ":thinking" is the old spelling of medium
		{"gemini-3.1-flash-lite", levelMinimal},
		{"gemini-2.5-flash-lite", levelDefault},
		{"gemini-3.5-flash", levelLow},
		{"m", levelMedium},
		{"m", levelHigh},
	}
	if len(models) != len(want) {
		t.Fatalf("want %d models, got %d: %+v", len(want), len(models), models)
	}
	for i, w := range want {
		if models[i].name != w.name || models[i].level != w.level {
			t.Errorf("entry %d = {%q %q}, want {%q %q}", i, models[i].name, models[i].level, w.name, w.level)
		}
	}

	for _, bad := range []string{"", " , ", "model:bogus", ":low"} {
		if _, err := parseModels(bad); err == nil {
			t.Errorf("parseModels(%q) should error", bad)
		}
	}
}

func TestNewSetsTimingsPerLevel(t *testing.T) {
	// Creating the client makes no network call.
	s, err := New(Config{APIKey: "k", Models: "a:minimal,b,c:low,d:thinking,e:high"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var prevHedge, prevTimeout time.Duration
	for i, m := range s.models {
		if m.gen == nil {
			t.Fatalf("model %d has no generator", i)
		}
		if m.hedgeAfter <= 0 || m.timeout <= m.hedgeAfter {
			t.Errorf("model %s: hedge %v, timeout %v; want 0 < hedge < timeout", m.name, m.hedgeAfter, m.timeout)
		}
		// More thinking is slower, so it gets more time before the next
		// model is started and before it is abandoned.
		if m.hedgeAfter < prevHedge || m.timeout < prevTimeout {
			t.Errorf("model %s: timings %v/%v are shorter than a lower level's", m.name, m.hedgeAfter, m.timeout)
		}
		prevHedge, prevTimeout = m.hedgeAfter, m.timeout
	}
	if s.models[0].hedgeAfter != s.models[1].hedgeAfter {
		t.Error("a model left at its default should get the minimal timings")
	}

	if _, err := New(Config{APIKey: "k", Models: "a:bogus"}); err == nil {
		t.Error("New should reject a bad model list")
	}
}

// fakeModel answers after delay, or when its context ends, whichever is first.
type fakeModel struct {
	delay     time.Duration
	text      string
	err       error
	calls     atomic.Int32
	cancelled atomic.Int32
}

func (f *fakeModel) generate(ctx context.Context, _ []byte) (string, error) {
	f.calls.Add(1)
	select {
	case <-time.After(f.delay):
		return f.text, f.err
	case <-ctx.Done():
		f.cancelled.Add(1)
		return "", ctx.Err()
	}
}

func newTestSummarizer(hedgeAfter, timeout time.Duration, models ...*fakeModel) *Summarizer {
	s := &Summarizer{}
	for _, m := range models {
		s.models = append(s.models, modelEntry{name: "fake", gen: m, hedgeAfter: hedgeAfter, timeout: timeout})
	}
	return s
}

var pdf = []byte("%PDF-1.7 test")

func TestGenerateSummaryFastPrimary(t *testing.T) {
	primary := &fakeModel{delay: 5 * time.Millisecond, text: "  from primary \n"}
	fallback := &fakeModel{text: "from fallback"}
	s := newTestSummarizer(2*time.Second, 5*time.Second, primary, fallback)

	got, err := s.GenerateSummary(context.Background(), pdf, nil)
	if err != nil || got != "from primary" {
		t.Fatalf("got %q, %v; want the trimmed primary answer", got, err)
	}
	if n := fallback.calls.Load(); n != 0 {
		t.Errorf("fallback was called %d times; a fast primary must not start it", n)
	}
}

func TestGenerateSummaryFailsOverAtOnce(t *testing.T) {
	primary := &fakeModel{err: errors.New("boom")}
	fallback := &fakeModel{delay: 5 * time.Millisecond, text: "from fallback"}
	// A long hedge delay: only an immediate fail-over can finish quickly.
	s := newTestSummarizer(30*time.Second, 30*time.Second, primary, fallback)

	start := time.Now()
	got, err := s.GenerateSummary(context.Background(), pdf, nil)
	if err != nil || got != "from fallback" {
		t.Fatalf("got %q, %v", got, err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("fail-over took %v; it must not wait for the hedge delay", took)
	}
}

func TestGenerateSummaryHedgesSlowPrimary(t *testing.T) {
	primary := &fakeModel{delay: 30 * time.Second, text: "from primary"}
	fallback := &fakeModel{delay: 5 * time.Millisecond, text: "from fallback"}
	s := newTestSummarizer(50*time.Millisecond, 60*time.Second, primary, fallback)

	start := time.Now()
	got, err := s.GenerateSummary(context.Background(), pdf, nil)
	if err != nil || got != "from fallback" {
		t.Fatalf("got %q, %v", got, err)
	}
	if took := time.Since(start); took < 50*time.Millisecond || took > 5*time.Second {
		t.Errorf("took %v; want just over the 50ms hedge delay", took)
	}
	// The slow primary is cancelled once the fallback has answered.
	deadline := time.Now().Add(2 * time.Second)
	for primary.cancelled.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if primary.cancelled.Load() != 1 {
		t.Error("slow primary was not cancelled after the fallback won")
	}
}

func TestGenerateSummarySlowPrimaryStillWins(t *testing.T) {
	// The hedge fires, but the primary answers before the fallback does.
	primary := &fakeModel{delay: 150 * time.Millisecond, text: "from primary"}
	fallback := &fakeModel{delay: 30 * time.Second, text: "from fallback"}
	s := newTestSummarizer(30*time.Millisecond, 60*time.Second, primary, fallback)

	got, err := s.GenerateSummary(context.Background(), pdf, nil)
	if err != nil || got != "from primary" {
		t.Fatalf("got %q, %v", got, err)
	}
	if fallback.calls.Load() != 1 {
		t.Error("fallback should have been started by the hedge")
	}
}

func TestGenerateSummaryAttemptDeadline(t *testing.T) {
	// A model that hangs is abandoned at its deadline, and with a single
	// model that is the whole call.
	hung := &fakeModel{delay: 30 * time.Second}
	s := newTestSummarizer(time.Hour, 80*time.Millisecond, hung)

	start := time.Now()
	_, err := s.GenerateSummary(context.Background(), pdf, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want a deadline error", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v; the attempt deadline was not applied", took)
	}
}

func TestGenerateSummaryAllFail(t *testing.T) {
	a := &fakeModel{err: errors.New("first")}
	b := &fakeModel{text: "   "} // an empty answer counts as a failure
	s := newTestSummarizer(time.Hour, time.Second, a, b)

	_, err := s.GenerateSummary(context.Background(), pdf, nil)
	if err == nil || !strings.Contains(err.Error(), "all models failed") {
		t.Fatalf("err = %v", err)
	}
	if a.calls.Load() != 1 || b.calls.Load() != 1 {
		t.Errorf("calls = %d, %d; want each model tried once", a.calls.Load(), b.calls.Load())
	}
}

func TestGenerateSummaryCallerCancels(t *testing.T) {
	a := &fakeModel{delay: 30 * time.Second}
	b := &fakeModel{delay: 30 * time.Second}
	s := newTestSummarizer(time.Hour, time.Hour, a, b)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	start := time.Now()
	_, err := s.GenerateSummary(ctx, pdf, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want a cancellation error", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v to notice the cancellation", took)
	}
	if b.calls.Load() != 0 {
		t.Error("a cancelled call must not start the next model")
	}
}

func TestGenerateSummaryEmptyPDF(t *testing.T) {
	m := &fakeModel{text: "x"}
	s := newTestSummarizer(time.Hour, time.Hour, m)
	if _, err := s.GenerateSummary(context.Background(), nil, nil); err == nil {
		t.Fatal("empty PDF should error")
	}
	if m.calls.Load() != 0 {
		t.Error("no model should be called for an empty PDF")
	}
}

// Until the caller is waiting for the text, a backup model's answer is held
// back while the preferred model is still working, and the preferred answer
// is used if it arrives in time.
func TestGenerateSummaryPrefersPrimaryWhileNotNeeded(t *testing.T) {
	primary := &fakeModel{delay: 200 * time.Millisecond, text: "from primary"}
	fallback := &fakeModel{delay: 5 * time.Millisecond, text: "from fallback"}
	s := newTestSummarizer(20*time.Millisecond, 60*time.Second, primary, fallback)

	needed := make(chan struct{}) // never closed: the caller is busy elsewhere
	start := time.Now()
	got, err := s.GenerateSummary(context.Background(), pdf, needed)
	if err != nil || got != "from primary" {
		t.Fatalf("got %q, %v; want the primary's answer", got, err)
	}
	if took := time.Since(start); took < 200*time.Millisecond {
		t.Errorf("returned after %v, before the primary could have answered", took)
	}
	if fallback.calls.Load() != 1 {
		t.Error("the hedge should still have started the fallback")
	}
}

// Once the caller is waiting, a held backup answer is handed over at once.
func TestGenerateSummaryUsesFallbackOnceNeeded(t *testing.T) {
	primary := &fakeModel{delay: 30 * time.Second, text: "from primary"}
	fallback := &fakeModel{delay: 5 * time.Millisecond, text: "from fallback"}
	s := newTestSummarizer(20*time.Millisecond, 60*time.Second, primary, fallback)

	needed := make(chan struct{})
	time.AfterFunc(150*time.Millisecond, func() { close(needed) })
	start := time.Now()
	got, err := s.GenerateSummary(context.Background(), pdf, needed)
	if err != nil || got != "from fallback" {
		t.Fatalf("got %q, %v; want the held fallback answer", got, err)
	}
	if took := time.Since(start); took < 150*time.Millisecond || took > 5*time.Second {
		t.Errorf("took %v; want it to return when the caller started waiting (150ms)", took)
	}
}

// A held backup answer is used as soon as the preferred model fails.
func TestGenerateSummaryUsesFallbackWhenPrimaryFails(t *testing.T) {
	primary := &fakeModel{delay: 100 * time.Millisecond, err: errors.New("boom")}
	fallback := &fakeModel{delay: 5 * time.Millisecond, text: "from fallback"}
	third := &fakeModel{text: "from third"}
	s := newTestSummarizer(20*time.Millisecond, 60*time.Second, primary, fallback, third)

	start := time.Now()
	got, err := s.GenerateSummary(context.Background(), pdf, make(chan struct{}))
	if err != nil || got != "from fallback" {
		t.Fatalf("got %q, %v", got, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v; the held answer should be used when the primary fails", took)
	}
	if third.calls.Load() != 0 {
		t.Error("no further model should start once an answer is in hand")
	}
}

// If the caller is already waiting, the first answer wins even while the
// preferred model is still working.
func TestGenerateSummaryFirstAnswerWinsWhenNeeded(t *testing.T) {
	primary := &fakeModel{delay: 30 * time.Second, text: "from primary"}
	fallback := &fakeModel{delay: 5 * time.Millisecond, text: "from fallback"}
	s := newTestSummarizer(20*time.Millisecond, 60*time.Second, primary, fallback)

	needed := make(chan struct{})
	close(needed)
	start := time.Now()
	got, err := s.GenerateSummary(context.Background(), pdf, needed)
	if err != nil || got != "from fallback" {
		t.Fatalf("got %q, %v", got, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v", took)
	}
}

// With three models: the first is slow, so the second is started alongside
// it. When the first then fails, the second has only just started and must
// get its own time before a third call is made.
func TestGenerateSummaryEarlierFailureDoesNotSkipAhead(t *testing.T) {
	first := &fakeModel{delay: 80 * time.Millisecond, err: errors.New("boom")}
	second := &fakeModel{delay: 250 * time.Millisecond, text: "from second"}
	third := &fakeModel{text: "from third"}
	s := &Summarizer{models: []modelEntry{
		{name: "first", gen: first, hedgeAfter: 20 * time.Millisecond, timeout: time.Minute},
		{name: "second", gen: second, hedgeAfter: time.Hour, timeout: time.Minute},
		{name: "third", gen: third, hedgeAfter: time.Hour, timeout: time.Minute},
	}}

	got, err := s.GenerateSummary(context.Background(), pdf, nil)
	if err != nil || got != "from second" {
		t.Fatalf("got %q, %v; want the second model's answer", got, err)
	}
	if third.calls.Load() != 0 {
		t.Error("the third model was called although the second had only just started")
	}
}

// ... but when the newest attempt is the one that fails, the next model
// starts at once even though an earlier one is still working.
func TestGenerateSummaryNewestFailureStartsNext(t *testing.T) {
	first := &fakeModel{delay: 30 * time.Second, text: "from first"}
	second := &fakeModel{delay: 20 * time.Millisecond, err: errors.New("boom")}
	third := &fakeModel{delay: 5 * time.Millisecond, text: "from third"}
	s := &Summarizer{models: []modelEntry{
		{name: "first", gen: first, hedgeAfter: 20 * time.Millisecond, timeout: time.Minute},
		{name: "second", gen: second, hedgeAfter: time.Hour, timeout: time.Minute},
		{name: "third", gen: third, hedgeAfter: time.Hour, timeout: time.Minute},
	}}

	start := time.Now()
	got, err := s.GenerateSummary(context.Background(), pdf, nil)
	if err != nil || got != "from third" {
		t.Fatalf("got %q, %v; want the third model's answer", got, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v; the third model should have started as soon as the second failed", took)
	}
}
