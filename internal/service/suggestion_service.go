package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"paperless-gpt/internal/config"
	"paperless-gpt/internal/llmtext"
	"paperless-gpt/internal/ocr"
	"paperless-gpt/internal/prompt"
	"paperless-gpt/paperless/paperless_model"
	paperless_service "paperless-gpt/paperless/paperless_service"
	"sort"
	"strings"

	"github.com/tmc/langchaingo/llms"
)

// jsonPromptData is the data the JSON prompt template is rendered with.
//
// CurrentCorrespondent and CurrentDocumentType are what the document carries in
// Paperless right now (empty when it has none), so a template can tell the model to
// keep them unless the content contradicts them. They differ per document, so a
// template must place them after {{.Content}}: everything in front of the content is
// sent as the cached prompt prefix.
func jsonPromptData(language, content string, availableTags, availableCorrespondents, correspondentBlackList,
	tagBlackList, availableDocumentTypeNames []string, doc paperless_model.Document) map[string]interface{} {
	return map[string]interface{}{
		"Language":                 language,
		"AvailableTags":            availableTags,
		"AvailableCorrespondents":  availableCorrespondents,
		"BlackList":                correspondentBlackList,
		"BlackListTags":            tagBlackList,
		"Content":                  content,
		"AvailableDocumentTypes":   availableDocumentTypeNames,
		"PromptPreamble":           config.PromptPreamble,
		"TitleExplanation":         config.TitleExplanation,
		"TagsExplanation":          config.TagsExplanation,
		"DocumentTypeExplanation":  config.DocumentTypeExplanation,
		"CorrespondentExplanation": config.CorrespondentExplanation,
		"PromptPostamble":          config.PromptPostamble,
		"CurrentCorrespondent":     doc.CorrespondentName,
		"CurrentDocumentType":      doc.DocumentTypeName,
	}
}

// resolveCurrentNames sets doc's CorrespondentName and DocumentTypeName from its ids.
func (app *App) resolveCurrentNames(ctx context.Context, doc *paperless_model.Document) error {
	var err error
	doc.CorrespondentName, err = app.PaperlessClient.CorrespondentName(ctx, doc.CorrespondentID)
	if err != nil {
		return fmt.Errorf("failed to look up the current correspondent: %v", err)
	}
	doc.DocumentTypeName, err = app.PaperlessClient.DocumentTypeName(ctx, doc.DocumentTypeID)
	if err != nil {
		return fmt.Errorf("failed to look up the current document type: %v", err)
	}
	// Without a name the prompt has no current value to keep, so the model may replace it.
	if doc.CorrespondentID != 0 && doc.CorrespondentName == "" {
		log.Warnf("Document %d: correspondent %d not found; the model is not told to keep it", doc.ID, doc.CorrespondentID)
	}
	if doc.DocumentTypeID != 0 && doc.DocumentTypeName == "" {
		log.Warnf("Document %d: document type %d not found; the model is not told to keep it", doc.ID, doc.DocumentTypeID)
	}
	return nil
}

// getSuggestedJson generates a suggested json for a document using the LlmClient
// emptyContentMarker prefixes the title of a document that has no text.
const emptyContentMarker = "ERROR: "

