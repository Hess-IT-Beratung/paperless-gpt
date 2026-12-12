package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"paperless-gpt/internal/webhook"
	"paperless-gpt/paperless/paperless_model"
	"paperless-gpt/paperless/paperless_service"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeClock is a settable time source for cooldowns.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func TestFailedDocumentCoolsDownLongerEachTime(t *testing.T) {
	clock := &fakeClock{t: time.Unix(0, 0)}
	c := cooldowns{now: clock.now}
	for i, want := range []time.Duration{time.Minute, 10 * time.Minute, time.Hour, time.Hour} {
		c.failed(7)
		if !c.cooling(7) {
			t.Fatalf("attempt %d: not cooling right after failing", i+1)
		}
		clock.t = clock.t.Add(want - time.Second)
		if !c.cooling(7) {
			t.Fatalf("attempt %d: cooldown shorter than %v", i+1, want)
		}
		clock.t = clock.t.Add(2 * time.Second)
		if c.cooling(7) {
			t.Fatalf("attempt %d: still cooling after %v; a document must never be parked for good", i+1, want)
		}
	}
}

func TestSuccessResetsTheCooldown(t *testing.T) {
	clock := &fakeClock{t: time.Unix(0, 0)}
	c := cooldowns{now: clock.now}
	c.failed(7)
	c.failed(7)
	c.succeeded(7)
	c.failed(7)
	clock.t = clock.t.Add(time.Minute + time.Second)
	if c.cooling(7) {
		t.Fatal("cooldown after a success did not start again at the shortest step")
	}
}

func TestPickSkipsCoolingDocuments(t *testing.T) {
	docs := []paperless_model.Document{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}}
	picked := pickDocuments(docs, 2, func(id int) bool { return id == 1 })
	if len(picked) != 2 || picked[0].ID != 2 || picked[1].ID != 3 {
		t.Fatalf("picked %v, want documents 2 and 3", picked)
	}
}

// recordingNotifier keeps the context Notify was called with.
type recordingNotifier struct{ ctx context.Context }

func (r *recordingNotifier) Notify(ctx context.Context, _ string, _ *paperless_model.DocumentSuggestion, _ webhook.Enrichment) {
	r.ctx = ctx
}

// fakePaperless answers what a round needs: the queue, the lists and document updates.
type fakePaperless struct {
	mu      sync.Mutex
	queue   []int // document ids the queue query returns, in order
	queries []url.Values
	patched []int
	srv     *httptest.Server
}

func newFakePaperless(t *testing.T, queue ...int) *fakePaperless {
	f := &fakePaperless{queue: queue}
	list := func(items ...map[string]any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"results": items})
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags/", list(map[string]any{"id": 2, "name": "paperless-gpt-auto"}, map[string]any{"id": 3, "name": "paperless-gpt-ocr"}, map[string]any{"id": 5, "name": "Person A"}))
	mux.HandleFunc("/api/correspondents/", list())
	mux.HandleFunc("/api/document_types/", list())
	mux.HandleFunc("/api/custom_fields/", list(map[string]any{"id": 1, "name": "auto_tagged"}, map[string]any{"id": 4, "name": "auto_tagged_llm"}))
	mux.HandleFunc("/api/documents/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == http.MethodPatch {
			var id int
			for _, part := range strings.Split(strings.Trim(r.URL.Path, "/"), "/") {
				if n, err := json.Number(part).Int64(); err == nil {
					id = int(n)
				}
			}
			f.patched = append(f.patched, id)
			w.Write([]byte(`{}`))
			return
		}
		f.queries = append(f.queries, r.URL.Query())
		var results []map[string]any
		for _, id := range f.queue {
			results = append(results, map[string]any{"id": id, "tags": []int{2}})
		}
		json.NewEncoder(w).Encode(map[string]any{"results": results})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func tagsOnly(names ...string) SuggestionFunc {
	return func(ctx context.Context, doc paperless_model.Document) (*paperless_model.DocumentSuggestion, error) {
		tags := names
		return &paperless_model.DocumentSuggestion{DocumentID: doc.ID, OriginalDocument: doc, Tags: &tags}, nil
	}
}

