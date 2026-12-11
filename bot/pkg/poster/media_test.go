package poster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bot/pkg/utils"

	"github.com/tirthpatell/threads-go"
)

// fakeThreads is a minimal Threads Graph API: containers are FINISHED at once
// unless told otherwise, and it records carousel item containers and
// published posts.
type fakeThreads struct {
	mu          sync.Mutex
	nextID      atomic.Int64
	itemImages  map[string]string // carousel item container ID -> image URL
	carousels   [][]string        // children of each carousel container, in creation order
	publishes   int
	replyTo     []string        // reply_to_id of each created parent container
	singleImage []string        // image_url of each single-image (non-carousel-item) container
	failOnce    map[string]bool // carousel item image URLs whose first create fails

	// inProgressPolls is how many status checks of a carousel item container
	// answer IN_PROGRESS before it turns FINISHED.
	inProgressPolls int
	statusPolls     map[string]int  // status checks seen per container
	errorOnce       map[string]bool // carousel item image URLs whose first container ends in ERROR
	errored         map[string]bool // containers that report ERROR

	// createDelay keeps each carousel item create open for a while, and
	// maxCreating records how many were open at once.
	createDelay time.Duration
	creating    atomic.Int32
	maxCreating atomic.Int32
}

func (f *fakeThreads) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	id := func(prefix string) string { return fmt.Sprintf("%s%d", prefix, f.nextID.Add(1)) }
	if f.createDelay > 0 && r.Method == http.MethodPost && r.Form.Get("is_carousel_item") == "true" {
		n := f.creating.Add(1)
		for {
			seen := f.maxCreating.Load()
			if n <= seen || f.maxCreating.CompareAndSwap(seen, n) {
				break
			}
		}
		time.Sleep(f.createDelay)
		f.creating.Add(-1)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")

	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/threads_publish"):
		f.publishes++
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id("post")})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/threads"):
		cid := id("c")
		switch {
		case r.Form.Get("is_carousel_item") == "true":
			if img := r.Form.Get("image_url"); f.failOnce[img] {
				delete(f.failOnce, img)
				http.Error(w, `{"error":{"message":"boom","code":1}}`, http.StatusBadRequest)
				return
			}
			f.itemImages[cid] = r.Form.Get("image_url")
			if img := r.Form.Get("image_url"); f.errorOnce[img] {
				delete(f.errorOnce, img)
				f.errored[cid] = true
			}
		case r.Form.Get("media_type") == "CAROUSEL":
			f.carousels = append(f.carousels, strings.Split(r.Form.Get("children"), ","))
			f.replyTo = append(f.replyTo, r.Form.Get("reply_to_id"))
		default:
			f.singleImage = append(f.singleImage, r.Form.Get("image_url"))
			f.replyTo = append(f.replyTo, r.Form.Get("reply_to_id"))
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": cid})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/c"):
		cid := strings.TrimPrefix(r.URL.Path, "/")
		f.statusPolls[cid]++
		status := "FINISHED"
		switch _, isItem := f.itemImages[cid]; {
		case f.errored[cid]:
			status = "ERROR"
		case isItem && f.statusPolls[cid] <= f.inProgressPolls:
			status = "IN_PROGRESS"
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": cid, "status": status})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/post"):
		_ = json.NewEncoder(w).Encode(map[string]string{"id": strings.TrimPrefix(r.URL.Path, "/")})
	default:
		http.Error(w, `{"error":{"message":"unexpected `+r.Method+" "+r.URL.Path+`"}}`, http.StatusNotFound)
	}
}

// fakePicsur uses the uploaded bytes as the image ID.
func fakePicsur(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _, err := r.FormFile("image")
		if err != nil {
			t.Errorf("picsur: %v", err)
			return
		}
		buf := make([]byte, 64)
		n, _ := f.Read(buf)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]string{"id": string(buf[:n])}})
	}))
}

