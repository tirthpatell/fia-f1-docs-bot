package scraper

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const seasonPath = "/documents/championships/fia-formula-one-world-championship-14/season/season-2026-2072"

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fakeFIA is an httptest server whose handler can be swapped per test and
// which records every request it gets.
type fakeFIA struct {
	*httptest.Server
	mu       sync.Mutex
	requests []*http.Request
	handle   func(w http.ResponseWriter, r *http.Request, n int) // n = 1-based request number for this path
	perPath  map[string]int
}

func newFake(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, n int)) *fakeFIA {
	t.Helper()
	f := &fakeFIA{handle: handle, perPath: map[string]int{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeFIA) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Clone(context.Background()))
	f.perPath[r.URL.Path]++
	n := f.perPath[r.URL.Path]
	f.mu.Unlock()
	f.handle(w, r, n)
}

func (f *fakeFIA) reqs() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.requests...)
}

// standardHandler serves the season page fixture and the ajax fixture.
func standardHandler(t *testing.T) func(w http.ResponseWriter, r *http.Request, n int) {
	page := readFixture(t, "season_page.html")
	ajax := readFixture(t, "ajax_event.json")
	return func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Path {
		case seasonPath:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(page)
		case "/decision-document-list/ajax/60318":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write(ajax)
		default:
			http.NotFound(w, r)
		}
	}
}

func newTestScraper(baseURL string) *Scraper {
	s := New(baseURL)
	s.retryDelay = 10 * time.Millisecond
	s.listTimeout = 2 * time.Second
	s.pdfTimeout = 2 * time.Second
	return s
}

func utc(y int, mo time.Month, d, h, mi int) time.Time {
	return time.Date(y, mo, d, h, mi, 0, 0, time.UTC)
}

func TestFetchLatestDocumentsParsesActiveEvent(t *testing.T) {
	f := newFake(t, standardHandler(t))
	origin := f.URL

	all := []Document{
		{"DOC 66 -Summons - FIA - Right of Review (Document 62)", origin + "/system/files/documents/doc_66_-_2026_abu_dhabi_grand_prix_-_summons_-_fia_-_right_of_review_document_62.pdf", utc(2026, 12, 9, 10, 45)},
		{"DOC 65 - Summons - Car 1 - Right of Review (Document 62)", origin + "/system/files/documents/doc_65_-_2026_abu_dhabi_grand_prix_-_summons_-_car_1_-_right_of_review_document_62.pdf", utc(2026, 12, 9, 10, 30)},
		{"Doc 64 - Championship Points", origin + "/system/files/decision-document/2026_abu_dhabi_grand_prix_-_championship_points.pdf", utc(2026, 12, 6, 18, 55)},
		{"Doc 63 - Final Race Classification", origin + "/system/files/decision-document/2026_abu_dhabi_grand_prix_-_final_race_classification.pdf", utc(2026, 12, 6, 18, 47)},
	}

	tests := []struct {
		name  string
		limit int
		want  int
	}{
		{"limit above count", 50, 6},
		{"limit cuts", 3, 3},
		{"zero means all", 0, 6},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScraper(f.URL + seasonPath)
			docs, err := s.FetchLatestDocuments(context.Background(), tt.limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(docs) != tt.want {
				t.Fatalf("got %d docs, want %d", len(docs), tt.want)
			}
			for i := 1; i < len(docs); i++ {
				if docs[i].Published.After(docs[i-1].Published) {
					t.Errorf("not newest first at %d: %v after %v", i, docs[i].Published, docs[i-1].Published)
				}
			}
			for i := range min(len(docs), len(all)) {
				if *docs[i] != all[i] {
					t.Errorf("doc %d:\n got %+v\nwant %+v", i, *docs[i], all[i])
				}
				if docs[i].Published.Location() != time.UTC {
					t.Errorf("doc %d not in UTC: %v", i, docs[i].Published.Location())
				}
			}
		})
	}

	// Request shape: cache-busting query, browser headers, no no-cache headers.
	r := f.reqs()[0]
	if r.URL.Query().Get("_cb") == "" {
		t.Errorf("season request has no _cb query: %s", r.URL)
	}
	if ua := r.Header.Get("User-Agent"); !strings.Contains(ua, "Chrome/") {
		t.Errorf("User-Agent = %q", ua)
	}
	if got := r.Header.Get("Accept-Language"); got != "en-US,en;q=0.9" {
		t.Errorf("Accept-Language = %q", got)
	}
	for _, h := range []string{"Cache-Control", "Pragma", "Expires", "X-Requested-With"} {
		if v := r.Header.Get(h); v != "" {
			t.Errorf("unexpected header %s: %q", h, v)
		}
	}
}

