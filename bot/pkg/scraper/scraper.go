// Package scraper reads the FIA Formula 1 decision documents page and
// downloads the PDFs it links to.
//
// It talks to fia.com with one long-lived HTTP client (keep-alive
// connections, HTTP/2 pings, a cookie jar for Cloudflare's __cf_bm cookie)
// and has two ways to list documents: the full season page, which says which
// event is active, and the much smaller per-event ajax endpoint, which only
// works once the active event's id is known.
package scraper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"bot/pkg/logger"

	"github.com/PuerkitoBio/goquery"
)

// Package logger
var log = logger.Package("scraper")

// ErrRecalled is wrapped by DownloadDocument when the title marks the
// document as recalled or the downloaded body is not a valid PDF.
var ErrRecalled = errors.New("document has been recalled")

// ErrNoActiveEvent is returned by FetchActiveEventDocuments when it cannot
// use the light endpoint; the caller should fall back to FetchLatestDocuments.
var ErrNoActiveEvent = errors.New("active event not known")

// BlockedError is returned (use errors.As) by the list fetches when fia.com
// answers 403 or 429. RetryAfter is 0 when the response has no usable
// Retry-After header.
type BlockedError struct {
	StatusCode int
	RetryAfter time.Duration
}

func (e *BlockedError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("request blocked: HTTP %d (retry after %s)", e.StatusCode, e.RetryAfter)
	}
	return fmt.Sprintf("request blocked: HTTP %d", e.StatusCode)
}

type Document struct {
	Title     string
	URL       string
	Published time.Time
}

const (
	// One current desktop Chrome string for the whole process.
	userAgent      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36"
	acceptLanguage = "en-US,en;q=0.9"
	acceptHTML     = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"
	acceptAjax     = "application/json, text/javascript, */*; q=0.01"

	maxListBytes = 4 << 20  // the season page is ~120 KB
	maxPDFBytes  = 64 << 20 // largest document we accept
	minPDFBytes  = 1000     // smaller than this is not a real F1 document

	// fia.com usually answers in under a second; the limits leave room for
	// a slow site on a busy race weekend.
	defaultListTimeout = 10 * time.Second
	defaultPDFTimeout  = 30 * time.Second
	defaultRetryDelay  = 1 * time.Second

	// fiaOrigin is what every document link on fia.com starts with. A
	// document's link is part of the key that marks it as posted, so links
	// are always built from this, whatever form FIA_URL is written in.
	fiaOrigin = "https://www.fia.com"
)

var dataIDPattern = regexp.MustCompile(`(?:^|\s)data-id-(\d+)(?:\s|$)`)

type Scraper struct {
	baseURL string
	origin  *url.URL // scheme + host of baseURL; nil when baseURL is unusable
	// linkOrigin is put in front of root-relative document links: fiaOrigin
	// for fia.com, otherwise the same as origin (tests, mirrors).
	linkOrigin string
	client     *http.Client

	// Overridable in tests.
	listTimeout time.Duration
	pdfTimeout  time.Duration
	retryDelay  time.Duration

	mu sync.Mutex
	// activeEventID is the event the light endpoint is asked about. Set by
	// FetchLatestDocuments when the active event has documents, cleared when
	// the light endpoint stops giving a usable answer.
	activeEventID string
	// lastSeenEvent is only used to log event changes once.
	lastSeenEvent string
}

// New returns a scraper for the season page at baseURL. The light endpoint is
// resolved against baseURL's scheme and host; so are document links, except
// that links on fia.com always start with fiaOrigin. The scraper owns one
// HTTP client for its lifetime, so create it once.
func New(baseURL string) *Scraper {
	s := &Scraper{
		baseURL:     baseURL,
		listTimeout: defaultListTimeout,
		pdfTimeout:  defaultPDFTimeout,
		retryDelay:  defaultRetryDelay,
	}
	if u, err := url.Parse(baseURL); err == nil && u.Scheme != "" && u.Host != "" {
		s.origin = &url.URL{Scheme: u.Scheme, Host: u.Host}
		s.linkOrigin = s.origin.String()
		if host := strings.ToLower(u.Hostname()); host == "fia.com" || host == "www.fia.com" {
			s.linkOrigin = fiaOrigin
		}
	} else {
		log.Error("Invalid base URL, fetches will fail", "url", baseURL, "error", err)
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 8
	transport.IdleConnTimeout = 5 * time.Minute
	// Ping idle HTTP/2 connections so a silently dead one is dropped instead
	// of hanging the next poll.
	transport.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: 15 * time.Second,
		PingTimeout:     5 * time.Second,
	}
	jar, _ := cookiejar.New(nil) // never fails with nil options
	s.client = &http.Client{Transport: transport, Jar: jar}
	return s
}