func (app *App) getSuggestedJson(ctx context.Context, content string, availableTags []string, availableCorrespondents []string, correspondentBlackList []string, tagBlackList []string, availableDocumentTypeNames []string, originalDocument paperless_model.Document) (*paperless_model.DocumentSuggestion, error) {
	if strings.TrimSpace(content) == "" {
		log.Warnf("Empty content for document %d", originalDocument.ID)
		// The marker shows that the document has no text to work with. It is added only
		// once, so that processing such a document again leaves its title unchanged.
		title := originalDocument.Title
		if !strings.HasPrefix(title, emptyContentMarker) {
			title = emptyContentMarker + title
		}
		return &paperless_model.DocumentSuggestion{
			DocumentID:       originalDocument.ID,
			OriginalDocument: originalDocument,
			Title:            &title,
			Tags:             &[]string{},
		}, nil
	}

	likelyLanguage := config.GetLikelyLanguage()

	var promptBuffer bytes.Buffer
	err := config.JsonPrompt.Execute(&promptBuffer, jsonPromptData(likelyLanguage, content, availableTags,
		availableCorrespondents, correspondentBlackList, tagBlackList, availableDocumentTypeNames, originalDocument))
	if err != nil {
		return nil, fmt.Errorf("error executing json template: %v", err)
	}

	prompt := promptBuffer.String()
	log.Debugf("Json suggestion prompt: %s", prompt)

	// Check cache
	app.cacheMutex.Lock()
	if element, found := app.cache[prompt]; found {
		app.cacheList.MoveToFront(element)
		app.cacheMutex.Unlock()
		log.Warnf("Cache hit for prompt of document %d", originalDocument.ID)
		return unmarshalSuggestion(element.Value.(*CacheEntry).value, originalDocument)
	} else {
		log.Debugf("Cache miss for prompt of document %d", originalDocument.ID)
	}
	app.cacheMutex.Unlock()

	// Generate content
	completion, err := app.LlmClient.GenerateContent(ctx, []llms.MessageContent{
		{
			Parts: promptParts(prompt, content),
			Role:  llms.ChatMessageTypeHuman,
		},
	}, generateOptions()...)
	if err != nil {
		return nil, fmt.Errorf("error getting response from LlmClient: %v", err)
	}
	logUsage(originalDocument.ID, completion)

	jsonStr := llmtext.Text(completion)
	log.Infof("Json suggestion for document %d: %s", originalDocument.ID, jsonStr)

	suggestion, err := unmarshalSuggestion(jsonStr, originalDocument)
	if err != nil {
		// Not cached: a cached unusable answer would fail this document on every retry.
		return nil, err
	}

	// Store in cache
	app.cacheMutex.Lock()
	if app.cacheList.Len() >= maxCacheSize {
		// Evict the least recently used entry
		evictElement := app.cacheList.Back()
		if evictElement != nil {
			app.cacheList.Remove(evictElement)
			delete(app.cache, evictElement.Value.(*CacheEntry).key)
		}
	}
	newEntry := &CacheEntry{key: prompt, value: jsonStr}
	element := app.cacheList.PushFront(newEntry)
	app.cache[prompt] = element
	log.Debugf("Added prompt to cache of document %d", originalDocument.ID)
	app.cacheMutex.Unlock()

	return suggestion, nil
}

func unmarshalSuggestion(jsonStr string, originalDocument paperless_model.Document) (*paperless_model.DocumentSuggestion, error) {

	jsonStr = strings.TrimSpace(jsonStr)
	if jsonStr == "" {
		return nil, fmt.Errorf("error: json string is empty or blank")
	}

	jsonStr, err := llmtext.LastJSONObject(jsonStr)
	if err != nil {
		return nil, fmt.Errorf("error extracting json: %v", err)
	}

	var suggestion paperless_model.DocumentSuggestion
	err = json.Unmarshal([]byte(jsonStr), &suggestion)
	if err != nil {
		return nil, fmt.Errorf("error unmarshaling json: %v", err)
	}
	suggestion.DocumentID = originalDocument.ID
	suggestion.OriginalDocument = originalDocument

	if suggestion.Tags == nil {
		suggestion.Tags = &[]string{}
	}

	return &suggestion, nil
}

func (app *App) getOcrDocumentSuggestion(ctx context.Context, doc paperless_model.Document) (*paperless_model.DocumentSuggestion, error) {
	var suggestion paperless_model.DocumentSuggestion
	//
	//// Fetch all available tags from paperless-ngx
	//allAvailableTagIDMap, err := app.PaperlessClient.GetAllTags(ctx)
	//if err != nil {
	//	return nil, fmt.Errorf("failed to fetch available tags: %v", err)
	//}
	//
	//// create a second map and flip the keys and values
	//allAvailableTagNameMap := make([]string, 0, len(allAvailableTagIDMap))
	//for tagName := range allAvailableTagIDMap {
	//	allAvailableTagNameMap = append(allAvailableTagNameMap, tagName)
	//}
	//
	//var existingDocumentTagNames []string = make([]string, len(doc.Tags))
	//for i, tagIDString := range doc.Tags {
	//	tagIDInt, err := strconv.Atoi(tagIDString)
	//	if err != nil {
	//		return nil, fmt.Errorf("error converting tagID to int: %v", err)
	//	}
	//	existingDocumentTagNames[i] = allAvailableTagNameMap[tagIDInt]
	//}
	suggestedTags := append(doc.Tags, config.AutoTag)
	suggestedTags = paperless_service.RemoveTagFromList(suggestedTags, config.OcrTag)
	suggestion.Tags = &(suggestedTags)

	// Prepare for generating suggestions
	documentID := doc.ID
	//content := doc.Content
	//if len(content) > 5000 {
	//	content = content[:5000]
	//}

	docBytes, err := app.PaperlessClient.DownloadPDF(ctx, doc)
	if err != nil {
		return nil, fmt.Errorf("error downloading pdf for document %d: %v", documentID, err)
	}

	// Process the document
	extractedText, err := ocr.ProcessDocumentOcr(docBytes, doc.ID)
	if err != nil {
		return nil, fmt.Errorf("error processing document %d: %v", documentID, err)
	}

	log.Debugf("Extracted text for document %d: %s", documentID, extractedText)

	suggestion.DocumentID = documentID
	suggestion.OriginalDocument = doc
	suggestion.Content = &extractedText
	return &suggestion, nil
}

