package paperless_service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

// fakePaperless answers the few endpoints these tests need and counts list fetches.
type fakePaperless struct {
	correspondentFetches atomic.Int32
	documentQuery        atomic.Value
}

func (f *fakePaperless) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags/", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{"id": 2, "name": "paperless-gpt-auto"}, {"id": 5, "name": "Person A"}}})
	})
	mux.HandleFunc("/api/documents/", func(w http.ResponseWriter, r *http.Request) {
		f.documentQuery.Store(r.URL.Query())
		json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{"id": 7, "title": "t", "tags": []int{2, 5}, "correspondent": 19, "document_type": nil}}})
	})
	mux.HandleFunc("/api/correspondents/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": 99})
			return
		}
		f.correspondentFetches.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{"id": 19, "name": "Musterfirma"}}})
	})
	return mux
}

func TestQueueIsFoundByTagIDNotFullTextSearch(t *testing.T) {
	f := &fakePaperless{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()

	docs, err := NewPaperlessClient(srv.URL, "token").GetDocumentsByTags(context.Background(), []string{"paperless-gpt-auto"}, nil, 3)
	if err != nil {
		t.Fatal(err)
	}
	q := f.documentQuery.Load().(url.Values)
	if got := q["tags__id__all"]; len(got) != 1 || got[0] != "2" {
		t.Fatalf("tags__id__all = %v, want [2]", got)
	}
	if _, ok := q["query"]; ok {
		t.Fatalf("still uses the full-text search: %v", q)
	}
	if q["page_size"][0] != "3" {
		t.Fatalf("page_size = %v, want 3", q["page_size"])
	}
	if len(docs) != 1 || docs[0].ID != 7 || docs[0].CorrespondentID != 19 {
		t.Fatalf("docs = %+v", docs)
	}
}

func TestUnknownQueueTagFindsNothing(t *testing.T) {
	f := &fakePaperless{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()

	docs, err := NewPaperlessClient(srv.URL, "token").GetDocumentsByTags(context.Background(), []string{"no-such-tag"}, nil, 1)
	if err != nil || len(docs) != 0 {
		t.Fatalf("docs = %v, err = %v; want none", docs, err)
	}
	if f.documentQuery.Load() != nil {
		t.Fatal("asked Paperless for documents although the tag does not exist")
	}
}

func TestListsAreFetchedOnceAndRefreshedAfterCreating(t *testing.T) {
	f := &fakePaperless{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	c := NewPaperlessClient(srv.URL, "token")
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if _, err := c.GetAllCorrespondents(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.correspondentFetches.Load(); n != 1 {
		t.Fatalf("fetched the correspondent list %d times, want 1", n)
	}

	got, _ := c.GetAllCorrespondents(ctx)
	got["Mutated by a caller"] = 1
	if again, _ := c.GetAllCorrespondents(ctx); len(again) != 1 {
		t.Fatalf("a caller's change leaked into the cache: %v", again)
	}

	if _, err := c.CreateCorrespondent(ctx, instantiateCorrespondent("Neu")); err != nil {
		t.Fatal(err)
	}
	c.GetAllCorrespondents(ctx)
	if n := f.correspondentFetches.Load(); n != 2 {
		t.Fatalf("list not refreshed after creating a correspondent: %d fetches, want 2", n)
	}
}

// tagServer serves a document carrying tag 9 and a tag list that learns tag 9 only
// from the knownAfter-th fetch on (0 = never).
func tagServer(t *testing.T, knownAfter int32, tagFetches *atomic.Int32) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags/", func(w http.ResponseWriter, r *http.Request) {
		n := tagFetches.Add(1)
		tags := []map[string]any{{"id": 2, "name": "paperless-gpt-auto"}}
		if knownAfter > 0 && n >= knownAfter {
			tags = append(tags, map[string]any{"id": 9, "name": "Steuer 2026"})
		}
		json.NewEncoder(w).Encode(map[string]any{"results": tags})
	})
	mux.HandleFunc("/api/documents/", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{"id": 7, "tags": []int{2, 9}}}})
	})
	return httptest.NewServer(mux)
}