// parisTZ is the timezone FIA publish dates are expressed in. Loaded once;
// falls back to UTC if the tz database is unavailable.
var parisTZ = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		log.Error("Failed to load Europe/Paris timezone, falling back to UTC", "error", err)
		return time.UTC
	}
	return loc
}()

// FetchLatestDocuments loads the full season page and returns the active
// event's documents, newest first, at most limit (limit <= 0 means all). It
// remembers the active event's id for FetchActiveEventDocuments. Returns
// nil, nil when the active event has no documents.
func (s *Scraper) FetchLatestDocuments(ctx context.Context, limit int) ([]*Document, error) {
	ctxLog := log.WithRequestContext(ctx).WithContext("method", "FetchLatestDocuments")

	if s.origin == nil {
		return nil, fmt.Errorf("invalid base URL %q", s.baseURL)
	}

	body, err := s.fetchList(ctx, ctxLog, func() string { return withCacheBuster(s.baseURL) }, false)
	if err != nil {
		return nil, err
	}

	page, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		ctxLog.Error("Error parsing season page", "error", err)
		return nil, fmt.Errorf("error parsing season page: %w", err)
	}

	title := page.Find("ul.event-wrapper .event-title.active").First()
	if title.Length() == 0 {
		s.noteActiveEvent(ctxLog, "", "", false)
		ctxLog.Debug("No active Grand Prix on the season page")
		return nil, nil
	}
	event := title.Closest("li")
	name := strings.TrimSpace(title.Text())
	id := ""
	if class, ok := event.Find("ul.document-type-wrapper").First().Attr("class"); ok {
		if m := dataIDPattern.FindStringSubmatch(class); m != nil {
			id = m[1]
		}
	}
	ctxLog.Debug("Found active Grand Prix", "gp", name, "eventId", id)

	documents := s.parseRows(ctxLog, event.Find("li.document-row"))
	s.noteActiveEvent(ctxLog, id, name, len(documents) > 0)
	if id == "" {
		ctxLog.Warn("Active Grand Prix has no event id; light endpoint unavailable", "gp", name)
	}

	if len(documents) == 0 {
		ctxLog.Debug("No documents found for current Grand Prix")
		return nil, nil
	}
	documents = sortAndLimit(documents, limit)
	ctxLog.Debug("Documents fetched successfully", "count", len(documents))
	return documents, nil
}

