package service

import (
	"container/list"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"paperless-gpt/internal/llmhttp"
	"paperless-gpt/internal/logging"
	"paperless-gpt/internal/webhook"
	"paperless-gpt/paperless/paperless_model"
	"paperless-gpt/paperless/paperless_service"
	"strings"
	"sync"
	"time"

	"github.com/tmc/langchaingo/httputil"
	"github.com/tmc/langchaingo/llms"
	"github.com/tmc/langchaingo/llms/anthropic"
	"github.com/tmc/langchaingo/llms/ollama"
	"github.com/tmc/langchaingo/llms/openai"

	"paperless-gpt/internal/config"
)

var (

	// Logger
	log = logging.InitLogger(config.LogLevel)
)

const maxCacheSize = 100 // Define the maximum size of the cache

// CacheEntry represents a single cache entry
type CacheEntry struct {
	key   string
	value string
}

// documentNotifier is told about every processed document (webhook.Notifier).
type documentNotifier interface {
	Notify(ctx context.Context, event string, s *paperless_model.DocumentSuggestion, e webhook.Enrichment)
}

// App struct to hold dependencies and cache
type App struct {
	PaperlessClient *paperless_service.PaperlessClient
	LlmClient       llms.Model
	Notifier        documentNotifier
	cache           map[string]*list.Element
	cacheList       *list.List
	cacheMutex      sync.Mutex
	// updateMutex serialises document updates across workers and the OCR loop. Updates
	// are short next to the LLM call, so this costs little, and it keeps two updates from
	// creating the same new correspondent or document type and from loading a
	// single-worker Paperless with parallel writes.
	updateMutex sync.Mutex
}

func Start() {

	// Initialize PaperlessClient
	client := paperless_service.NewPaperlessClient(config.PaperlessBaseURL, config.PaperlessAPIToken)

	// Initialize LlmClient
	llm, err := createLLM()
	if err != nil {
		log.Fatalf("Failed to create LlmClient client: %v", err)
	}

	// Initialize App with dependencies
	app := &App{
		PaperlessClient: client,
		LlmClient:       llm,
		Notifier:        webhook.NewNotifier(),
		cache:           make(map[string]*list.Element),
		cacheList:       list.New(),
		cacheMutex:      sync.Mutex{},
	}

	log.Infof("Auto-tagging up to %d document(s) in parallel", config.AutoTagConcurrency)

	var wg sync.WaitGroup
	errorChan := make(chan error, 2) // Buffered channel to capture errors

	wg.Add(2)

	go func() {
		defer wg.Done()
		if err := handleAutoTags(app, app.generateAutoDocumentSuggestion, config.AutoTag, "auto_tagged", config.TagBlackList, config.LlmModel, config.AutoTagConcurrency); err != nil {
			errorChan <- err
		}
	}()

	go func() {
		defer wg.Done()
		if err := handleAutoTags(app, app.getOcrDocumentSuggestion, config.OcrTag, "ocr_textract", []string{}, "", 1); err != nil {
			errorChan <- err
		}
	}()

	wg.Wait()
	close(errorChan) // Close the channel after all goroutines have completed

	// Handle errors
	for err := range errorChan {
		if err != nil {
			log.Errorf("Error occurred: %v", err)
		}
	}

}

const (
	minBackoff      = 10 * time.Second
	maxBackoff      = time.Hour
	pollingInterval = 10 * time.Second
	// documentTimeout bounds the LLM call and every Paperless request made for one
	// document, so a hung request cannot stall a round forever. OCR runs under it too:
	// the Textract job itself takes no context and runs to its end, but if download plus
	// Textract outlast the limit, the update fails, the result is lost and the next
	// attempt runs (and pays for) Textract again. The limit is far above the few seconds
	// a suggestion takes so that a long scan normally fits.
	documentTimeout = 15 * time.Minute
	// queueTimeout bounds fetching the next documents from the queue.
	queueTimeout = 2 * time.Minute
	// maxQueuePage caps how many documents one round looks at, cooling ones included.
	// Each fetched document comes with its full text, so the page is kept bounded; the
	// price is that once this many of the oldest queued documents keep failing, newer
	// ones are not reached until one of them succeeds or leaves the queue.
	maxQueuePage = 100
)

// cooldownSteps is how long a document rests after its first, second and later failed
// attempts. It is always retried afterwards: a failure can be passing (credit used up,
// Paperless restarting), and a document parked for good would stay unprocessed unseen.
var cooldownSteps = []time.Duration{time.Minute, 10 * time.Minute, time.Hour}

