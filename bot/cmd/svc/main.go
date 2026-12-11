package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"bot/pkg/config"
	"bot/pkg/logger"
	"bot/pkg/poster"
	"bot/pkg/scraper"
	"bot/pkg/storage"
	"bot/pkg/summary"
	"bot/pkg/utils"
)

const (
	// Maximum number of documents to process concurrently. Matches the
	// default DOCUMENTS_TO_FETCH so a burst of documents (after a race, say)
	// is handled at once instead of queueing behind the first few. Page
	// rendering and Threads container creation have their own global limits.
	maxConcurrentProcessing = 16
	shortRetryInterval      = 1 * time.Minute // Short retry interval for DB connection
	longRetryInterval       = 5 * time.Minute // Long retry interval for DB connection
	serviceName             = "f1-docs-bot"   // Service name for logging

	// activeWindow is how long after the last new document the bot keeps
	// checking at the faster SCRAPE_INTERVAL_ACTIVE rate. A day covers the
	// overnight gaps of a race weekend.
	activeWindow = 24 * time.Hour
	// How long to stop checking after fia.com answers 403 or 429. Doubles on
	// every further refusal, up to the maximum.
	minBlockedPause = 2 * time.Minute
	maxBlockedPause = 30 * time.Minute
	// The longest Retry-After the bot will honour; a bad header must not
	// stop the checks for days.
	maxRetryAfter = time.Hour
	// How long a document that is already being posted may keep going after
	// a shutdown starts, so it is recorded and not posted again after the
	// restart. Must stay below the shutdown wait at the end of main, and the
	// container needs a stop grace period at least that long.
	shutdownGrace = 20 * time.Second
	// How often the "nothing new" status line is logged
	statusLogInterval = 5 * time.Minute
)

// Global logger
var log *logger.Logger

// waitForDBConnection waits until the database is reachable, retrying with a
// short interval first and a long interval after that. sql.DB is a
// self-healing pool, so a successful ping is all that is needed to recover.
// Returns false if the context was cancelled (shutdown requested).
func waitForDBConnection(ctx context.Context, store storage.StorageInterface) bool {
	return waitForDB(ctx, store, func(failures int) time.Duration {
		if failures == 1 {
			return shortRetryInterval
		}
		return longRetryInterval
	})
}

// recordDBWait is how long to wait before checking the database again while
// a posted document waits to be recorded: 1 s, 2 s, 4 s ... up to a minute.
// The first waits are short so that a brief outage is over within
// shutdownGrace, where waitForDBConnection would sleep through all of it.
func recordDBWait(failures int) time.Duration {
	if failures > 6 { // 1 s << 6 is already past the cap
		return time.Minute
	}
	return time.Second << (failures - 1)
}

// waitForDB waits until the database is reachable. wait gives the pause
// before each further check, counting failed checks from 1. Returns false if
// the context was cancelled first.
func waitForDB(ctx context.Context, store storage.StorageInterface, wait func(failures int) time.Duration) bool {
	// Get context-aware logger
	dbLog := log.WithRequestContext(ctx).WithContext("component", "database")

	err := store.CheckConnection(ctx)
	if err == nil {
		return true
	}

	dbLog.Error("Database connection lost", "error", err)

	for failures := 1; ; failures++ {
		interval := wait(failures)
		dbLog.Info("Waiting before retrying", "interval", interval)

		select {
		case <-time.After(interval):
		case <-ctx.Done():
			return false
		}

		if err := store.CheckConnection(ctx); err != nil {
			dbLog.Error("Database still unreachable", "error", err)
			continue
		}
		dbLog.Info("Database connection re-established")
		return true
	}
}