func TestTagUnknownToTheCachedListIsLookedUpAgain(t *testing.T) {
	var fetches atomic.Int32
	srv := tagServer(t, 2, &fetches)
	defer srv.Close()
	c := NewPaperlessClient(srv.URL, "token")
	c.GetAllTags(context.Background()) // fills the cache without tag 9

	docs, err := c.GetDocumentsByTags(context.Background(), []string{"paperless-gpt-auto"}, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := docs[0].Tags; len(got) != 2 || got[1] != "Steuer 2026" {
		t.Fatalf("tags = %q, want the new tag resolved after a refetch", got)
	}
	if n := fetches.Load(); n != 2 {
		t.Fatalf("tag list fetched %d times, want 2: the cached one and one refetch", n)
	}
}

func TestTagThatStaysUnknownIsReportedOnTheDocument(t *testing.T) {
	// A tag the API user can't see stays unresolvable. The document must say so, so it is
	// not saved without that tag, and it must not hide the other documents in the queue.
	var fetches atomic.Int32
	srv := tagServer(t, 0, &fetches)
	defer srv.Close()

	docs, err := NewPaperlessClient(srv.URL, "token").GetDocumentsByTags(context.Background(), []string{"paperless-gpt-auto"}, nil, 1)
	if err != nil {
		t.Fatalf("one document's unknown tag failed the whole queue: %v", err)
	}
	if got := docs[0].UnresolvedTagIDs; len(got) != 1 || got[0] != 9 {
		t.Fatalf("UnresolvedTagIDs = %v, want [9]", got)
	}
	if got := docs[0].Tags; len(got) != 1 || got[0] != "paperless-gpt-auto" {
		t.Fatalf("Tags = %q, want only the resolvable tag", got)
	}
}

func TestFirstWarningForATagIsReportedOnce(t *testing.T) {
	c := NewPaperlessClient("http://example.invalid", "token")
	if !c.firstWarningFor("no-such-tag") || c.firstWarningFor("no-such-tag") {
		t.Fatal("want true for the first warning about a tag and false afterwards")
	}
}

func TestForgetDuringAFetchKeepsTheStaleListOut(t *testing.T) {
	var c listCache
	release := make(chan struct{})
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.cached(context.Background(), "k", func(context.Context) (map[string]int, error) {
			close(started)
			<-release
			return map[string]int{"old": 1}, nil
		})
	}()
	<-started
	c.forget("k") // something was created while the old list was in flight
	close(release)
	<-done // the old fetch has finished and tried to store its list

	got, _ := c.cached(context.Background(), "k", func(context.Context) (map[string]int, error) {
		return map[string]int{"old": 1, "new": 2}, nil
	})
	if got["new"] != 2 {
		t.Fatal("the list fetched before forget was kept in the cache")
	}
}