func newTestPoster(t *testing.T) (*Poster, *fakeThreads) {
	ft := &fakeThreads{
		itemImages: map[string]string{}, failOnce: map[string]bool{},
		statusPolls: map[string]int{}, errorOnce: map[string]bool{}, errored: map[string]bool{},
	}
	threadsSrv := httptest.NewServer(ft)
	t.Cleanup(threadsSrv.Close)
	picsurSrv := fakePicsur(t)
	t.Cleanup(picsurSrv.Close)

	client, err := threads.NewClient(&threads.Config{
		ClientID: "id", ClientSecret: "secret", RedirectURI: "https://example.com/cb",
		BaseURL: threadsSrv.URL, HTTPTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SetTokenInfo(&threads.TokenInfo{
		AccessToken: "tok", TokenType: "Bearer", UserID: "user",
		ExpiresAt: time.Now().Add(24 * time.Hour), CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	return &Poster{ThreadsClient: client, PicsurClient: utils.New("key", "https://picsur.example.com", picsurSrv.URL)}, ft
}

// emitAll emits images concurrently and in reverse order.
func emitAll(n int) func(context.Context, func(int, []byte) error) error {
	return func(_ context.Context, emit func(int, []byte) error) error {
		var wg sync.WaitGroup
		for i := n - 1; i >= 0; i-- {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = emit(i, []byte(fmt.Sprintf("img%d", i)))
			}()
		}
		wg.Wait()
		return nil
	}
}

func TestPrepareMediaAndPost(t *testing.T) {
	// 21 images: a 20-image carousel root plus a single-image reply, which
	// must not get a carousel item container.
	const n = 21
	p, ft := newTestPoster(t)
	ctx := context.Background()

	media, err := p.PrepareMedia(ctx, n, emitAll(n))
	if err != nil {
		t.Fatalf("PrepareMedia: %v", err)
	}
	for i := range n {
		if want := fmt.Sprintf("https://picsur.example.com/i/img%d.png", i); media.urls[i] != want {
			t.Errorf("urls[%d] = %q, want %q", i, media.urls[i], want)
		}
		if got := ft.itemImages[media.containers[i]]; (i < 20) != (got == media.urls[i]) {
			t.Errorf("image %d: container %q has image %q", i, media.containers[i], got)
		}
	}
	if len(ft.itemImages) != 20 {
		t.Errorf("created %d carousel item containers, want 20", len(ft.itemImages))
	}

	if err := p.Post(ctx, media, "Doc 1", time.Now(), "https://sho.rt/x", "summary"); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if len(ft.carousels) != 1 || strings.Join(ft.carousels[0], ",") != strings.Join(media.containers[:20], ",") {
		t.Errorf("carousel children = %v, want %v", ft.carousels, media.containers[:20])
	}
	if len(ft.singleImage) != 1 || ft.singleImage[0] != media.urls[20] {
		t.Errorf("single image posts = %v, want [%s]", ft.singleImage, media.urls[20])
	}
	if ft.publishes != 2 || ft.replyTo[0] != "" || ft.replyTo[1] == "" {
		t.Errorf("publishes = %d, reply_to = %q; want root then a reply", ft.publishes, ft.replyTo)
	}
}

func TestPrepareMediaMissingImage(t *testing.T) {
	p, _ := newTestPoster(t)
	_, err := p.PrepareMedia(context.Background(), 3, func(_ context.Context, emit func(int, []byte) error) error {
		_ = emit(0, []byte("a"))
		return emit(2, []byte("c"))
	})
	if err == nil {
		t.Fatal("expected an error when an image is never emitted")
	}
}

// A container that fails to create while staging must not fail the document;
// it is created when its chunk is posted.
func TestContainerFailureRetriedAtPost(t *testing.T) {
	const n = 41 // chunks of 20, 20, 1
	p, ft := newTestPoster(t)
	ctx := context.Background()
	ft.failOnce["https://picsur.example.com/i/img25.png"] = true

	media, err := p.PrepareMedia(ctx, n, emitAll(n))
	if err != nil {
		t.Fatalf("PrepareMedia: %v", err)
	}
	if media.containers[25] != "" {
		t.Fatalf("container 25 = %q, want none after failed create", media.containers[25])
	}
	if err := p.Post(ctx, media, "Doc 1", time.Now(), "", ""); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if len(ft.carousels) != 2 || ft.itemImages[ft.carousels[1][5]] != media.urls[25] {
		t.Errorf("second carousel child 6 = %q, want a container for %s", ft.carousels, media.urls[25])
	}
	if ft.publishes != 3 {
		t.Errorf("publishes = %d, want 3", ft.publishes)
	}
}

// fastContainerPolls makes the pauses between container status checks short
// for the duration of a test.
func fastContainerPolls(t *testing.T) {
	old := containerPollWaits
	containerPollWaits = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { containerPollWaits = old })
}

// Staging only finishes once Threads has processed every carousel item, so
// the carousel can be created without waiting on them.
func TestPrepareMediaWaitsForContainers(t *testing.T) {
	fastContainerPolls(t)
	const n = 6
	p, ft := newTestPoster(t)
	ft.inProgressPolls = 2

	media, err := p.PrepareMedia(context.Background(), n, emitAll(n))
	if err != nil {
		t.Fatalf("PrepareMedia: %v", err)
	}
	ft.mu.Lock()
	defer ft.mu.Unlock()
	for i, id := range media.containers {
		if id == "" {
			t.Fatalf("image %d has no container", i)
		}
		// Two IN_PROGRESS answers, then the FINISHED one that ends the wait
		if got := ft.statusPolls[id]; got != 3 {
			t.Errorf("container %s was checked %d times, want 3", id, got)
		}
	}
}

// A container still processing after the last check is kept: the library
// waits for it again when the carousel is posted.
func TestPrepareMediaKeepsSlowContainers(t *testing.T) {
	fastContainerPolls(t)
	p, ft := newTestPoster(t)
	ft.inProgressPolls = len(containerPollWaits) + 1 // FINISHED only after staging gave up

	media, err := p.PrepareMedia(context.Background(), 2, emitAll(2))
	if err != nil {
		t.Fatalf("PrepareMedia: %v", err)
	}
	for i, id := range media.containers {
		if id == "" {
			t.Errorf("image %d lost its container although Threads did not reject it", i)
		}
	}
	if err := p.Post(context.Background(), media, "Doc", time.Now(), "", ""); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if ft.publishes != 1 {
		t.Errorf("publishes = %d, want 1", ft.publishes)
	}
}

// A container Threads rejects while staging is dropped and created again
// when its chunk is posted, instead of failing the whole carousel.
func TestRejectedContainerRecreatedAtPost(t *testing.T) {
	fastContainerPolls(t)
	const n = 4
	p, ft := newTestPoster(t)
	ctx := context.Background()
	ft.errorOnce["https://picsur.example.com/i/img2.png"] = true

	media, err := p.PrepareMedia(ctx, n, emitAll(n))
	if err != nil {
		t.Fatalf("PrepareMedia: %v", err)
	}
	if media.containers[2] != "" {
		t.Fatalf("container 2 = %q, want none after Threads rejected it", media.containers[2])
	}
	if err := p.Post(ctx, media, "Doc", time.Now(), "", ""); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if len(ft.carousels) != 1 || len(ft.carousels[0]) != n {
		t.Fatalf("carousels = %v, want one with %d children", ft.carousels, n)
	}
	child := ft.carousels[0][2]
	if ft.errored[child] || ft.itemImages[child] != media.urls[2] {
		t.Errorf("carousel child 3 = %q (image %q, rejected %v); want a fresh container for %s",
			child, ft.itemImages[child], ft.errored[child], media.urls[2])
	}
}

// A whole carousel's worth of images is staged in one round: creating a
// container takes Threads about 4 s however many are created together, so
// rounds of 5 used to cost a 20-page document three extra rounds.
func TestPrepareMediaStagesAChunkAtOnce(t *testing.T) {
	const n = maxImagesPerPost
	p, ft := newTestPoster(t)
	ft.createDelay = 150 * time.Millisecond

	if _, err := p.PrepareMedia(context.Background(), n, emitAll(n)); err != nil {
		t.Fatalf("PrepareMedia: %v", err)
	}
	if got := int(ft.maxCreating.Load()); got != n {
		t.Errorf("%d containers were being created at once, want all %d", got, n)
	}
}

// Container creation is capped across documents.
func TestContainerCreatesAreCapped(t *testing.T) {
	const n = maxImagesPerPost
	p, ft := newTestPoster(t)
	ft.createDelay = 100 * time.Millisecond

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if _, err := p.PrepareMedia(context.Background(), n, emitAll(n)); err != nil {
				t.Errorf("PrepareMedia: %v", err)
			}
		})
	}
	wg.Wait()
	if got := int(ft.maxCreating.Load()); got > maxContainerCreates || got <= n {
		t.Errorf("%d containers were being created at once; want more than one document's %d but at most %d", got, n, maxContainerCreates)
	}
}