// FetchActiveEventDocuments asks the light per-event endpoint for the
// remembered active event. Same result shape as FetchLatestDocuments. Returns
// an error wrapping ErrNoActiveEvent (and forgets the id) when no id is known
// or the response has no usable document list; the caller should then call
// FetchLatestDocuments. Note the light endpoint cannot notice that a new
// event became active; only FetchLatestDocuments can.
func (s *Scraper) FetchActiveEventDocuments(ctx context.Context, limit int) ([]*Document, error) {
	ctxLog := log.WithRequestContext(ctx).WithContext("method", "FetchActiveEventDocuments")

	s.mu.Lock()
	id := s.activeEventID
	s.mu.Unlock()
	if id == "" || s.origin == nil {
		return nil, ErrNoActiveEvent
	}
	ctxLog = ctxLog.WithContext("eventId", id)

	endpoint := s.origin.String() + "/decision-document-list/ajax/" + url.PathEscape(id)
	body, err := s.fetchList(ctx, ctxLog, func() string { return withCacheBuster(endpoint) }, true)
	if err != nil {
		return nil, err
	}

	var commands []struct {
		Command  string          `json:"command"`
		Selector string          `json:"selector"`
		Data     json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &commands); err != nil {
		s.forgetActiveEvent(id)
		ctxLog.Warn("Light endpoint did not return ajax commands", "error", err, "bytes", len(body))
		return nil, fmt.Errorf("%w: light endpoint response is not JSON: %v", ErrNoActiveEvent, err)
	}

	wantSelector := ".document-type-wrapper.data-id-" + id
	var fragment string
	found := false
	for _, c := range commands {
		if c.Command == "insert" && c.Selector == wantSelector {
			found = json.Unmarshal(c.Data, &fragment) == nil
			break
		}
	}
	if !found {
		s.forgetActiveEvent(id)
		ctxLog.Warn("Light endpoint response has no document list insert")
		return nil, fmt.Errorf("%w: no insert command for %s", ErrNoActiveEvent, wantSelector)
	}

	frag, err := goquery.NewDocumentFromReader(strings.NewReader(fragment))
	if err != nil {
		s.forgetActiveEvent(id)
		return nil, fmt.Errorf("%w: error parsing light endpoint fragment: %v", ErrNoActiveEvent, err)
	}
	documents := s.parseRows(ctxLog, frag.Find("li.document-row"))
	if len(documents) == 0 {
		s.forgetActiveEvent(id)
		ctxLog.Debug("Light endpoint returned no document rows")
		return nil, fmt.Errorf("%w: no document rows for event %s", ErrNoActiveEvent, id)
	}

	documents = sortAndLimit(documents, limit)
	ctxLog.Debug("Documents fetched successfully", "count", len(documents))
	return documents, nil
}

// HasActiveEvent reports whether FetchActiveEventDocuments has an event to ask
// about. When it does not, only FetchLatestDocuments can find one.
func (s *Scraper) HasActiveEvent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeEventID != "" && s.origin != nil
}

// noteActiveEvent records what the full page said. The id is only remembered
// for the light endpoint when the event has documents: while it is empty the
// light endpoint would just send the caller back to the full page.
func (s *Scraper) noteActiveEvent(ctxLog *logger.Logger, id, name string, hasDocuments bool) {
	key := id + "\x00" + name
	s.mu.Lock()
	changed := key != s.lastSeenEvent
	s.lastSeenEvent = key
	if hasDocuments {
		s.activeEventID = id
	} else {
		s.activeEventID = ""
	}
	s.mu.Unlock()

	if changed {
		if name == "" && id == "" {
			ctxLog.Info("No active Grand Prix")
		} else {
			ctxLog.Info("Active Grand Prix changed", "gp", name, "eventId", id)
		}
	}
}

// forgetActiveEvent clears the remembered id if it is still id, so a newer
// value set by a concurrent full fetch is not lost.
func (s *Scraper) forgetActiveEvent(id string) {
	s.mu.Lock()
	if s.activeEventID == id {
		s.activeEventID = ""
	}
	s.mu.Unlock()
}

// parseRows turns li.document-row elements into documents.
func (s *Scraper) parseRows(ctxLog *logger.Logger, rows *goquery.Selection) []*Document {
	var documents []*Document
	rows.Each(func(_ int, row *goquery.Selection) {
		title := strings.TrimSpace(row.Find(".title").Text())
		href, ok := row.Find("a[href]").First().Attr("href")
		href = strings.TrimSpace(href)
		if !ok || href == "" {
			ctxLog.Warn("Document row has no link, skipping", "title", title)
			return
		}
		fullURL, err := s.resolve(href)
		if err != nil {
			ctxLog.Warn("Document row has an invalid link, skipping", "title", title, "href", href, "error", err)
			return
		}
		publishedStr := strings.TrimSpace(row.Find(".published .date-display-single").Text())

		// Parse the time assuming it's in the Paris timezone
		published, err := time.ParseInLocation("02.01.06 15:04", publishedStr, parisTZ)
		if err != nil {
			ctxLog.Error("Error parsing date", "date", publishedStr, "error", err)
			published, _ = time.Parse("02.01.06 15:04", publishedStr) // Fallback to UTC if parsing fails
		}
		publishedUTC := published.UTC()

		documents = append(documents, &Document{Title: title, URL: fullURL, Published: publishedUTC})
		ctxLog.Debug("Found document", "title", title, "publishedUTC", publishedUTC)
	})
	return documents
}