// sleepOrShutdown sleeps for the given duration. Returns false if the context
// was cancelled (shutdown requested) before the duration elapsed.
func sleepOrShutdown(ctx context.Context, d time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func main() {
	// Record start time for uptime tracking
	startTime := time.Now()

	// Load configuration first (needed for logger configuration)
	cfg, err := config.Load()
	if err != nil {
		fmt.Printf("Failed to load config: %v\n", err)
		os.Exit(1)
	}

	// Parse log level from config
	logLevel, err := logger.ParseLevel(cfg.LogLevel)
	if err != nil {
		fmt.Printf("Invalid log level '%s', using 'info': %v\n", cfg.LogLevel, err)
		logLevel = logger.LevelInfo
	}

	// Initialize structured logger with config-based settings
	log = logger.New(logger.Config{
		Level:          logLevel,
		AddSource:      cfg.LogAddSource,
		ServiceName:    serviceName,
		Environment:    cfg.Environment,
		Version:        cfg.Version,
		SanitizeFields: true, // Enable sensitive data sanitization
	})

	// Set as the default logger for the entire application
	logger.SetDefaultLogger(log)

	// Create application context (startup logging only, not cancellable)
	appCtx, _ := logger.NewRequestContext()
	appLog := log.WithRequestContext(appCtx).WithContext("component", "main")

	// Get hostname for lifecycle logging
	hostname, _ := os.Hostname()

	// Log application startup with detailed metadata
	appLog.Info("Application starting",
		"version", cfg.Version,
		"environment", cfg.Environment,
		"go_version", runtime.Version(),
		"pid", os.Getpid(),
		"hostname", hostname,
		"log_level", logLevel,
		"num_cpu", runtime.NumCPU(),
	)

	// Initialize storage based on configuration
	appLog.Info("Initializing PostgreSQL storage")
	store, err := storage.NewPostgres(
		cfg.DBHost,
		cfg.DBPort,
		cfg.DBUser,
		cfg.DBPassword,
		cfg.DBName,
		cfg.DBSSLMode,
	)
	if err != nil {
		appLog.Error("Failed to initialize PostgreSQL storage", "error", err)
		os.Exit(1)
	}

	// Close storage when done
	defer func() {
		if err := store.Close(); err != nil {
			appLog.Error("Error closing storage", "error", err)
		}
	}()

	// Initialize the packages
	appLog.Info("Initializing summarizer")
	summarizer, err := summary.New(summary.Config{
		APIKey: cfg.GeminiAPIKey,
		Models: cfg.GeminiModels,
		// No client timeout: every summary attempt has its own deadline
		HTTPClient: utils.NewHTTPClient(0),
	})
	if err != nil {
		appLog.Error("Failed to initialize summarizer", "error", err)
		os.Exit(1)
	}
	defer summarizer.Close()

	appLog.Info("Initializing scraper and poster")
	sc := scraper.New(cfg.FIAUrl)
	appLog.Info("Scraper initialized successfully")

	pstr, err := poster.New(cfg.ThreadsAccessToken, cfg.ThreadsUserID, cfg.ThreadsClientID, cfg.ThreadsClientSecret, cfg.ThreadsRedirectURI, cfg.PicsurAPI, cfg.PicsurURL, cfg.PicsurUploadURL, cfg.ShortenerAPIKey, cfg.ShortenerURL)
	if err != nil {
		appLog.Error("Failed to initialize poster", "error", err)
		os.Exit(1)
	}
	appLog.Info("Poster initialized successfully")

	// Setup graceful shutdown
	shutdownChan := make(chan os.Signal, 1)
	signal.Notify(shutdownChan, os.Interrupt, syscall.SIGTERM, syscall.SIGINT)

	// Context for background goroutines, cancelled on shutdown
	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()

	// Channel to coordinate shutdown
	done := make(chan bool, 1)

	appLog.Info("Service initialization complete, entering main loop")

	// Setup health check endpoint
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		healthLog := log.WithContext("component", "health_check")

		// Check database connection
		dbHealthy := store.CheckConnection(r.Context()) == nil

		uptime := time.Since(startTime)
		goroutines := runtime.NumGoroutine()

		healthLog.Debug("Health check requested",
			"db_connected", dbHealthy,
			"uptime_seconds", uptime.Seconds(),
			"goroutines", goroutines,
		)

		if dbHealthy {
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, "OK\nUptime: %s\nGoroutines: %d\n", uptime, goroutines)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprintf(w, "Database connection lost\nUptime: %s\nGoroutines: %d\n", uptime, goroutines)
			healthLog.Warn("Health check failed - database connection lost")
		}
	})

	// Start health check server with graceful shutdown support
	healthServer := &http.Server{
		Addr:    ":6060",
		Handler: mux,
	}
	go func() {
		healthLog := log.WithContext("component", "health_server")
		healthLog.Info("Starting health check server", "port", "6060")
		if err := healthServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			healthLog.Error("Failed to start health check server", "error", err)
		}
	}()

	// Start a goroutine to periodically check and refresh token
	go func() {
		tokenCtx, _ := logger.NewRequestContextFrom(bgCtx)
		tokenLog := log.WithRequestContext(tokenCtx).WithContext("component", "token_refresher")

		// Initial delay to let the service start
		select {
		case <-time.After(5 * time.Second):
		case <-bgCtx.Done():
			return
		}

		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()

		for {
			tokenLog.Debug("Checking token status")

			// Check if token needs refresh
			if pstr.ThreadsClient.IsTokenExpired() {
				tokenLog.Info("Token is expired, attempting to refresh")
				if err := pstr.ThreadsClient.RefreshToken(tokenCtx); err != nil {
					tokenLog.Error("Failed to refresh expired token", "error", err)
				} else {
					tokenLog.Info("Token refreshed successfully")
				}
			} else if pstr.ThreadsClient.IsTokenExpiringSoon(240 * time.Hour) {
				tokenLog.Info("Token is expiring soon, refreshing proactively")
				if err := pstr.ThreadsClient.RefreshToken(tokenCtx); err != nil {
					tokenLog.Warn("Failed to proactively refresh token", "error", err)
				} else {
					tokenLog.Info("Token refreshed successfully")
				}
			} else {
				tokenLog.Debug("Token is still valid")
			}

			select {
			case <-ticker.C:
			case <-bgCtx.Done():
				tokenLog.Info("Token refresher shutting down")
				return
			}
		}
	}()

	// Workers outlive the cycle that started them so a slow document doesn't
	// delay the next check. inFlight (DocKeys) stops double-starts.
	var (
		workers    sync.WaitGroup
		semaphore  = make(chan struct{}, maxConcurrentProcessing)
		inFlightMu sync.Mutex
		inFlight   = make(map[string]bool)
		// retries holds documents whose processing failed, with when to try
		// again. Checks can be seconds apart, so a document that keeps
		// failing must not be restarted on every one of them.
		retries = newRetryTracker()
		// postedNotRecorded holds documents that were posted but could not be
		// written to the database, so this process never posts them again.
		postedNotRecorded = make(map[string]bool)
	)

	sched := newPollSchedule(
		time.Duration(cfg.ScrapeInterval)*time.Second,
		time.Duration(cfg.ScrapeIntervalActive)*time.Second,
	)
	appLog.Info("Polling schedule",
		"full_page_seconds", cfg.ScrapeInterval,
		"active_seconds", cfg.ScrapeIntervalActive)

	// Polling state, used by the polling goroutine only
	var (
		lastGoodCheck time.Time // start of the last check that completed
		statusSince   = time.Now()
		checks        int
		failedChecks  int
	)

	// runCycle checks for new documents once and starts a worker for each
	// new one. now is when the check started.
	runCycle := func(now time.Time) {
		// sessionID ties together all logs for one check (cycle-level ops +
		// all worker goroutines).
		cycleCtx, _ := logger.NewSessionContextFrom(bgCtx)
		cycleLog := log.WithRequestContext(cycleCtx).WithContext("component", "main_cycle")

		listed := 0
		// Checks can run every few seconds, so the routine lines are Debug
		// and one status line is logged every statusLogInterval instead.
		defer func() {
			if time.Since(statusSince) < statusLogInterval {
				return
			}
			mode := "idle"
			if sched.isActive(time.Now()) {
				mode = "active"
			}
			cycleLog.Info("Polling status",
				"checks", checks,
				"failed_checks", failedChecks,
				"mode", mode,
				"interval_seconds", sched.interval(time.Now()).Seconds(),
				"documents_listed", listed)
			statusSince, checks, failedChecks = time.Now(), 0, 0
		}()

		docs, source, err := listDocuments(cycleCtx, sc, sched, cfg.DocumentsToFetch, now)
		if source == sourceNone {
			return // nothing to ask this time; see listDocuments
		}
		checks++
		cycleLog.Debug("Checked for new documents", "source", source)
		if err != nil {
			failedChecks++
			var blocked *scraper.BlockedError
			switch {
			case errors.As(err, &blocked):
				pause := sched.blocked(blocked.RetryAfter, time.Now())
				cycleLog.Warn("fia.com refused the request; pausing checks",
					"status", blocked.StatusCode,
					"pause_seconds", pause.Seconds())
			case bgCtx.Err() != nil:
				// Shutting down
			default:
				cycleLog.SampledError("fetch_documents", "Error fetching documents", "error", err, "source", source)
			}
			return
		}
		sched.unblocked()
		fetched := time.Now()
		listed = len(docs)

		if len(docs) == 0 {
			cycleLog.Debug("No documents found for the current Grand Prix")
			lastGoodCheck = now
			return
		}
		cycleLog.Debug("Documents fetched", "count", len(docs), "source", source)

		// After a restart the bot does not know when it last saw a new
		// document; the newest one's publish time stands in.
		sched.seed(docs[0].Published, now)

		// Snapshot before querying the DB: workers leave inFlight only after
		// recording their document, so anything missing from the snapshot
		// is either unstarted or already visible to FilterProcessed.
		inFlightMu.Lock()
		busy := maps.Clone(inFlight)
		posted := maps.Clone(postedNotRecorded)
		inFlightMu.Unlock()

		// Check which documents are already processed in a single query.
		// On error, skip the cycle rather than assume "not processed" —
		// proceeding on a failed check could re-post documents.
		alreadyProcessed, err := store.FilterProcessed(cycleCtx, docs)
		if err != nil {
			failedChecks++
			cycleLog.Error("Error checking processed documents", "error", err)
			return
		}

		// Track documents per outcome for one log line each. Slices (not
		// title-keyed maps) so same-title documents with different URLs are
		// each counted.
		var skippedDocs, inProgressDocs, waitingDocs, newDocs, retryDocs []string

		// The listing can repeat a document; handle each one once
		seenThisCycle := make(map[string]bool, len(docs))

		for _, doc := range docs {
			key := storage.DocKey(doc.Title, doc.URL)
			if seenThisCycle[key] {
				continue
			}
			seenThisCycle[key] = true

			// Skip already processed documents
			if alreadyProcessed[key] || posted[key] {
				skippedDocs = append(skippedDocs, doc.Title)
				continue
			}

			if busy[key] {
				inProgressDocs = append(inProgressDocs, doc.Title)
				continue
			}

			if !retries.due(key, now) {
				waitingDocs = append(waitingDocs, doc.Title)
				continue
			}

			// A document that failed before is a retry, not a new arrival:
			// it must not keep the faster checks switched on.
			if retries.failures(key) > 0 {
				retryDocs = append(retryDocs, doc.Title)
			} else {
				newDocs = append(newDocs, doc.Title)
			}
			inFlightMu.Lock()
			inFlight[key] = true
			inFlightMu.Unlock()
			workers.Add(1)

			go func(document *scraper.Document, key string) {
				defer workers.Done()

				outcome := docFailed
				// Must run after processDocument (see snapshot comment)
				defer func() {
					// The retry time is set before the document leaves
					// inFlight, so a check that runs in between cannot
					// restart a failed document straight away.
					if outcome == docFailed {
						retries.failed(key, time.Now())
					} else {
						retries.clear(key)
					}
					inFlightMu.Lock()
					if outcome == docPostedNotRecorded {
						postedNotRecorded[key] = true
					}
					delete(inFlight, key)
					inFlightMu.Unlock()
				}()

				// Limit concurrency using semaphore
				select {
				case semaphore <- struct{}{}:
				case <-bgCtx.Done():
					return
				}
				defer func() { <-semaphore }()

				// Each goroutine gets its own requestID so its logs can be
				// isolated from other concurrent workers. sessionID from
				// cycleCtx is inherited, linking this back to the cycle.
				docCtx, _ := logger.NewRequestContextFrom(cycleCtx)
				docLog := log.WithRequestContext(docCtx).
					WithContext("component", "document_processor")

				docLog.Info("Processing new document", "title", document.Title)
				outcome = processDocument(docCtx, document, fetched, sc, summarizer, pstr, store)
			}(doc, key)
		}

		if len(newDocs) > 0 {
			sched.sawNewDocument(now)
			fields := []any{"count", len(newDocs), "documents", newDocs, "source", source}
			if !lastGoodCheck.IsZero() {
				// The documents appeared somewhere between the start of the
				// last completed check and this listing, so this is the
				// longest they can have waited to be noticed.
				fields = append(fields, "detect_window_ms", fetched.Sub(lastGoodCheck).Milliseconds())
			}
			cycleLog.Info("New document(s) found", fields...)
		}
		if len(retryDocs) > 0 {
			cycleLog.Info("Retrying document(s) after an earlier failure", "count", len(retryDocs), "documents", retryDocs)
		}
		if len(skippedDocs) > 0 {
			cycleLog.Debug("Skipping already processed document(s)", "count", len(skippedDocs), "documents", skippedDocs)
		}
		if len(inProgressDocs) > 0 {
			cycleLog.Debug("Document(s) still being processed from an earlier cycle", "count", len(inProgressDocs), "documents", inProgressDocs)
		}
		if len(waitingDocs) > 0 {
			cycleLog.Debug("Document(s) waiting to be retried after a failure", "count", len(waitingDocs), "documents", waitingDocs)
		}
		lastGoodCheck = now
	}

	// Start main processing loop in a goroutine
	go func() {
		defer func() {
			workers.Wait()
			done <- true
		}()

		next := time.Now()
		for {
			// bgCtx is cancelled by main() on shutdown. Watching it here
			// (rather than shutdownChan, whose single signal is consumed by
			// main's blocking receive) is what lets this loop actually exit.
			if !sleepOrShutdown(bgCtx, time.Until(next)) {
				return
			}

			// Check database connection before processing
			// This will wait until connection is established or shutdown
			if !waitForDBConnection(bgCtx, store) {
				return
			}

			started := time.Now()
			runCycle(started)
			// Checks run at a fixed rate: the next one is timed from the
			// start of this one, so a slow fetch does not stretch the gap.
			next = sched.nextCheck(started, time.Now())
		}
	}()

	// Wait for shutdown signal
	sig := <-shutdownChan
	uptime := time.Since(startTime)

	appLog.Info("Shutdown signal received",
		"signal", sig.String(),
		"uptime_seconds", uptime.Seconds(),
	)

	// Cancel background goroutines (token refresher, etc.)
	bgCancel()

	// Shutdown health check server
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := healthServer.Shutdown(shutdownCtx); err != nil {
		appLog.Error("Error shutting down health server", "error", err)
	}

	appLog.Info("Draining connections and cleaning up...")

	// Wait for main loop to finish (with timeout)
	select {
	case <-done:
		appLog.Info("Main processing loop stopped gracefully")
	case <-time.After(30 * time.Second):
		appLog.Warn("Shutdown timeout reached, forcing exit")
	}

	appLog.Info("Application shutdown complete",
		"uptime", uptime.String(),
		"final_goroutines", runtime.NumGoroutine(),
	)
}

