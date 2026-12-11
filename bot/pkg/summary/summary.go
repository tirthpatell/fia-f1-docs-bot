// Package summary writes the short AI summary that goes into each post.
//
// The summary sits on the critical path of every single-page document (the
// post cannot be created without its text), so the package is built around
// keeping the wait short and bounded: models run at a low thinking level by
// default, every attempt has a deadline, and when the preferred model is slow
// or fails the next one in the list is started as well and the first answer
// wins.
package summary

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"bot/pkg/logger"
)

// Package logger
var log = logger.Package("summary")

const (
	userPrompt = "Please provide a summary of this document"

	systemInstruction = `You are a concise Formula 1 news bot posting to Threads. Based on the attached FIA document, generate a 40–60 word summary.

First, identify the document type:
- **Stewards Decision**: Summarize the specific penalty, reprimand, or finding. Include the driver/team involved, the infringement, and the outcome. If the stewards investigated but took no further action, state that clearly.
- **Classification / Timing Sheet**: Summarize who topped the session, their time, notable gaps, and total laps completed by the field etc.
- **Technical Directive / Regulation Update**: Summarize the rule change or clarification and which teams or components it affects.
- **Other**: Summarize the key factual content.

Keep the tone neutral and factual. Do not include the document type in the summary. Do not add commentary, speculation, or explanation beyond the summary. Do not use hashtags or emojis.`

	// warmEvery is how often Warm bothers to touch the providers; connections
	// stay open for longer than this once made.
	warmEvery = 30 * time.Second
)

// thinkingLevel is how much reasoning a model is asked to do before it
// answers. More thinking is slower: on real FIA documents
// gemini-3.1-flash-lite takes about 1.0 s at minimal, 1.4 s at low and 2.9 s
// at medium, with summaries of the same accuracy.
type thinkingLevel string

const (
	levelDefault thinkingLevel = "" // whatever the model does when not told
	levelMinimal thinkingLevel = "minimal"
	levelLow     thinkingLevel = "low"
	levelMedium  thinkingLevel = "medium"
	levelHigh    thinkingLevel = "high"
)

// generator is one model that can summarise a PDF.
type generator interface {
	generate(ctx context.Context, pdf []byte) (string, error)
}

// warmer is implemented by generators that can open their connection early.
type warmer interface {
	warmURL() string
}

type modelEntry struct {
	name  string
	level thinkingLevel

	gen generator
	// hedgeAfter is how long this model may run before the next one in the
	// list is started alongside it.
	hedgeAfter time.Duration
	// timeout is the deadline of one attempt on this model.
	timeout time.Duration
}

type Summarizer struct {
	models     []modelEntry
	httpClient *http.Client
	lastWarm   atomic.Int64 // unix nanoseconds
}

type Config struct {
	// APIKey is the Gemini (Vertex AI express mode) API key.
	APIKey string
	// Models is a comma-separated list of Gemini model names in order of
	// preference, e.g. "gemini-3.1-flash-lite:minimal,gemini-2.5-flash-lite".
	//
	// An optional suffix sets the thinking level: ":minimal", ":low",
	// ":medium" or ":high" (":thinking" is an older spelling of ":medium").
	// Without a suffix the model's own default applies.
	Models string
	// HTTPClient is used for all provider requests when set, so connections
	// can be shared and opened early (see Warm). Leave its Timeout at zero;
	// each attempt has its own deadline.
	HTTPClient *http.Client
}

// parseModels parses a comma-separated model list (see Config.Models).
func parseModels(s string) ([]modelEntry, error) {
	var models []modelEntry
	for entry := range strings.SplitSeq(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, suffix, found := strings.Cut(entry, ":")
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, fmt.Errorf("invalid model entry %q: missing model name", entry)
		}
		model := modelEntry{name: name}
		if found {
			switch strings.ToLower(strings.TrimSpace(suffix)) {
			case "minimal":
				model.level = levelMinimal
			case "low":
				model.level = levelLow
			case "medium", "thinking":
				model.level = levelMedium
			case "high":
				model.level = levelHigh
			default:
				return nil, fmt.Errorf("invalid model entry %q: unknown suffix %q (use :minimal, :low, :medium or :high)", entry, suffix)
			}
		}
		models = append(models, model)
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("model list is empty")
	}
	return models, nil
}

// attemptTiming returns when to start the next model alongside this one and
// when to give up on it. The numbers sit well above what each level normally
// takes, so the extra call is only made when a model is really slow.
func attemptTiming(level thinkingLevel) (hedgeAfter, timeout time.Duration) {
	switch level {
	case levelLow:
		return 3500 * time.Millisecond, 15 * time.Second
	case levelMedium:
		return 6 * time.Second, 20 * time.Second
	case levelHigh:
		return 10 * time.Second, 30 * time.Second
	default: // minimal, or a model left at its default
		return 2500 * time.Millisecond, 15 * time.Second
	}
}