// resolve makes href absolute. Root-relative links (all fia.com uses) are
// joined as text so the URL stays byte-identical to what the bot produced
// before (it is used as the dedupe key).
func (s *Scraper) resolve(href string) (string, error) {
	if strings.HasPrefix(href, "/") && !strings.HasPrefix(href, "//") {
		return s.linkOrigin + href, nil
	}
	ref, err := url.Parse(href)
	if err != nil {
		return "", err
	}
	return s.origin.ResolveReference(ref).String(), nil
}

func sortAndLimit(docs []*Document, limit int) []*Document {
	sort.SliceStable(docs, func(i, j int) bool {
		return docs[i].Published.After(docs[j].Published)
	})
	if limit > 0 && len(docs) > limit {
		docs = docs[:limit]
	}
	return docs
}

// withCacheBuster appends _cb=<unix nanoseconds>; Cloudflare serves the list
// pages up to ~3 minutes stale without it.
func withCacheBuster(raw string) string {
	sep := "?"
	if strings.Contains(raw, "?") {
		sep = "&"
		if strings.HasSuffix(raw, "?") || strings.HasSuffix(raw, "&") {
			sep = ""
		}
	}
	return raw + sep + "_cb=" + strconv.FormatInt(time.Now().UnixNano(), 10)
}

// fetchList GETs a list URL (a fresh one per attempt from makeURL). Each
// attempt has its own deadline; a timeout, network error or 5xx is retried
// once after retryDelay. 403/429 return *BlockedError at once.
func (s *Scraper) fetchList(ctx context.Context, ctxLog *logger.Logger, makeURL func() string, ajax bool) ([]byte, error) {
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		if attempt > 1 {
			timer := time.NewTimer(s.retryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, fmt.Errorf("%w (after: %v)", ctx.Err(), lastErr)
			case <-timer.C:
			}
		}

		target := makeURL()
		ctxLog.Debug("Visiting URL", "url", target, "attempt", attempt)
		body, retryable, err := s.listAttempt(ctx, target, ajax)
		if err == nil {
			return body, nil
		}
		lastErr = err

		var blocked *BlockedError
		switch {
		case errors.As(err, &blocked):
			ctxLog.Warn("Request blocked", "url", target, "status", blocked.StatusCode, "retryAfter", blocked.RetryAfter)
			return nil, err
		case ctx.Err() != nil:
			ctxLog.Debug("Request cancelled", "url", target, "error", err)
			return nil, err
		case retryable && attempt == 1:
			ctxLog.Warn("Request failed, retrying", "url", target, "error", err)
		default:
			ctxLog.Error("Request failed", "url", target, "attempt", attempt, "error", err)
			return nil, err
		}
	}
	return nil, lastErr
}

// listAttempt does one list request. retryable reports whether the failure
// is worth one more try (timeout, network error, 5xx).
func (s *Scraper) listAttempt(ctx context.Context, target string, ajax bool) (body []byte, retryable bool, err error) {
	attemptCtx, cancel := context.WithTimeout(ctx, s.listTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, target, nil)
	if err != nil {
		return nil, false, fmt.Errorf("error creating request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Language", acceptLanguage)
	if ajax {
		req.Header.Set("Accept", acceptAjax)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	} else {
		req.Header.Set("Accept", acceptHTML)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, isRetryableNetErr(err), fmt.Errorf("error fetching %s: %w", target, err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, false, &BlockedError{StatusCode: resp.StatusCode, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
	case resp.StatusCode >= 500:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, true, fmt.Errorf("unexpected status code %d from %s", resp.StatusCode, target)
	case resp.StatusCode != http.StatusOK:
		return nil, false, fmt.Errorf("unexpected status code %d from %s", resp.StatusCode, target)
	}

	body, err = io.ReadAll(io.LimitReader(resp.Body, maxListBytes+1))
	if err != nil {
		return nil, isRetryableNetErr(err), fmt.Errorf("error reading %s: %w", target, err)
	}
	if len(body) > maxListBytes {
		return nil, false, fmt.Errorf("response from %s is larger than %d bytes", target, maxListBytes)
	}
	return body, false, nil
}

// isRetryableNetErr: a timeout (including the per-attempt deadline), a
// network error, or a connection dropped mid-response. fetchList checks the
// caller's own context separately, so its cancellation is never retried.
func isRetryableNetErr(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, net.ErrClosed)
}

// parseRetryAfter reads delay-seconds or an HTTP date; 0 when absent or bad.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d.Round(time.Second)
		}
	}
	return 0
}