// cooldowns tracks documents that failed recently within one queue loop. Workers call
// failed and succeeded under the round's lock; cooling and coolingCount run between
// rounds, when no worker is active.
type cooldowns struct {
	now      func() time.Time
	attempts map[int]int
	until    map[int]time.Time
	// blocked records that the last poll found only cooling documents in its page, so
	// the warning about it is logged once per stretch rather than on every poll.
	blocked bool
}

func (c *cooldowns) clock() time.Time {
	if c.now == nil {
		return time.Now()
	}
	return c.now()
}

// failed notes a failed attempt and rests the document for the next cooldown step.
func (c *cooldowns) failed(id int) time.Duration {
	if c.attempts == nil {
		c.attempts = make(map[int]int)
		c.until = make(map[int]time.Time)
	}
	c.attempts[id]++
	rest := cooldownSteps[min(c.attempts[id], len(cooldownSteps))-1]
	c.until[id] = c.clock().Add(rest)
	return rest
}

func (c *cooldowns) succeeded(id int) {
	delete(c.attempts, id)
	delete(c.until, id)
}

func (c *cooldowns) cooling(id int) bool { return c.clock().Before(c.until[id]) }

func (c *cooldowns) coolingCount() int {
	n := 0
	for id := range c.until {
		if c.cooling(id) {
			n++
		}
	}
	return n
}

// pickDocuments returns up to workers documents that are not cooling down, in queue
// order.
func pickDocuments(docs []paperless_model.Document, workers int, cooling func(int) bool) []paperless_model.Document {
	picked := make([]paperless_model.Document, 0, workers)
	for _, doc := range docs {
		if len(picked) == workers {
			break
		}
		if !cooling(doc.ID) {
			picked = append(picked, doc)
		}
	}
	return picked
}

func handleAutoTags(app *App, suggestionFunc SuggestionFunc, tagName string, customFieldName string, tagBlackList []string, llmModel string, workers int) error {
	var cool cooldowns
	backoff := minBackoff
	for {
		processedCount, err := app.processAutoTagDocuments(suggestionFunc, tagName, customFieldName, tagBlackList, llmModel, workers, &cool)
		if err != nil {
			log.Errorf("Error in handleAutoTags: %v", err)
		}
		var sleep time.Duration
		sleep, backoff = backoffAfterRound(processedCount, err, backoff)
		if sleep == maxBackoff {
			log.Warnf("Repeated errors in handleAutoTags detected. Backoff is at %v", maxBackoff)
		}
		time.Sleep(sleep)
	}
}

// backoffAfterRound returns how long to wait before the next round and the backoff for
// the round after that. Only a round that failed without processing anything backs
// off, so the other documents of a round keep going while one of them fails; the
// failing document itself rests (see cooldowns). An empty queue is polled at
// pollingInterval.
func backoffAfterRound(processed int, err error, backoff time.Duration) (sleep, next time.Duration) {
	switch {
	case processed > 0:
		return 0, minBackoff
	case err != nil:
		return backoff, min(backoff*2, maxBackoff)
	default:
		return pollingInterval, minBackoff
	}
}

// SuggestionFunc defines a function type that takes a document and returns a suggestion or error
type SuggestionFunc func(ctx context.Context, document paperless_model.Document) (*paperless_model.DocumentSuggestion, error)

// forEachConcurrently runs fn for every item with at most workers running at once and
// returns the errors of the items that failed; one failure does not stop the others.
func forEachConcurrently[T any](items []T, workers int, fn func(T) error) []error {
	if workers < 1 {
		workers = 1
	}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
		sem  = make(chan struct{}, workers)
	)
	for _, item := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func(item T) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := fn(item); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}(item)
	}
	wg.Wait()
	return errs
}