// generateAutoDocumentSuggestion generates suggestions (title, tags, and correspondent) for a single document.
func (app *App) generateAutoDocumentSuggestion(ctx context.Context, doc paperless_model.Document) (*paperless_model.DocumentSuggestion, error) {
	// Before the lists below: a lookup that has to fetch a list again refreshes the
	// cached copy, so a value created moments ago also appears among the available ones.
	if err := app.resolveCurrentNames(ctx, &doc); err != nil {
		return nil, err
	}

	// Fetch all available tags from paperless-ngx
	availableTagsMap, err := app.PaperlessClient.GetAllTags(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch available tags: %v", err)
	}

	availableTagNames := make([]string, 0, len(availableTagsMap))
	for tagName := range availableTagsMap {
		availableTagNames = append(availableTagNames, tagName)
	}

	// Fetch all available correspondents from paperless-ngx
	availableCorrespondentsMap, err := app.PaperlessClient.GetAllCorrespondents(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch available correspondents: %v", err)
	}
	availableCorrespondentNames := make([]string, 0, len(availableCorrespondentsMap))
	for correspondentName := range availableCorrespondentsMap {
		availableCorrespondentNames = append(availableCorrespondentNames, correspondentName)
	}

	// Fetch all available document types from paperless-ngx
	availableDocumentTypesMap, err := app.PaperlessClient.GetAllDocumentTypes(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch available document types: %v", err)
	}
	availableDocumentTypeNames := make([]string, 0, len(availableDocumentTypesMap))
	for documentTypeName := range availableDocumentTypesMap {
		availableDocumentTypeNames = append(availableDocumentTypeNames, documentTypeName)
	}

	// Prepare for generating suggestions
	documentID := doc.ID
	content := doc.Content
	if len(content) > 5000 {
		content = content[:5000]
	}

	// Sort the names for consistency (Important for caching)
	availableTagNames = paperless_service.RemoveTagFromList(availableTagNames, config.OcrTag)
	availableTagNames = paperless_service.RemoveTagFromList(availableTagNames, config.AutoTag)

	sort.Strings(availableTagNames)
	sort.Strings(availableCorrespondentNames)
	sort.Strings(availableDocumentTypeNames)

	// Generate json suggestion
	if jsonSuggestion, err := app.getSuggestedJson(ctx, content, availableTagNames, availableCorrespondentNames, config.CorrespondentBlackList, config.TagBlackList, availableDocumentTypeNames, doc); err != nil {
		return nil, fmt.Errorf("error generating json for document %d: %v", documentID, err)
	} else {
		for _, tag := range doc.Tags {
			if tag != config.OcrTag && tag != config.AutoTag {
				*jsonSuggestion.Tags = append(*jsonSuggestion.Tags, tag)
			}
		}
		return jsonSuggestion, nil
	}
}

func sortStrings(names []string) []string {
	sort.Strings(names)
	return names
}

// generateOptions returns the call options for the configured provider. The token cap is
// Anthropic-only: newer OpenAI models reject max_tokens, and Ollama has its own limits.
func generateOptions() []llms.CallOption {
	if strings.ToLower(config.LlmProvider) == "anthropic" {
		return []llms.CallOption{llms.WithMaxTokens(config.LlmMaxTokens)}
	}
	return nil
}

// promptParts sends the prompt as one part, except for Anthropic: there the part in
// front of the document is marked for prompt caching, so documents processed within a
// few minutes of each other pay the reduced cache-read price for the shared lists.
// Other providers do not understand cached parts.
func promptParts(rendered string, content string) []llms.ContentPart {
	if strings.ToLower(config.LlmProvider) == "anthropic" {
		return prompt.CacheableParts(rendered, content)
	}
	return []llms.ContentPart{llms.TextContent{Text: rendered}}
}

// logUsage logs the token usage of a completion, including cache reads and writes when
// the provider reports them.
func logUsage(documentID int, completion *llms.ContentResponse) {
	if completion == nil || len(completion.Choices) == 0 || completion.Choices[0] == nil {
		return
	}
	info := completion.Choices[0].GenerationInfo
	log.Infof("Token usage for document %d: input=%v cache_read=%v cache_write=%v output=%v",
		documentID, info["InputTokens"], info["CacheReadInputTokens"], info["CacheCreationInputTokens"], info["OutputTokens"])
}