// New creates a new instance of Summarizer
func New(cfg Config) (*Summarizer, error) {
	ctxLog := log.WithContext("method", "New")

	models, err := parseModels(cfg.Models)
	if err != nil {
		ctxLog.Error("Invalid model list", "models", cfg.Models, "error", err)
		return nil, fmt.Errorf("invalid model list %q: %w", cfg.Models, err)
	}

	ctxLog.Info("Creating Vertex AI client")
	gemini, err := newGeminiProvider(context.Background(), cfg.APIKey, cfg.HTTPClient)
	if err != nil {
		ctxLog.Error("Error creating Vertex AI client", "error", err)
		return nil, fmt.Errorf("error creating Vertex AI client: %w", err)
	}
	for i := range models {
		m := &models[i]
		m.gen = gemini.model(m.name, m.level)
		m.hedgeAfter, m.timeout = attemptTiming(m.level)
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	ctxLog.Info("Summarizer initialized successfully", "models", cfg.Models)
	return &Summarizer{models: models, httpClient: httpClient}, nil
}

// Close closes the client
func (s *Summarizer) Close() {
	ctxLog := log.WithContext("method", "Close")
	ctxLog.Info("Client cleanup (no action needed)")
}

// Warm opens the connection to the preferred model's provider so the first
// summary of a burst does not pay for the TLS handshake. It is cheap, safe to
// call for every new document, and does nothing if called again within
// warmEvery. Only useful when Config.HTTPClient was set, because that is the
// connection pool the summary requests use.
func (s *Summarizer) Warm(ctx context.Context) {
	now := time.Now().UnixNano()
	last := s.lastWarm.Load()
	if now-last < int64(warmEvery) || !s.lastWarm.CompareAndSwap(last, now) {
		return
	}
	w, ok := s.models[0].gen.(warmer)
	if !ok || s.httpClient == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, w.warmURL(), nil)
	if err != nil {
		return
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		log.WithRequestContext(ctx).Debug("Could not warm summary connection", "error", err)
		return
	}
	_ = resp.Body.Close()
}

type attemptResult struct {
	index int
	text  string
	err   error
	took  time.Duration
}

// GenerateSummary summarises the PDF. Models are tried in order of
// preference: the next one starts as soon as the one before it fails, or
// alongside it once it has been running for its hedge delay. Every attempt
// has its own deadline, so the call returns within a bounded time even when
// a provider hangs.
//
// needed is closed by the caller once it is actually waiting for the text
// (nil means it is waiting from the start). From then on the first answer
// wins. Before that, an answer from a backup model is held back while a more
// preferred model is still working: taking the weaker summary early would
// gain nothing.
func (s *Summarizer) GenerateSummary(ctx context.Context, pdf []byte, needed <-chan struct{}) (string, error) {
	start := time.Now()
	ctxLog := log.WithRequestContext(ctx).
		WithContext("method", "GenerateSummary").
		WithContext("pdfBytes", len(pdf))

	if len(pdf) == 0 {
		return "", errors.New("empty PDF")
	}

	// Cancelling on return stops the attempts that are still running.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Buffered for every model so a late attempt never blocks on send.
	results := make(chan attemptResult, len(s.models))
	launch := func(i int) {
		m := s.models[i]
		ctxLog.Debug("Attempting to generate summary", "model", m.name)
		go func() {
			attemptStart := time.Now()
			attemptCtx, cancelAttempt := context.WithTimeout(ctx, m.timeout)
			defer cancelAttempt()
			text, err := m.gen.generate(attemptCtx, pdf)
			if err == nil {
				if text = strings.TrimSpace(text); text == "" {
					err = fmt.Errorf("no summary generated by model %s", m.name)
				}
			}
			results <- attemptResult{index: i, text: text, err: err, took: time.Since(attemptStart)}
		}()
	}

	var (
		finished  = make([]bool, len(s.models))
		held      *attemptResult // best answer so far, kept while a better model works
		neededNow = needed == nil
		lastErr   error
	)
	// betterPending reports whether a model preferred over index i is still
	// working. Models start in order, so every earlier one has been started.
	betterPending := func(i int) bool {
		for j := range i {
			if !finished[j] {
				return true
			}
		}
		return false
	}
	accept := func(r *attemptResult) (string, error) {
		ctxLog.Info("AI summary generated successfully",
			"model", s.models[r.index].name,
			"length", len(r.text),
			"attempt_ms", r.took.Milliseconds(),
			"duration_ms", time.Since(start).Milliseconds())
		return r.text, nil
	}

	launch(0)
	next, running := 1, 1
	hedge := time.NewTimer(s.models[0].hedgeAfter)
	defer hedge.Stop()
	launchNext := func() {
		launch(next)
		hedge.Reset(s.models[next].hedgeAfter)
		next++
		running++
	}

	for running > 0 {
		select {
		case r := <-results:
			running--
			finished[r.index] = true
			m := s.models[r.index]
			if r.err != nil {
				lastErr = r.err
				if ctx.Err() != nil {
					return "", fmt.Errorf("summary generation cancelled, last error: %w", lastErr)
				}
				ctxLog.Warn("Failed to generate summary with model",
					"model", m.name, "error", r.err, "attempt_ms", r.took.Milliseconds())
				if held == nil && next < len(s.models) && r.index == next-1 {
					// The newest attempt failed: fail over at once, waiting
					// would only delay the post. When an earlier one fails,
					// a newer attempt is already running and keeps its own
					// delay before the next model is added.
					launchNext()
				}
			} else if held == nil || r.index < held.index {
				held = &r
			}
			if held != nil && (neededNow || !betterPending(held.index)) {
				return accept(held)
			}
		case <-hedge.C:
			if held == nil && next < len(s.models) {
				ctxLog.Info("Summary is slow, starting the next model as well",
					"slow_model", s.models[next-1].name,
					"next_model", s.models[next].name,
					"waited_ms", time.Since(start).Milliseconds())
				launchNext()
			}
		case <-needed:
			neededNow, needed = true, nil
			if held != nil {
				return accept(held)
			}
		case <-ctx.Done():
			return "", fmt.Errorf("summary generation cancelled: %w", ctx.Err())
		}
	}
	if held != nil {
		return accept(held)
	}

	ctxLog.Error("All models failed to generate summary",
		"lastError", lastErr, "duration_ms", time.Since(start).Milliseconds())
	return "", fmt.Errorf("all models failed to generate summary, last error: %w", lastErr)
}