// finishContext returns a context for work that must not be dropped half
// done. It keeps parent's values but is not cancelled together with parent:
// it is cancelled grace after parent is, or when the returned function is
// called.
func finishContext(parent context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	stop := context.AfterFunc(parent, func() {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-ctx.Done():
		}
	})
	return ctx, func() {
		stop()
		cancel()
	}
}

// docOutcome is how processing one document ended.
type docOutcome int

const (
	docFailed            docOutcome = iota // nothing was posted; try again later
	docDone                                // posted (or handled) and recorded
	docPostedNotRecorded                   // posted, but the database write failed
)

// processDocument handles all steps for a single document. seen is when the
// document was first noticed in a listing.
func processDocument(ctx context.Context, doc *scraper.Document, seen time.Time, sc *scraper.Scraper, summarizer *summary.Summarizer, pstr *poster.Poster, store storage.StorageInterface) docOutcome {
	// Get logger from context for this document
	docLog := log.WithRequestContext(ctx).
		WithContext("component", "document_processor")
	start := time.Now()

	// A recalled document only gets a text notice; nothing to download
	if sc.IsRecalledDocument(*doc) {
		docLog.Info("Detected recalled document from title", "document", doc.Title)
		return handleRecalledDocument(ctx, doc, pstr, store)
	}

	// The short link and the connections to Threads and the summary provider
	// do not need the PDF, so they start while it downloads.
	sideCtx, cancelSide := context.WithCancel(ctx)
	defer cancelSide()

	var (
		sideWG      sync.WaitGroup
		aiSummary   string
		shortURL    string
		summaryTook time.Duration
	)
	sideWG.Go(func() {
		shortURL = pstr.ShortenURL(sideCtx, utils.EncodeURL(doc.URL))
	})
	go pstr.Warm(ctx)
	go summarizer.Warm(ctx)

	// Download the document
	docLog.Debug("Downloading document")
	pdf, err := sc.DownloadDocument(ctx, *doc)
	if err != nil {
		cancelSide()
		sideWG.Wait()

		// A body that is not a PDF means the document was recalled
		if errors.Is(err, scraper.ErrRecalled) {
			docLog.Info("Detected recalled document")
			return handleRecalledDocument(ctx, doc, pstr, store)
		}

		docLog.Error("Error downloading document", "error", err)
		return docFailed
	}
	downloadTook := time.Since(start)
	docLog.Info("Downloaded Document", "bytes", len(pdf), "duration_ms", downloadTook.Milliseconds())

	// Summary and media pipeline are independent; run them concurrently.
	// mediaReady tells the summarizer when the post is waiting on the text.
	mediaReady := make(chan struct{})
	sideWG.Go(func() {
		docLog.Debug("Generating AI summary")
		summaryStart := time.Now()
		s, err := summarizer.GenerateSummary(sideCtx, pdf, mediaReady)
		summaryTook = time.Since(summaryStart)
		if err != nil {
			docLog.Error("Error generating summary", "error", err)
			// Continue with posting even if summary generation fails
			return
		}
		aiSummary = s
	})

	docLog.Info("Converting PDF to images")
	mediaStart := time.Now()
	media, numPages, err := prepareMedia(ctx, pstr, pdf)
	close(mediaReady)
	if err != nil {
		docLog.Error("Error processing document", "error", err)
		cancelSide()
		sideWG.Wait()
		return docFailed
	}
	mediaTook := time.Since(mediaStart)
	docLog.Info("Converted PDF to images and uploaded them", "pages", numPages, "duration_ms", mediaTook.Milliseconds())

	sideWG.Wait()

	// Nothing has been published yet, so a shutdown can still drop the
	// document; it is picked up again after the restart.
	if ctx.Err() != nil {
		return docFailed
	}
	// From here on a shutdown must not interrupt the work: a post that went
	// out but was not recorded would be posted again after the restart.
	ctx, cancelFinish := finishContext(ctx, shutdownGrace)
	defer cancelFinish()

	docLog.Info("Posting document to Threads")
	postStart := time.Now()
	err = pstr.Post(ctx, media, doc.Title, doc.Published, shortURL, aiSummary)
	if err != nil {
		docLog.Error("Error posting to Threads", "error", err)
		return docFailed
	}
	posted := time.Now()

	// One line with where the time went, from first sight to the post
	docLog.Info("Successfully posted to Threads",
		"pages", numPages,
		"queue_ms", start.Sub(seen).Milliseconds(),
		"download_ms", downloadTook.Milliseconds(),
		"summary_ms", summaryTook.Milliseconds(),
		"media_ms", mediaTook.Milliseconds(),
		"post_ms", posted.Sub(postStart).Milliseconds(),
		"total_ms", posted.Sub(seen).Milliseconds())

	// Update storage after successful posting
	docLog.Debug("Marking document as processed")
	if !recordProcessed(ctx, store, doc) {
		docLog.Warn("Document was posted but not recorded; may be re-posted after a restart",
			"title", doc.Title, "url", doc.URL)
		return docPostedNotRecorded
	}

	docLog.Info("Document processing complete")
	return docDone
}