// slowContainerPolls makes Threads keep every carousel item IN_PROGRESS and
// the pauses between status checks long, so staging is still waiting when
// the test interferes.
func slowContainerPolls(t *testing.T, ft *fakeThreads) {
	old := containerPollWaits
	containerPollWaits = []time.Duration{3 * time.Second, 3 * time.Second}
	t.Cleanup(func() { containerPollWaits = old })
	ft.inProgressPolls = 1000
}

// When rendering fails on its own, the document is dropped: PrepareMedia must
// report the render error (not the errors of the work it then stops) and not
// sit out the container checks of the pages that were already emitted.
func TestPrepareMediaRenderFailureStopsStaging(t *testing.T) {
	errRender := errors.New("page 4 is broken")
	// 0: the emitted pages are still uploading when rendering fails;
	// 200 ms: they are waiting on Threads by then.
	for _, pause := range []time.Duration{0, 200 * time.Millisecond} {
		p, ft := newTestPoster(t)
		slowContainerPolls(t, ft)

		start := time.Now()
		_, err := p.PrepareMedia(context.Background(), 4, func(_ context.Context, emit func(int, []byte) error) error {
			for i := range 3 {
				_ = emit(i, fmt.Appendf(nil, "img%d", i))
			}
			time.Sleep(pause)
			return errRender
		})
		if !errors.Is(err, errRender) {
			t.Errorf("pause %v: err = %v, want the render error", pause, err)
		}
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("pause %v: took %v; staging of the emitted pages was not stopped", pause, took)
		}
	}
}

// A caller that cancels while the pages wait on Threads must get an error,
// not media that looks ready to post.
func TestPrepareMediaCancelledWhileStaging(t *testing.T) {
	p, ft := newTestPoster(t)
	slowContainerPolls(t, ft)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)

	media, err := p.PrepareMedia(ctx, 3, emitAll(3))
	if !errors.Is(err, context.Canceled) || media != nil {
		t.Errorf("PrepareMedia = %v, %v; want nil media and a cancellation error", media, err)
	}
}