// DownloadDocument downloads the PDF into memory and checks it. Returns an
// error wrapping ErrRecalled when the title marks the document as recalled
// or the body is not a valid PDF.
func (s *Scraper) DownloadDocument(ctx context.Context, doc Document) ([]byte, error) {
	ctxLog := log.WithRequestContext(ctx).WithContext("method", "DownloadDocument")

	if s.IsRecalledDocument(doc) {
		ctxLog.Info("Document has been recalled", "title", doc.Title)
		return nil, fmt.Errorf("%w: %s", ErrRecalled, doc.Title)
	}

	dlCtx, cancel := context.WithTimeout(ctx, s.pdfTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, doc.URL, nil)
	if err != nil {
		ctxLog.Error("Error creating request", "error", err)
		return nil, fmt.Errorf("error creating request: %w", err)
	}
	// PDFs are never cached by the CDN: no cache-busting query or headers.
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Language", acceptLanguage)
	req.Header.Set("Accept", "application/pdf,*/*;q=0.8")

	ctxLog.Debug("Downloading document", "url", doc.URL)
	resp, err := s.client.Do(req)
	if err != nil {
		ctxLog.Error("Error downloading document", "url", doc.URL, "error", err)
		return nil, fmt.Errorf("error downloading document: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		ctxLog.Error("Unexpected status code", "url", doc.URL, "status", resp.StatusCode)
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	if resp.ContentLength > maxPDFBytes {
		ctxLog.Error("Document too large", "url", doc.URL, "bytes", resp.ContentLength)
		return nil, fmt.Errorf("document is %d bytes, limit is %d", resp.ContentLength, maxPDFBytes)
	}

	var buf bytes.Buffer
	if resp.ContentLength > 0 {
		buf.Grow(int(resp.ContentLength))
	}
	if _, err := buf.ReadFrom(io.LimitReader(resp.Body, maxPDFBytes+1)); err != nil {
		ctxLog.Error("Error reading document", "url", doc.URL, "error", err)
		return nil, fmt.Errorf("error reading document: %w", err)
	}
	if buf.Len() > maxPDFBytes {
		ctxLog.Error("Document too large", "url", doc.URL, "limit", maxPDFBytes)
		return nil, fmt.Errorf("document is larger than %d bytes", maxPDFBytes)
	}

	data := buf.Bytes()
	if verifyErr := verifyPDF(data); verifyErr != nil {
		// Not a real PDF: most likely a recalled document that wasn't marked.
		ctxLog.Warn("Invalid PDF file detected, possibly recalled", "url", doc.URL, "error", verifyErr)
		return nil, fmt.Errorf("%w: invalid PDF file (possibly recalled): %v", ErrRecalled, verifyErr)
	}

	ctxLog.Debug("Document downloaded successfully", "url", doc.URL, "bytes", len(data))
	return data, nil
}

// IsRecalledDocument checks if a document has been recalled based on its title
func (s *Scraper) IsRecalledDocument(doc Document) bool {
	// Check if the title contains "Recalled" or similar indicators
	return strings.HasPrefix(strings.ToLower(doc.Title), "recalled") ||
		strings.Contains(strings.ToLower(doc.Title), "recalled -")
}

// verifyPDF checks the PDF signature and that the body is not suspiciously
// small for an F1 document.
func verifyPDF(data []byte) error {
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		return errors.New("file does not have a valid PDF signature")
	}
	if len(data) < minPDFBytes {
		return fmt.Errorf("file is too small (%d bytes) to be a valid F1 document PDF", len(data))
	}
	return nil
}