func TestCacheBusterAppendsToExistingQuery(t *testing.T) {
	tests := []struct{ in, prefix string }{
		{"https://x.test/p", "https://x.test/p?_cb="},
		{"https://x.test/p?season=2026", "https://x.test/p?season=2026&_cb="},
		{"https://x.test/p?", "https://x.test/p?_cb="},
		{"https://x.test/p?a=1&", "https://x.test/p?a=1&_cb="},
	}
	for _, tt := range tests {
		if got := withCacheBuster(tt.in); !strings.HasPrefix(got, tt.prefix) || len(got) <= len(tt.prefix) {
			t.Errorf("withCacheBuster(%q) = %q, want prefix %q", tt.in, got, tt.prefix)
		}
	}

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		_, _ = w.Write(readFixture(t, "season_page.html"))
	})
	s := newTestScraper(f.URL + "/page?season=2026")
	if _, err := s.FetchLatestDocuments(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	q := f.reqs()[0].URL.Query()
	if q.Get("season") != "2026" || q.Get("_cb") == "" {
		t.Errorf("query = %v", q)
	}
}

func TestLightFetchUsesRememberedEvent(t *testing.T) {
	f := newFake(t, standardHandler(t))
	s := newTestScraper(f.URL + seasonPath)
	ctx := context.Background()

	if s.HasActiveEvent() {
		t.Error("no event should be known before the first full fetch")
	}
	full, err := s.FetchLatestDocuments(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !s.HasActiveEvent() {
		t.Error("the full fetch should have remembered the active event")
	}
	light, err := s.FetchActiveEventDocuments(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(light) != 6 || !reflect.DeepEqual(full, light) {
		t.Fatalf("light fetch differs from full fetch:\nfull  %v\nlight %v", full, light)
	}
	lightLimited, err := s.FetchActiveEventDocuments(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(full[:2], lightLimited) {
		t.Errorf("limited light fetch = %v", lightLimited)
	}

	reqs := f.reqs()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3", len(reqs))
	}
	r := reqs[1]
	if r.URL.Path != "/decision-document-list/ajax/60318" {
		t.Errorf("light path = %s", r.URL.Path)
	}
	if r.URL.Query().Get("_cb") == "" {
		t.Errorf("light request has no _cb query")
	}
	if r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
		t.Errorf("X-Requested-With = %q", r.Header.Get("X-Requested-With"))
	}
	if got := r.Header.Get("Accept"); got != "application/json, text/javascript, */*; q=0.01" {
		t.Errorf("Accept = %q", got)
	}
	if r.Header.Get("Accept-Language") != "en-US,en;q=0.9" || !strings.Contains(r.Header.Get("User-Agent"), "Chrome/") {
		t.Errorf("light request headers = %v", r.Header)
	}
}

func TestLightFetchWithoutUsableAnswer(t *testing.T) {
	const otherInsert = `[{"command":"settings","settings":{},"merge":true},` +
		`{"command":"insert","method":"replaceWith","selector":".document-type-wrapper.data-id-1","data":"<ul><li class=\"document-row\"><a href=\"/x.pdf\"><div class=\"title\">X</div></a></li></ul>","settings":null}]`
	const emptyList = `[{"command":"insert","method":"replaceWith","selector":".document-type-wrapper.data-id-60318","data":"<ul class=\"document-type-wrapper data-id-60318 loaded\"></ul>","settings":null}]`

	tests := []struct {
		name string
		body string
	}{
		{"only settings command", `[{"command":"settings","settings":{"basePath":"/"},"merge":true}]`},
		{"insert for another selector", otherInsert},
		{"insert with no rows", emptyList},
		{"html challenge page", `<!DOCTYPE html><html><head><title>Just a moment...</title></head></html>`},
		{"empty array", `[]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page := readFixture(t, "season_page.html")
			f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ int) {
				if r.URL.Path == seasonPath {
					_, _ = w.Write(page)
					return
				}
				_, _ = w.Write([]byte(tt.body))
			})
			s := newTestScraper(f.URL + seasonPath)
			ctx := context.Background()

			if _, err := s.FetchLatestDocuments(ctx, 10); err != nil {
				t.Fatal(err)
			}
			docs, err := s.FetchActiveEventDocuments(ctx, 10)
			if !errors.Is(err, ErrNoActiveEvent) || docs != nil {
				t.Fatalf("got %v, %v; want ErrNoActiveEvent", docs, err)
			}
			// The id is forgotten: the next call fails without a request.
			before := len(f.reqs())
			if _, err := s.FetchActiveEventDocuments(ctx, 10); !errors.Is(err, ErrNoActiveEvent) {
				t.Fatalf("second call err = %v", err)
			}
			if after := len(f.reqs()); after != before {
				t.Errorf("second call made %d requests", after-before)
			}
			// A full fetch brings it back.
			if _, err := s.FetchLatestDocuments(ctx, 10); err != nil {
				t.Fatal(err)
			}
			if s.activeEventID != "60318" {
				t.Errorf("activeEventID = %q after full fetch", s.activeEventID)
			}
		})
	}
}

func TestLightFetchBeforeFullFetch(t *testing.T) {
	f := newFake(t, standardHandler(t))
	s := newTestScraper(f.URL + seasonPath)
	docs, err := s.FetchActiveEventDocuments(context.Background(), 10)
	if !errors.Is(err, ErrNoActiveEvent) || docs != nil {
		t.Fatalf("got %v, %v", docs, err)
	}
	if n := len(f.reqs()); n != 0 {
		t.Errorf("made %d requests", n)
	}
}

// A hand-made page: active event is not the first one, rows out of order,
// one summer (CEST) date, one row with a broken date.
const smallPage = `<html><body><div class="decision-document-list">
<ul class="event-wrapper"><li>
  <a href="/decision-document-list/nojs/70002" class="event-title data-id-70002  use-ajax">Later GP</a>
  <ul class="document-type-wrapper  data-id-70002"></ul>
</li></ul>
<ul class="event-wrapper"><li>
  <div class="event-title active">Summer Grand Prix</div>
  <ul class="document-type-wrapper open data-id-70001"><li><ul class="document-row-wrapper non-categorised">
    <li class="document-row key-1"><a href="/system/files/decision-document/a.pdf" download target="_blank">
      <div class="title">  Doc 1 - Early  </div>
      <div class="published">Published on <span class="date-display-single">14.06.26 09:00</span> CEST</div></a></li>
    <li class="document-row key-3"><a href="https://cdn.example.test/c.pdf"><div class="title">Doc 3 - Late</div>
      <div class="published"><span class="date-display-single">15.06.26 14:00</span></div></a></li>
    <li class="document-row key-2"><a href="/system/files/decision-document/b.pdf"><div class="title">Doc 2 - Middle</div>
      <div class="published"><span class="date-display-single">14.06.26 18:30</span></div></a></li>
    <li class="document-row key-4"><div class="title">Doc 4 - No link</div></li>
  </ul></li></ul>
</li></ul>
</div></body></html>`

const emptyActivePage = `<html><body><div class="decision-document-list">
<ul class="event-wrapper"><li>
  <div class="event-title active">Quiet Grand Prix</div>
  <ul class="document-type-wrapper open data-id-70003"></ul>
</li></ul></div></body></html>`

func TestFetchLatestDocumentsSmallPages(t *testing.T) {
	tests := []struct {
		name     string
		page     string
		wantDocs func(origin string) []*Document
		wantID   string
	}{
		{
			name: "sorted, CEST converted, absolute links kept, row without link skipped",
			page: smallPage,
			wantDocs: func(origin string) []*Document {
				return []*Document{
					{"Doc 3 - Late", "https://cdn.example.test/c.pdf", utc(2026, 6, 15, 12, 0)},
					{"Doc 2 - Middle", origin + "/system/files/decision-document/b.pdf", utc(2026, 6, 14, 16, 30)},
					{"Doc 1 - Early", origin + "/system/files/decision-document/a.pdf", utc(2026, 6, 14, 7, 0)},
				}
			},
			wantID: "70001",
		},
		{
			name:     "active event without documents",
			page:     emptyActivePage,
			wantDocs: func(string) []*Document { return nil },
			wantID:   "",
		},
		{
			name:     "no active event",
			page:     `<html><body><ul class="event-wrapper"><li><a class="event-title data-id-1">X</a></li></ul></body></html>`,
			wantDocs: func(string) []*Document { return nil },
			wantID:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ int) {
				_, _ = w.Write([]byte(tt.page))
			})
			s := newTestScraper(f.URL + "/season")
			s.activeEventID = "stale"
			docs, err := s.FetchLatestDocuments(context.Background(), 10)
			if err != nil {
				t.Fatal(err)
			}
			if want := tt.wantDocs(f.URL); !reflect.DeepEqual(docs, want) {
				t.Errorf("docs:\n got %v\nwant %v", docs, want)
			}
			if s.activeEventID != tt.wantID {
				t.Errorf("activeEventID = %q, want %q", s.activeEventID, tt.wantID)
			}
		})
	}
}

func TestListRetries(t *testing.T) {
	page := readFixture(t, "season_page.html")
	ok := func(w http.ResponseWriter) { _, _ = w.Write(page) }

	tests := []struct {
		name         string
		handler      func(w http.ResponseWriter, r *http.Request, n int)
		wantRequests int
		wantErr      bool
		check        func(t *testing.T, err error)
	}{
		{
			name: "5xx then success",
			handler: func(w http.ResponseWriter, r *http.Request, n int) {
				if n == 1 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				ok(w)
			},
			wantRequests: 2,
		},
		{
			name: "timeout then success",
			handler: func(w http.ResponseWriter, r *http.Request, n int) {
				if n == 1 {
					select {
					case <-r.Context().Done():
					case <-time.After(5 * time.Second):
					}
					return
				}
				ok(w)
			},
			wantRequests: 2,
		},
		{
			name: "two 5xx give up",
			handler: func(w http.ResponseWriter, r *http.Request, n int) {
				w.WriteHeader(http.StatusServiceUnavailable)
			},
			wantRequests: 2,
			wantErr:      true,
		},
		{
			name: "404 is not retried",
			handler: func(w http.ResponseWriter, r *http.Request, n int) {
				http.NotFound(w, r)
			},
			wantRequests: 1,
			wantErr:      true,
		},
		{
			name: "429 is not retried and carries Retry-After",
			handler: func(w http.ResponseWriter, r *http.Request, n int) {
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(http.StatusTooManyRequests)
			},
			wantRequests: 1,
			wantErr:      true,
			check: func(t *testing.T, err error) {
				var b *BlockedError
				if !errors.As(err, &b) || b.StatusCode != 429 || b.RetryAfter != 30*time.Second {
					t.Errorf("err = %#v, want BlockedError{429, 30s}", err)
				}
			},
		},
		{
			name: "403 without Retry-After",
			handler: func(w http.ResponseWriter, r *http.Request, n int) {
				w.WriteHeader(http.StatusForbidden)
			},
			wantRequests: 1,
			wantErr:      true,
			check: func(t *testing.T, err error) {
				var b *BlockedError
				if !errors.As(err, &b) || b.StatusCode != 403 || b.RetryAfter != 0 {
					t.Errorf("err = %#v, want BlockedError{403, 0}", err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t, tt.handler)
			s := newTestScraper(f.URL + seasonPath)
			s.listTimeout = 200 * time.Millisecond
			docs, err := s.FetchLatestDocuments(context.Background(), 10)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && len(docs) != 6 {
				t.Errorf("got %d docs", len(docs))
			}
			reqs := f.reqs()
			if len(reqs) != tt.wantRequests {
				t.Errorf("got %d requests, want %d", len(reqs), tt.wantRequests)
			}
			if len(reqs) == 2 && reqs[0].URL.Query().Get("_cb") == reqs[1].URL.Query().Get("_cb") {
				t.Errorf("retry reused the cache-busting value")
			}
			if tt.check != nil {
				tt.check(t, err)
			}
		})
	}
}

func TestLightFetchBlockedKeepsEvent(t *testing.T) {
	page := readFixture(t, "season_page.html")
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.URL.Path == seasonPath {
			_, _ = w.Write(page)
			return
		}
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	s := newTestScraper(f.URL + seasonPath)
	if _, err := s.FetchLatestDocuments(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	_, err := s.FetchActiveEventDocuments(context.Background(), 10)
	var b *BlockedError
	if !errors.As(err, &b) || b.RetryAfter != 7*time.Second || errors.Is(err, ErrNoActiveEvent) {
		t.Fatalf("err = %v", err)
	}
	if s.activeEventID != "60318" {
		t.Errorf("blocked light fetch forgot the event id")
	}
}

func TestContextCancellationStopsFetch(t *testing.T) {
	tests := []struct {
		name    string
		handler func(w http.ResponseWriter, r *http.Request, n int)
	}{
		{"during the request", func(w http.ResponseWriter, r *http.Request, n int) {
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		}},
		{"during the retry wait", func(w http.ResponseWriter, r *http.Request, n int) {
			w.WriteHeader(http.StatusInternalServerError)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t, tt.handler)
			s := newTestScraper(f.URL + seasonPath)
			s.listTimeout = 30 * time.Second
			s.retryDelay = 30 * time.Second
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(100*time.Millisecond, cancel)

			start := time.Now()
			_, err := s.FetchLatestDocuments(ctx, 10)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want context.Canceled", err)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Errorf("fetch took %v after cancel", d)
			}
			if n := len(f.reqs()); n != 1 {
				t.Errorf("got %d requests, want 1", n)
			}
		})
	}
}

// Runs over HTTP/2 + TLS like fia.com, so the Secure __cf_bm cookie is
// stored and sent back, and the HTTP/2 transport settings are exercised.
func TestCookieIsSentBack(t *testing.T) {
	page := readFixture(t, "season_page.html")
	ajax := readFixture(t, "ajax_event.json")
	pdf := fakePDF(4000)

	var mu sync.Mutex
	cookies := map[string]string{}
	var protos []int
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := r.Cookie("__cf_bm")
		val := ""
		if c != nil {
			val = c.Value
		}
		mu.Lock()
		cookies[r.URL.Path] = val
		protos = append(protos, r.ProtoMajor)
		mu.Unlock()
		switch r.URL.Path {
		case seasonPath:
			http.SetCookie(w, &http.Cookie{Name: "__cf_bm", Value: "bm-token-1", Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteNoneMode})
			_, _ = w.Write(page)
		case "/decision-document-list/ajax/60318":
			_, _ = w.Write(ajax)
		default:
			_, _ = w.Write(pdf)
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	s := newTestScraper(srv.URL + seasonPath)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	s.client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool}

	ctx := context.Background()
	docs, err := s.FetchLatestDocuments(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.FetchActiveEventDocuments(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DownloadDocument(ctx, *docs[0]); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if cookies[seasonPath] != "" {
		t.Errorf("first request already had a cookie")
	}
	if got := cookies["/decision-document-list/ajax/60318"]; got != "bm-token-1" {
		t.Errorf("light request cookie = %q", got)
	}
	if got := cookies[strings.TrimPrefix(docs[0].URL, srv.URL)]; got != "bm-token-1" {
		t.Errorf("PDF request cookie = %q", got)
	}
	for i, p := range protos {
		if p != 2 {
			t.Errorf("request %d used HTTP/%d", i, p)
		}
	}
}

func fakePDF(size int) []byte {
	b := bytes.Repeat([]byte("0"), size)
	copy(b, "%PDF-1.7\n")
	return b
}

func TestDownloadDocument(t *testing.T) {
	good := fakePDF(5000)
	tests := []struct {
		name        string
		title       string
		status      int
		body        []byte
		want        []byte
		wantRecall  bool
		wantErr     bool
		wantRequest bool
	}{
		{name: "valid pdf", title: "Doc 1 - Entry List", status: 200, body: good, want: good, wantRequest: true},
		{name: "too small", title: "Doc 2", status: 200, body: fakePDF(999), wantRecall: true, wantErr: true, wantRequest: true},
		{name: "not a pdf", title: "Doc 3", status: 200, body: bytes.Repeat([]byte("<html>"), 500), wantRecall: true, wantErr: true, wantRequest: true},
		{name: "recalled title", title: "Recalled - Doc 4 - Decision", status: 200, body: good, wantRecall: true, wantErr: true},
		{name: "recalled inside title", title: "Doc 5 - RECALLED - Decision", status: 200, body: good, wantRecall: true, wantErr: true},
		{name: "server error is not a recall", title: "Doc 6", status: 500, body: good, wantErr: true, wantRequest: true},
		{name: "not found is not a recall", title: "Doc 7", status: 404, body: nil, wantErr: true, wantRequest: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ int) {
				w.Header().Set("Content-Type", "application/pdf")
				w.WriteHeader(tt.status)
				_, _ = w.Write(tt.body)
			})
			s := newTestScraper(f.URL + seasonPath)
			doc := Document{Title: tt.title, URL: f.URL + "/system/files/decision-document/doc.pdf", Published: time.Now()}
			got, err := s.DownloadDocument(context.Background(), doc)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if errors.Is(err, ErrRecalled) != tt.wantRecall {
				t.Errorf("errors.Is(err, ErrRecalled) = %v, want %v (err %v)", !tt.wantRecall, tt.wantRecall, err)
			}
			if !bytes.Equal(got, tt.want) {
				t.Errorf("got %d bytes, want %d", len(got), len(tt.want))
			}
			reqs := f.reqs()
			if (len(reqs) > 0) != tt.wantRequest {
				t.Fatalf("made %d requests, wantRequest %v", len(reqs), tt.wantRequest)
			}
			for _, r := range reqs {
				if r.URL.RawQuery != "" {
					t.Errorf("PDF request has a query: %q", r.URL.RawQuery)
				}
				for _, h := range []string{"Cache-Control", "Pragma", "Expires"} {
					if v := r.Header.Get(h); v != "" {
						t.Errorf("PDF request has %s: %q", h, v)
					}
				}
				if !strings.Contains(r.Header.Get("User-Agent"), "Chrome/") {
					t.Errorf("PDF request User-Agent = %q", r.Header.Get("User-Agent"))
				}
			}
		})
	}
}

func TestDownloadDocumentTimeout(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	})
	s := newTestScraper(f.URL)
	s.pdfTimeout = 100 * time.Millisecond
	start := time.Now()
	_, err := s.DownloadDocument(context.Background(), Document{Title: "Doc", URL: f.URL + "/a.pdf"})
	if err == nil || errors.Is(err, ErrRecalled) {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
	if n := len(f.reqs()); n != 1 {
		t.Errorf("got %d requests, want 1 (no retry)", n)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		in   string
		want time.Duration
	}{
		{"", 0},
		{"30", 30 * time.Second},
		{" 5 ", 5 * time.Second},
		{"-3", 0},
		{"soon", 0},
		{now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0},
	}
	for _, tt := range tests {
		if got := parseRetryAfter(tt.in, now); got != tt.want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

// Run with -race: one polling goroutine plus concurrent downloads.
func TestConcurrentUse(t *testing.T) {
	pdf := fakePDF(2000)
	page := readFixture(t, "season_page.html")
	ajax := readFixture(t, "ajax_event.json")
	var polls atomic.Int32
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Path {
		case seasonPath:
			polls.Add(1)
			_, _ = w.Write(page)
		case "/decision-document-list/ajax/60318":
			_, _ = w.Write(ajax)
		default:
			_, _ = w.Write(pdf)
		}
	})
	s := newTestScraper(f.URL + seasonPath)
	ctx := context.Background()

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 20 {
			if _, err := s.FetchActiveEventDocuments(ctx, 5); errors.Is(err, ErrNoActiveEvent) {
				if _, err := s.FetchLatestDocuments(ctx, 5); err != nil {
					t.Error(err)
				}
			} else if err != nil {
				t.Error(err)
			}
		}
	})
	for range 4 {
		wg.Go(func() {
			for range 5 {
				if _, err := s.DownloadDocument(ctx, Document{Title: "Doc", URL: f.URL + "/d.pdf"}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if polls.Load() != 1 {
		t.Errorf("full page fetched %d times, want 1", polls.Load())
	}
}

// A document's link is part of the key that marks it as posted, so it must
// stay exactly what the bot has always produced: "https://www.fia.com" plus
// the link from the page, however FIA_URL is written.
func TestDocumentLinksKeepTheirForm(t *testing.T) {
	const href = "/system/files/decision-document/2026_abu_dhabi_grand_prix_-_final_race_classification.pdf"
	cases := []struct{ baseURL, want string }{
		{"https://www.fia.com/documents/championships/fia-formula-one-world-championship-14/season/season-2026-2072", "https://www.fia.com" + href},
		{"https://fia.com/documents/x", "https://www.fia.com" + href},
		{"http://WWW.FIA.COM/documents/x", "https://www.fia.com" + href},
		{"https://www.fia.com:443/documents/x", "https://www.fia.com" + href},
		// Anything else (tests, a mirror) keeps its own scheme and host
		{"http://127.0.0.1:8080/documents/x", "http://127.0.0.1:8080" + href},
	}
	for _, tc := range cases {
		got, err := New(tc.baseURL).resolve(href)
		if err != nil || got != tc.want {
			t.Errorf("base %q: link = %q, %v; want %q", tc.baseURL, got, err, tc.want)
		}
	}
}