func TestFailedCreateFindsANameCreatedElsewhere(t *testing.T) {
	// A name created by hand in Paperless within the cache TTL makes the create fail on
	// the unique name; the fresh list then has it.
	var listFetches atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/correspondents/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"name":["already exists"]}`))
			return
		}
		res := []map[string]any{{"id": 19, "name": "Musterfirma"}}
		if listFetches.Add(1) > 1 {
			res = append(res, map[string]any{"id": 42, "name": "Neu"})
		}
		json.NewEncoder(w).Encode(map[string]any{"results": res})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := NewPaperlessClient(srv.URL, "token")
	c.GetAllCorrespondents(context.Background())

	id, err := getSuggestedCorrespondent(context.Background(), "Neu", c)
	if err != nil || id == nil || *id != 42 {
		t.Fatalf("id = %v, err = %v; want 42 from the refetched list", id, err)
	}
}

func TestExcludedTagsAreFilteredInTheQuery(t *testing.T) {
	f := &fakePaperless{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()

	_, err := NewPaperlessClient(srv.URL, "token").GetDocumentsByTags(context.Background(), []string{"paperless-gpt-auto"}, []string{"Person A", "no-such-tag"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	q := f.documentQuery.Load().(url.Values)
	if q.Get("tags__id__none") != "5" {
		t.Fatalf("tags__id__none = %q, want 5 (an excluded tag that does not exist is ignored)", q.Get("tags__id__none"))
	}
}

func TestTagListIsFetchedAgainAtMostOncePerQueueFetch(t *testing.T) {
	// Several documents with a tag the API user can't see must not each throw the
	// cached list away.
	var fetches atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags/", func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{"id": 2, "name": "paperless-gpt-auto"}}})
	})
	mux.HandleFunc("/api/documents/", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{"id": 7, "tags": []int{2, 9}}, {"id": 8, "tags": []int{2, 9}}, {"id": 9, "tags": []int{2, 9}}}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	docs, err := NewPaperlessClient(srv.URL, "token").GetDocumentsByTags(context.Background(), []string{"paperless-gpt-auto"}, nil, 3)
	if err != nil || len(docs) != 3 {
		t.Fatalf("docs %d, err %v", len(docs), err)
	}
	if n := fetches.Load(); n != 2 {
		t.Fatalf("tag list fetched %d times, want 2: the cached one and one refetch for all documents", n)
	}
	for _, d := range docs {
		if len(d.UnresolvedTagIDs) != 1 {
			t.Fatalf("document %d: UnresolvedTagIDs = %v", d.ID, d.UnresolvedTagIDs)
		}
	}
}

func TestCurrentNamesComeFromTheirOwnListAndRefetchOnce(t *testing.T) {
	// The correspondent was created after the first list fetch; correspondents and
	// document types share id 5, so a mixed-up list would give the wrong name.
	var correspondentFetches, typeFetches atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/correspondents/", func(w http.ResponseWriter, r *http.Request) {
		results := []map[string]any{{"id": 4, "name": "Musterfirma"}}
		if correspondentFetches.Add(1) > 1 {
			results = append(results, map[string]any{"id": 5, "name": "Neue Firma"})
		}
		json.NewEncoder(w).Encode(map[string]any{"results": results})
	})
	mux.HandleFunc("/api/document_types/", func(w http.ResponseWriter, r *http.Request) {
		typeFetches.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{"id": 5, "name": "Beispieltyp"}}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewPaperlessClient(srv.URL, "token")
	ctx := context.Background()

	if _, err := client.GetAllCorrespondents(ctx); err != nil {
		t.Fatal(err)
	}
	if name, err := client.CorrespondentName(ctx, 5); err != nil || name != "Neue Firma" {
		t.Fatalf("CorrespondentName(5) = %q, %v; want the correspondent created after the cached fetch", name, err)
	}
	if name, err := client.DocumentTypeName(ctx, 5); err != nil || name != "Beispieltyp" {
		t.Fatalf("DocumentTypeName(5) = %q, %v", name, err)
	}
	if n := correspondentFetches.Load(); n != 2 {
		t.Fatalf("%d correspondent fetches, want 2 (cached, then one refetch)", n)
	}

	if name, err := client.CorrespondentName(ctx, 99); err != nil || name != "" {
		t.Fatalf("CorrespondentName(99) = %q, %v; want empty for an id that doesn't exist", name, err)
	}
	if n := correspondentFetches.Load(); n != 3 {
		t.Fatalf("%d correspondent fetches, want exactly one more for the unknown id", n)
	}
	if name, err := client.CorrespondentName(ctx, 0); err != nil || name != "" || correspondentFetches.Load() != 3 {
		t.Fatalf("CorrespondentName(0) = %q, %v; want empty without a fetch", name, err)
	}
	if n := typeFetches.Load(); n != 1 {
		t.Fatalf("%d document type fetches, want 1", n)
	}
}