// processAutoTagDocuments handles one round of background auto-tagging: it takes up to
// workers documents from the queue and processes them in parallel. The next round
// starts only when all of them are done, so no document is handed out twice: a
// processed document has lost the queue tag by then. Documents carrying a tag from
// tagBlackList are left out by the query. Cooling documents stay in the queue, so the
// round fetches that many more and skips them.
func (app *App) processAutoTagDocuments(suggestionFunc SuggestionFunc, tagName string, customFieldName string, tagBlackList []string, llmModel string, workers int, cool *cooldowns) (int, error) {
	if workers < 1 {
		workers = 1
	}

	queueCtx, cancel := context.WithTimeout(context.Background(), queueTimeout)
	defer cancel()
	pageSize := min(workers+cool.coolingCount(), maxQueuePage)
	queued, err := app.PaperlessClient.GetDocumentsByTags(queueCtx, []string{tagName}, tagBlackList, pageSize)
	if err != nil {
		return 0, fmt.Errorf("error fetching documents with autoTag: %w", err)
	}

	documents := pickDocuments(queued, workers, cool.cooling)
	if len(documents) == 0 {
		if len(queued) == pageSize && !cool.blocked {
			log.Warnf("The %d oldest documents with tag %s are all resting after failures; documents queued after them wait until one of these succeeds or leaves the queue", pageSize, tagName)
		}
		cool.blocked = len(queued) == pageSize
		log.Debugf("No documents with tag %s to process", tagName)
		return 0, nil
	}
	cool.blocked = false

	log.Debugf("Processing %d documents with tag %s", len(documents), tagName)

	var (
		processed int
		mu        sync.Mutex
	)
	errs := forEachConcurrently(documents, workers, func(document paperless_model.Document) error {
		err := app.processAutoTagDocument(context.Background(), document, suggestionFunc, tagName, customFieldName, llmModel)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			rest := cool.failed(document.ID)
			return fmt.Errorf("%w (document %d rests for %v)", err, document.ID, rest)
		}
		processed++
		cool.succeeded(document.ID)
		return nil
	})
	if len(errs) > 0 {
		return processed, errors.Join(errs...)
	}
	return processed, nil
}

// errUnresolvedTags marks a document carrying tags whose names can't be looked up.
var errUnresolvedTags = errors.New("document has tags whose names cannot be looked up (not visible to this API user, or a name shared by several tags); saving it would remove them")

// processAutoTagDocument generates and applies the suggestion for one document.
func (app *App) processAutoTagDocument(ctx context.Context, document paperless_model.Document, suggestionFunc SuggestionFunc, tagName string, customFieldName string, llmModel string) error {
	if len(document.UnresolvedTagIDs) > 0 {
		return fmt.Errorf("document %d, tag ids %v: %w", document.ID, document.UnresolvedTagIDs, errUnresolvedTags)
	}

	ctx, cancel := context.WithTimeout(ctx, documentTimeout)
	defer cancel()

	suggestion, err := suggestionFunc(ctx, document)
	if err != nil {
		return fmt.Errorf("error generating suggestion for document %d: %w", document.ID, err)
	}

	*suggestion.Tags = paperless_service.RemoveTagFromList(*suggestion.Tags, tagName)

	// Update document with suggestion
	app.updateMutex.Lock()
	err = app.PaperlessClient.UpdateDocument(ctx, *suggestion, customFieldName, llmModel)
	app.updateMutex.Unlock()
	if err != nil {
		return fmt.Errorf("error updating document %d: %w", document.ID, err)
	}

	enrichment := webhook.Enrichment{}
	if suggestion.Summary != nil {
		enrichment.Summary = *suggestion.Summary
	}
	if suggestion.Urgency != nil {
		enrichment.Urgency = strings.ToLower(strings.TrimSpace(*suggestion.Urgency))
	}
	if suggestion.ActionRequired != nil {
		enrichment.ActionRequired = *suggestion.ActionRequired
	}
	if suggestion.ActionDescription != nil {
		enrichment.ActionDescription = *suggestion.ActionDescription
	}
	// The notifier sends in its own goroutine after this returns, when ctx is cancelled.
	app.Notifier.Notify(context.WithoutCancel(ctx), customFieldName, suggestion, enrichment)

	return nil
}

// createLLM creates the appropriate LlmClient client based on the provider
func createLLM() (llms.Model, error) {
	switch strings.ToLower(config.LlmProvider) {
	case "openai":
		if config.OpenaiAPIKey == "" {
			return nil, fmt.Errorf("OpenAI API key is not set")
		}
		return openai.New(
			openai.WithModel(config.LlmModel),
			openai.WithToken(config.OpenaiAPIKey),
		)
	case "anthropic":
		if config.AnthropicAPIKey == "" {
			return nil, fmt.Errorf("Anthropic API key is not set")
		}
		return anthropic.New(
			anthropic.WithModel(config.LlmModel),
			anthropic.WithToken(config.AnthropicAPIKey),
			anthropic.WithHTTPClient(llmhttp.NewSamplingParamsFilter(httputil.DefaultClient)),
		)
	case "ollama":
		host := os.Getenv("OLLAMA_HOST")
		if host == "" {
			host = "http://127.0.0.1:11434"
		}
		return ollama.New(
			ollama.WithModel(config.LlmModel),
			ollama.WithServerURL(host),
		)
	default:
		return nil, fmt.Errorf("unsupported LlmClient provider: %s", config.LlmProvider)
	}
}