func TestWebhookContextOutlivesTheDocument(t *testing.T) {
	// The notifier sends in its own goroutine after processAutoTagDocument returns; a
	// context cancelled on return would abort nearly every delivery.
	f := newFakePaperless(t)
	notifier := &recordingNotifier{}
	app := &App{PaperlessClient: paperless_service.NewPaperlessClient(f.srv.URL, "token"), Notifier: notifier}

	if err := app.processAutoTagDocument(context.Background(), paperless_model.Document{ID: 7}, tagsOnly("Person A"), "paperless-gpt-auto", "auto_tagged", "model"); err != nil {
		t.Fatal(err)
	}
	if notifier.ctx == nil || notifier.ctx.Err() != nil {
		t.Fatalf("webhook context is %v after the document was processed", notifier.ctx)
	}
}

func TestDocumentWithUnresolvedTagsIsNotSaved(t *testing.T) {
	f := newFakePaperless(t)
	app := &App{PaperlessClient: paperless_service.NewPaperlessClient(f.srv.URL, "token"), Notifier: &recordingNotifier{}}
	called := false
	suggest := func(ctx context.Context, doc paperless_model.Document) (*paperless_model.DocumentSuggestion, error) {
		called = true
		return tagsOnly()(ctx, doc)
	}

	err := app.processAutoTagDocument(context.Background(), paperless_model.Document{ID: 7, UnresolvedTagIDs: []int{9}}, suggest, "paperless-gpt-auto", "auto_tagged", "model")
	if !errors.Is(err, errUnresolvedTags) || called || len(f.patched) != 0 {
		t.Fatalf("err %v, LLM called %v, saved %v; want errUnresolvedTags before any LLM call or update", err, called, f.patched)
	}
}

func TestRoundSkipsACoolingDocumentAndKeepsGoing(t *testing.T) {
	f := newFakePaperless(t, 1, 2)
	app := &App{PaperlessClient: paperless_service.NewPaperlessClient(f.srv.URL, "token"), Notifier: &recordingNotifier{}}
	failFirst := func(ctx context.Context, doc paperless_model.Document) (*paperless_model.DocumentSuggestion, error) {
		if doc.ID == 1 {
			return nil, errors.New("LLM answer did not parse")
		}
		return tagsOnly("Person A")(ctx, doc)
	}
	clock := &fakeClock{t: time.Unix(0, 0)}
	cool := cooldowns{now: clock.now}
	blacklist := []string{"paperless-gpt-ocr"}

	processed, err := app.processAutoTagDocuments(failFirst, "paperless-gpt-auto", "auto_tagged", blacklist, "model", 2, &cool)
	if processed != 1 || err == nil || !cool.cooling(1) {
		t.Fatalf("round 1: processed %d, err %v, doc 1 cooling %v; want 1 processed and doc 1 cooling", processed, err, cool.cooling(1))
	}

	f.queue = []int{1, 3} // doc 2 is done, doc 3 is new; doc 1 is still queued
	processed, err = app.processAutoTagDocuments(failFirst, "paperless-gpt-auto", "auto_tagged", blacklist, "model", 2, &cool)
	if processed != 1 || err != nil {
		t.Fatalf("round 2: processed %d, err %v; want doc 3 processed and doc 1 skipped", processed, err)
	}
	if got := f.patched; len(got) != 2 || got[0] != 2 || got[1] != 3 {
		t.Fatalf("updated documents %v, want 2 then 3", got)
	}
	q := f.queries[1]
	if q.Get("tags__id__none") != "3" {
		t.Fatalf("blacklisted tag not excluded in the queue query: %v", q)
	}
	if q.Get("page_size") != "3" {
		t.Fatalf("page_size %q, want 3: two workers plus one cooling document", q.Get("page_size"))
	}
}