// handleRecalledDocument posts the recall notice and records the document.
func handleRecalledDocument(ctx context.Context, doc *scraper.Document, pstr *poster.Poster, store storage.StorageInterface) docOutcome {
	docLog := log.WithRequestContext(ctx).
		WithContext("component", "document_processor")

	if ctx.Err() != nil {
		return docFailed
	}
	// As in processDocument: a shutdown must not land between the notice
	// going out and the document being recorded.
	ctx, cancelFinish := finishContext(ctx, shutdownGrace)
	defer cancelFinish()

	// Post a text-only message about the recalled document
	docLog.Info("Posting recalled document notice")
	if err := postRecalledDocumentNotice(ctx, pstr, doc); err != nil {
		// Not marked as processed, so it is retried later
		docLog.Error("Error posting recalled document notice", "error", err)
		return docFailed
	}

	// Mark as processed to avoid repeated attempts
	docLog.Info("Marking recalled document as processed")
	if !recordProcessed(ctx, store, doc) {
		docLog.Warn("Recall notice was posted but not recorded; may be re-posted after a restart",
			"title", doc.Title, "url", doc.URL)
		return docPostedNotRecorded
	}
	return docDone
}

// recordProcessed writes the document to the database, retrying a few times:
// the post is already public, and a document that is posted but not recorded
// would be posted again. Returns false if it could not be recorded.
func recordProcessed(ctx context.Context, store storage.StorageInterface, doc *scraper.Document) bool {
	docLog := log.WithRequestContext(ctx).
		WithContext("component", "document_processor")

	const attempts = 4
	for attempt := 1; ; attempt++ {
		// Waits until the database is reachable; false means shutdown
		if !waitForDB(ctx, store, recordDBWait) {
			return false
		}
		err := store.AddProcessedDocument(ctx, storage.ProcessedDocument{
			Title:     doc.Title,
			URL:       doc.URL,
			Timestamp: doc.Published,
		})
		if err == nil {
			return true
		}
		docLog.Error("Error updating storage", "error", err, "attempt", attempt)
		if attempt == attempts || !sleepOrShutdown(ctx, time.Duration(attempt)*2*time.Second) {
			return false
		}
	}
}

// prepareMedia renders the PDF's pages and stages them for posting. Returns
// the page count.
func prepareMedia(ctx context.Context, pstr *poster.Poster, pdf []byte) (*poster.Media, int, error) {
	numPages, err := utils.PDFPageCount(pdf)
	if err != nil {
		return nil, 0, err
	}
	media, err := pstr.PrepareMedia(ctx, numPages, func(ctx context.Context, emit func(int, []byte) error) error {
		return utils.RenderPages(ctx, pdf, numPages, emit)
	})
	return media, numPages, err
}

// postRecalledDocumentNotice posts a text-only message about a recalled document
func postRecalledDocumentNotice(ctx context.Context, poster *poster.Poster, doc *scraper.Document) error {
	// Create a message about the recalled document
	message := fmt.Sprintf("🚫 DOCUMENT RECALLED 🚫\n\nThe FIA has recalled the following document:\n\n%s\n\nPublished: %s\n\nThis document is no longer available.",
		doc.Title,
		doc.Published.Format("02-01-2006 15:04 MST"))

	// Post a text-only message
	return poster.PostTextOnly(ctx, message)
}
