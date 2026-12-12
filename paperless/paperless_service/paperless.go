package paperless_service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"paperless-gpt/internal/config"
	"paperless-gpt/internal/logging"
	"paperless-gpt/paperless/paperless_model"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	log = logging.InitLogger(config.LogLevel)
)

// PaperlessClient struct to interact with the Paperless-NGX API
type PaperlessClient struct {
	BaseURL    string
	APIToken   string
	HTTPClient *http.Client

	lists listCache
	// warnedTags remembers queue tags already reported missing, so the warning is not
	// repeated on every poll.
	warnedTags sync.Map
}

// listCacheTTL is how long the tag, correspondent, document type and custom field lists
// are reused. Every suggestion needs them several times, and the correspondent list is
// the most expensive Paperless list call. A name created in Paperless by hand shows up
// in suggestions only after this delay; names this client creates refresh the list at
// once.
const listCacheTTL = time.Minute

// listCache keeps the name-to-id lists for listCacheTTL. It is safe for concurrent use
// and hands out copies, so callers may modify what they get.
type listCache struct {
	mu      sync.Mutex
	entries map[string]cachedList
	// generations counts forget calls per key. A fetch that was already running when
	// forget was called may return a list from before the change; it is not stored.
	generations map[string]int
}

type cachedList struct {
	fetched time.Time
	ids     map[string]int
}

// cached returns the list stored under key, fetching it when missing or older than
// listCacheTTL.
func (c *listCache) cached(ctx context.Context, key string, fetch func(context.Context) (map[string]int, error)) (map[string]int, error) {
	c.mu.Lock()
	entry, ok := c.entries[key]
	generation := c.generations[key]
	c.mu.Unlock()
	if !ok || time.Since(entry.fetched) > listCacheTTL {
		ids, err := fetch(ctx)
		if err != nil {
			return nil, err
		}
		entry = cachedList{fetched: time.Now(), ids: ids}
		c.mu.Lock()
		if c.generations[key] == generation {
			if c.entries == nil {
				c.entries = make(map[string]cachedList)
			}
			c.entries[key] = entry
		}
		c.mu.Unlock()
	}
	return maps.Clone(entry.ids), nil
}

// forget drops the list stored under key, so the next read fetches it again.
func (c *listCache) forget(key string) {
	c.mu.Lock()
	delete(c.entries, key)
	if c.generations == nil {
		c.generations = make(map[string]int)
	}
	c.generations[key]++
	c.mu.Unlock()
}

// NewPaperlessClient creates a new instance of PaperlessClient with a default HTTP client
func NewPaperlessClient(baseURL, apiToken string) *PaperlessClient {

	return &PaperlessClient{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		APIToken:   apiToken,
		HTTPClient: &http.Client{},
	}
}

// Do method to make requests to the Paperless-NGX API
func (paperlessClient *PaperlessClient) Do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	url := fmt.Sprintf("%s/%s", paperlessClient.BaseURL, strings.TrimLeft(path, "/"))
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", fmt.Sprintf("Token %s", paperlessClient.APIToken))

	// Set Content-Type if body is present
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	return paperlessClient.HTTPClient.Do(req)
}

// GetAllTags retrieves all tags from the Paperless-NGX API
func (paperlessClient *PaperlessClient) GetAllTags(ctx context.Context) (map[string]int, error) {
	return paperlessClient.lists.cached(ctx, "tags", paperlessClient.fetchAllTags)
}

func (paperlessClient *PaperlessClient) fetchAllTags(ctx context.Context) (map[string]int, error) {
	tagIDMapping := make(map[string]int)
	path := "api/tags/?page_size=9999"

	for path != "" {
		resp, err := paperlessClient.Do(ctx, "GET", path, nil)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			bodyBytes, _ := io.ReadAll(resp.Body)
			return nil, fmt.Errorf("error fetching tags: %d, %s", resp.StatusCode, string(bodyBytes))
		}

		var tagsResponse struct {
			Results []struct {
				ID   int    `json:"id"`
				Name string `json:"name"`
			} `json:"results"`
			Next string `json:"next"`
		}

		err = json.NewDecoder(resp.Body).Decode(&tagsResponse)
		if err != nil {
			return nil, err
		}

		for _, tag := range tagsResponse.Results {
			tagIDMapping[tag.Name] = tag.ID
		}

		// Extract relative path from the Next URL
		if tagsResponse.Next != "" {
			nextURL := tagsResponse.Next
			if strings.HasPrefix(nextURL, paperlessClient.BaseURL) {
				nextURL = strings.TrimPrefix(nextURL, paperlessClient.BaseURL+"/")
			}
			path = nextURL
		} else {
			path = ""
		}
	}

	return tagIDMapping, nil
}

// tagNames resolves a document's tag ids to names. An id missing from the cached list
// (a tag created within the last listCacheTTL) makes it fetch the list once more. Ids
// still unknown after that are returned separately: the tag list only holds tags the
// API user may see, and keeps one id per name. The caller must not save a document
// with unresolved ids, because updates write back the full tag list and would drop them.
func (paperlessClient *PaperlessClient) tagNames(ctx context.Context, ids []int) (names []string, unresolved []int, err error) {
	names, unresolved, err = paperlessClient.tagNamesFromList(ctx, ids)
	if err != nil || len(unresolved) == 0 {
		return names, unresolved, err
	}
	paperlessClient.lists.forget("tags")
	return paperlessClient.tagNamesFromList(ctx, ids)
}

func (paperlessClient *PaperlessClient) tagNamesFromList(ctx context.Context, ids []int) ([]string, []int, error) {
	allTags, err := paperlessClient.GetAllTags(ctx)
	if err != nil {
		return nil, nil, err
	}
	byID := make(map[int]string, len(allTags))
	for name, id := range allTags {
		byID[id] = name
	}
	names := make([]string, 0, len(ids))
	var unresolved []int
	for _, id := range ids {
		if name, ok := byID[id]; ok {
			names = append(names, name)
		} else {
			unresolved = append(unresolved, id)
		}
	}
	return names, unresolved, nil
}

// CorrespondentName returns the name of the correspondent with this id; see nameByID.
func (paperlessClient *PaperlessClient) CorrespondentName(ctx context.Context, id int) (string, error) {
	return paperlessClient.nameByID(ctx, "correspondents", paperlessClient.GetAllCorrespondents, id)
}

// DocumentTypeName returns the name of the document type with this id; see nameByID.
func (paperlessClient *PaperlessClient) DocumentTypeName(ctx context.Context, id int) (string, error) {
	return paperlessClient.nameByID(ctx, "document_types", paperlessClient.GetAllDocumentTypes, id)
}

// nameByID looks id up in the cached list stored under key. An id missing from it (one
// created within the last listCacheTTL) makes it fetch the list once more. It returns ""
// for id 0 and for an id still unknown after that (deleted, or not visible to the API
// user).
func (paperlessClient *PaperlessClient) nameByID(ctx context.Context, key string, list func(context.Context) (map[string]int, error), id int) (string, error) {
	if id == 0 {
		return "", nil
	}
	for refetched := false; ; refetched = true {
		names, err := list(ctx)
		if err != nil {
			return "", err
		}
		for name, nameID := range names {
			if nameID == id {
				return name, nil
			}
		}
		if refetched {
			return "", nil
		}
		paperlessClient.lists.forget(key)
	}
}

type resolvedTags struct {
	names      []string
	unresolved []int
}

// resolveTags resolves several documents' tag ids (see tagNames), fetching the tag list
// again at most once.
func (paperlessClient *PaperlessClient) resolveTags(ctx context.Context, tagLists [][]int) ([]resolvedTags, error) {
	resolve := func() ([]resolvedTags, bool, error) {
		out := make([]resolvedTags, len(tagLists))
		complete := true
		for i, ids := range tagLists {
			names, unresolved, err := paperlessClient.tagNamesFromList(ctx, ids)
			if err != nil {
				return nil, false, err
			}
			out[i] = resolvedTags{names, unresolved}
			complete = complete && len(unresolved) == 0
		}
		return out, complete, nil
	}
	out, complete, err := resolve()
	if err != nil || complete {
		return out, err
	}
	paperlessClient.lists.forget("tags")
	out, _, err = resolve()
	return out, err
}

// firstWarningFor reports whether a missing queue tag has not been warned about yet.
func (paperlessClient *PaperlessClient) firstWarningFor(tag string) bool {
	_, warned := paperlessClient.warnedTags.LoadOrStore(tag, true)
	return !warned
}

// GetDocumentsByTags retrieves documents that carry all of tags and none of
// excludeTags, oldest first. Names in excludeTags that don't exist are ignored.
func (paperlessClient *PaperlessClient) GetDocumentsByTags(ctx context.Context, tags []string, excludeTags []string, pageSize int) ([]paperless_model.Document, error) {
	// Filtered by tag id in the database, not through the full-text search: the search
	// index lags behind tag changes and is rebuilt on Paperless upgrades, and while it
	// misses documents the queue looks empty and tagged documents are never processed.
	allTags, err := paperlessClient.GetAllTags(ctx)
	if err != nil {
		return nil, err
	}
	tagIDs := make([]string, len(tags))
	for i, tag := range tags {
		id, ok := allTags[tag]
		if !ok {
			// No document can carry it. Tag names are matched exactly, so this is also
			// what a misspelt or differently capitalised tag setting looks like.
			if paperlessClient.firstWarningFor(tag) {
				log.Warnf("Tag %q does not exist in Paperless; no documents to process for it", tag)
			}
			return nil, nil
		}
		tagIDs[i] = strconv.Itoa(id)
	}
	path := fmt.Sprintf("api/documents/?tags__id__all=%s&page_size=%d&ordering=added", strings.Join(tagIDs, ","), pageSize)
	var excludeIDs []string
	for _, tag := range excludeTags {
		if id, ok := allTags[tag]; ok {
			excludeIDs = append(excludeIDs, strconv.Itoa(id))
		}
	}
	if len(excludeIDs) > 0 {
		path += "&tags__id__none=" + strings.Join(excludeIDs, ",")
	}

	resp, err := paperlessClient.Do(ctx, "GET", path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("error searching documents: %d, %s", resp.StatusCode, string(bodyBytes))
	}

	var documentsResponse paperless_model.GetDocumentsApiResponse
	err = json.NewDecoder(resp.Body).Decode(&documentsResponse)
	if err != nil {
		return nil, err
	}

	// Resolve all documents' tags against one list. If any id is unknown, fetch the list
	// once more for all of them, rather than once per document.
	tagLists := make([][]int, len(documentsResponse.Results))
	for i, result := range documentsResponse.Results {
		tagLists[i] = result.Tags
	}
	resolved, err := paperlessClient.resolveTags(ctx, tagLists)
	if err != nil {
		return nil, err
	}

	documents := make([]paperless_model.Document, 0, len(documentsResponse.Results))
	for i, result := range documentsResponse.Results {
		tagNames, unresolvedTags := resolved[i].names, resolved[i].unresolved

		customFields := make([]paperless_model.CustomField, len(result.CustomFields))
		for i, customField := range result.CustomFields {
			customFields[i] = paperless_model.CustomField{
				Value: customField.Value,
				Field: customField.Field,
			}
		}

		documents = append(documents, paperless_model.Document{
			ID:               result.ID,
			Title:            result.Title,
			Content:          result.Content,
			Tags:             tagNames,
			OriginalFileName: result.OriginalFileName,
			CustomFields:     customFields,
			CorrespondentID:  paperless_model.RelationID(result.Correspondent),
			DocumentTypeID:   paperless_model.RelationID(result.DocumentType),
			UnresolvedTagIDs: unresolvedTags,
		})
	}

	return documents, nil
}

// DownloadPDF downloads the PDF file of the specified document
func (paperlessClient *PaperlessClient) DownloadPDF(ctx context.Context, document paperless_model.Document) ([]byte, error) {
	path := fmt.Sprintf("api/documents/%d/download/", document.ID)
	resp, err := paperlessClient.Do(ctx, "GET", path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("error downloading document %d: %d, %s", document.ID, resp.StatusCode, string(bodyBytes))
	}

	return io.ReadAll(resp.Body)
}

func (paperlessClient *PaperlessClient) GetDocument(ctx context.Context, documentID int) (paperless_model.Document, error) {
	path := fmt.Sprintf("api/documents/%d/", documentID)
	resp, err := paperlessClient.Do(ctx, "GET", path, nil)
	if err != nil {
		return paperless_model.Document{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return paperless_model.Document{}, fmt.Errorf("error fetching document %d: %d, %s", documentID, resp.StatusCode, string(bodyBytes))
	}

	var documentResponse paperless_model.GetDocumentApiResponse
	err = json.NewDecoder(resp.Body).Decode(&documentResponse)
	if err != nil {
		return paperless_model.Document{}, err
	}

	tagNames, unresolvedTags, err := paperlessClient.tagNames(ctx, documentResponse.Tags)
	if err != nil {
		return paperless_model.Document{}, err
	}

	customFields := make([]paperless_model.CustomField, len(documentResponse.CustomFields))
	for i, customField := range documentResponse.CustomFields {
		customFields[i] = paperless_model.CustomField{
			Value: customField.Value,
			Field: customField.Field,
		}
	}

	return paperless_model.Document{
		ID:               documentResponse.ID,
		Title:            documentResponse.Title,
		Content:          documentResponse.Content,
		Tags:             tagNames,
		OriginalFileName: documentResponse.OriginalFileName,
		CustomFields:     customFields,
		CorrespondentID:  paperless_model.RelationID(documentResponse.Correspondent),
		DocumentTypeID:   paperless_model.RelationID(documentResponse.DocumentType),
		UnresolvedTagIDs: unresolvedTags,
	}, nil
}

// UpdateDocuments updates the specified documents with suggested changes
func (paperlessClient *PaperlessClient) UpdateDocument(ctx context.Context, suggestion paperless_model.DocumentSuggestion, customFieldName string, llmModel string) error {

	documentID := suggestion.DocumentID

	updatedFields := make(map[string]interface{})

	// Tags
	if suggestion.Tags != nil {
		if suggestedTagIds, tagError := getSuggestedTags(ctx, paperlessClient, *suggestion.Tags); tagError != nil {
			return tagError
		} else {
			updatedFields["tags"] = suggestedTagIds
		}
	}

	// Correspondent
	if suggestion.Correspondent != nil {
		if suggestedCorrespondentIdPointer, correspondentError := getSuggestedCorrespondent(ctx, *suggestion.Correspondent, paperlessClient); correspondentError != nil {
			return correspondentError
		} else if suggestedCorrespondentIdPointer != nil {
			updatedFields["correspondent"] = *suggestedCorrespondentIdPointer
		}
	}

	// Document Type
	if suggestion.DocumentType != nil {
		if suggestedDocumentTypeIdPointer, documentTypeError := getSuggestedDocumentType(ctx, *suggestion.DocumentType, paperlessClient); documentTypeError != nil {
			return documentTypeError
		} else if suggestedDocumentTypeIdPointer != nil {
			updatedFields["document_type"] = *suggestedDocumentTypeIdPointer
		}
	}

	// Created Date: paperless-ngx takes the date as "created"; the "created_date"
	// alias is deprecated and logs a warning on every update.
	if suggestion.Date != nil && len(*suggestion.Date) == len("2006-01-02") {
		updatedFields["created"] = suggestion.Date
	}

	// Suggested Title
	if suggestion.Title != nil {
		updatedFields["title"] = getSuggestedTitle(*suggestion.Title, suggestion.OriginalDocument.Title, documentID)
	}

	// Content
	if suggestion.Content != nil {
		updatedFields["content"] = *suggestion.Content
	}

	// Fetch all custom fields
	customFields, err := paperlessClient.GetAllCustomFields(ctx)
	if err != nil {
		return err
	}

	// Find the ID of the custom field with the name "auto_tagged"
	autoTaggedFieldID, exists := customFields[customFieldName]
	if !exists {
		return fmt.Errorf("a custom field with the name: '%s' does not exist in paperless-ngx and must be created with the type: 'DATE' ", customFieldName)
	}

	currentDate := time.Now().Format("2006-01-02")
	updatedFields["custom_fields"] = []map[string]interface{}{
		{
			"field": autoTaggedFieldID, // Replace with the actual field ID
			"value": currentDate,
		},
	}
	// Set auto_tagged_llm custom field with the LLM model name
	if llmModel != "" {
		llmFieldID, llmFieldExists := customFields["auto_tagged_llm"]
		if !llmFieldExists {
			return fmt.Errorf("a custom field with the name: 'auto_tagged_llm' does not exist in paperless-ngx and must be created with the type: 'TEXT'")
		}
		updatedFields["custom_fields"] = append(updatedFields["custom_fields"].([]map[string]interface{}), map[string]interface{}{
			"field": llmFieldID,
			"value": llmModel,
		})
	}

	// add all existing CustomFields
	llmFieldID, _ := customFields["auto_tagged_llm"]
	for _, customField := range suggestion.OriginalDocument.CustomFields {
		if customField.Field != autoTaggedFieldID && customField.Field != llmFieldID {
			updatedFields["custom_fields"] = append(updatedFields["custom_fields"].([]map[string]interface{}), map[string]interface{}{
				"field": customField.Field,
				"value": customField.Value,
			})
		}
	}

	if updateError := paperlessClient.updateDocument(ctx, updatedFields, documentID); updateError != nil {
		return updateError
	}

	log.Printf("Document %d updated successfully.", documentID)
	return nil
}

func getSuggestedTags(ctx context.Context, paperlessClient *PaperlessClient, suggestedTags []string) ([]int, error) {
	suggestedTagIds := []int{}
	// Fetch all available tags
	availableTags, err := paperlessClient.GetAllTags(ctx)
	if err != nil {
		log.Errorf("Error fetching available tags: %v", err)
		return nil, err
	}

	// Map suggested tag names to IDs
	for _, tagName := range suggestedTags {
		if tagID, exists := availableTags[tagName]; exists {
			suggestedTagIds = append(suggestedTagIds, tagID)
		} else {
			log.Errorf("Suggested tag '%s' does not exist in paperless-ngx, skipping.", tagName)
		}
	}

	return suggestedTagIds, nil
}

func getSuggestedDocumentType(ctx context.Context, suggestedDocumentType string, paperlessClient *PaperlessClient) (*int, error) {
	if suggestedDocumentType == "" {
		return nil, nil
	}

	availableDocumentTypes := make(map[string]int)
	availableDocumentTypes, err := paperlessClient.GetAllDocumentTypes(ctx)
	if err != nil {
		return nil, fmt.Errorf("error fetching available document types: %v", err)
	}

	// Check if the suggested document type already exists
	if documentTypeID, exists := availableDocumentTypes[suggestedDocumentType]; exists {
		return &documentTypeID, nil
	}

	// Create a new document type if it doesn't exist
	newDocumentType := instantiateDocumentType(suggestedDocumentType)
	newDocumentTypeID, err := paperlessClient.CreateDocumentType(ctx, newDocumentType)
	if err != nil {
		// The cached list may predate a document type created elsewhere with this name,
		// which makes the create fail on the unique name; the current list has it.
		paperlessClient.lists.forget("document_types")
		if current, listErr := paperlessClient.GetAllDocumentTypes(ctx); listErr == nil {
			if id, exists := current[suggestedDocumentType]; exists {
				return &id, nil
			}
		}
		return nil, fmt.Errorf("error creating document type with name %s: %v", suggestedDocumentType, err)
	}

	log.Warnf("Created document_type with name '%s' (id: %d)", suggestedDocumentType, newDocumentTypeID)
	return &newDocumentTypeID, nil
}

// instantiateDocumentType creates a new DocumentType object with default values
func instantiateDocumentType(name string) paperless_model.DocumentType {
	return paperless_model.DocumentType{
		Name:              name,
		MatchingAlgorithm: 0,
		Match:             "",
		IsInsensitive:     true,
		Owner:             nil,
	}
}

// CreateDocumentType creates a new document type in Paperless-NGX
func (paperlessClient *PaperlessClient) CreateDocumentType(ctx context.Context, documentType paperless_model.DocumentType) (int, error) {
	url := "api/document_types/"

	// Marshal the document type data to JSON
	jsonData, err := json.Marshal(documentType)
	if err != nil {
		return 0, err
	}

	// Send the POST request
	resp, err := paperlessClient.Do(ctx, "POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("error creating document type: %d, %s", resp.StatusCode, string(bodyBytes))
	}

	// Decode the response body to get the ID of the created document type
	var createdDocumentType struct {
		ID int `json:"id"`
	}
	err = json.NewDecoder(resp.Body).Decode(&createdDocumentType)
	if err != nil {
		return 0, err
	}

	paperlessClient.lists.forget("document_types")
	return createdDocumentType.ID, nil
}

func getSuggestedCorrespondent(ctx context.Context, suggestedCorrespondent string, paperlessClient *PaperlessClient) (*int, error) {
	if suggestedCorrespondent == "" {
		return nil, nil
	}

	availableCorrespondents := make(map[string]int)
	availableCorrespondents, err := paperlessClient.GetAllCorrespondents(ctx)
	if err != nil {
		return nil, fmt.Errorf("error fetching available correspondents: %v", err)
	}

	// Check if the suggested correspondent already exists
	if correspondentID, exists := availableCorrespondents[suggestedCorrespondent]; exists {
		return &correspondentID, nil
	}

	// Create a new correspondent if it doesn't exist
	newCorrespondent := instantiateCorrespondent(suggestedCorrespondent)
	newCorrespondentID, err := paperlessClient.CreateCorrespondent(ctx, newCorrespondent)
	if err != nil {
		// The cached list may predate a correspondent created elsewhere with this name,
		// which makes the create fail on the unique name; the current list has it.
		paperlessClient.lists.forget("correspondents")
		if current, listErr := paperlessClient.GetAllCorrespondents(ctx); listErr == nil {
			if id, exists := current[suggestedCorrespondent]; exists {
				return &id, nil
			}
		}
		return nil, fmt.Errorf("error creating correspondent with name %s: %v", suggestedCorrespondent, err)
	}

	log.Warnf("Created correspondent with name '%s'  (id: %d)", suggestedCorrespondent, newCorrespondentID)
	return &newCorrespondentID, nil
}

func getSuggestedTitle(suggestedTitle string, originalTitle string, documentID int) string {
	if len(suggestedTitle) > 128 {
		suggestedTitle = suggestedTitle[:128]
	}
	if suggestedTitle != "" {
		return suggestedTitle
	} else {
		log.Warnf("No valid title found for suggestion %d, skipping.", documentID)
		return originalTitle
	}
}

func (paperlessClient *PaperlessClient) updateDocument(ctx context.Context, updatedFields map[string]interface{}, documentID int) error {
	// Marshal updated fields to JSON
	jsonData, err := json.Marshal(updatedFields)
	if err != nil {
		log.Errorf("Error marshalling JSON for suggestion %d: %v", documentID, err)
		return err
	}

	// Send the update request
	path := fmt.Sprintf("api/documents/%d/", documentID)
	resp, err := paperlessClient.Do(ctx, "PATCH", path, bytes.NewBuffer(jsonData))
	if err != nil {
		log.Errorf("Error updating suggestion %d: %v", documentID, err)
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		log.Errorf("Error updating suggestion %d: %d, %s", documentID, resp.StatusCode, string(bodyBytes))
		return fmt.Errorf("error updating suggestion %d: %d, %s", documentID, resp.StatusCode, string(bodyBytes))
	}
	return nil
}

// instantiateCorrespondent creates a new Correspondent object with default values
func instantiateCorrespondent(name string) paperless_model.Correspondent {
	return paperless_model.Correspondent{
		Name:              name,
		MatchingAlgorithm: 0,
		Match:             "",
		IsInsensitive:     true,
		Owner:             nil,
	}
}

// CreateCorrespondent creates a new correspondent in Paperless-NGX
func (paperlessClient *PaperlessClient) CreateCorrespondent(ctx context.Context, correspondent paperless_model.Correspondent) (int, error) {
	url := "api/correspondents/"

	// Marshal the correspondent data to JSON
	jsonData, err := json.Marshal(correspondent)
	if err != nil {
		return 0, err
	}

	// Send the POST request
	resp, err := paperlessClient.Do(ctx, "POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("error creating correspondent: %d, %s", resp.StatusCode, string(bodyBytes))
	}

	// Decode the response body to get the DocumentID of the created correspondent
	var createdCorrespondent struct {
		ID int `json:"id"`
	}
	err = json.NewDecoder(resp.Body).Decode(&createdCorrespondent)
	if err != nil {
		return 0, err
	}

	paperlessClient.lists.forget("correspondents")
	return createdCorrespondent.ID, nil
}

// CorrespondentResponse represents the response structure for correspondents
type CorrespondentResponse struct {
	Results []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"results"`
}

// GetAllDocumentTypes retrieves all document types from the Paperless-NGX API
func (paperlessClient *PaperlessClient) GetAllDocumentTypes(ctx context.Context) (map[string]int, error) {
	return paperlessClient.lists.cached(ctx, "document_types", paperlessClient.fetchAllDocumentTypes)
}

func (paperlessClient *PaperlessClient) fetchAllDocumentTypes(ctx context.Context) (map[string]int, error) {
	documentTypeIDMapping := make(map[string]int)
	path := "api/document_types/?page_size=9999"

	resp, err := paperlessClient.Do(ctx, "GET", path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("error fetching document types: %d, %s", resp.StatusCode, string(bodyBytes))
	}

	var documentTypesResponse struct {
		Results []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"results"`
	}

	err = json.NewDecoder(resp.Body).Decode(&documentTypesResponse)
	if err != nil {
		return nil, err
	}

	for _, documentType := range documentTypesResponse.Results {
		documentTypeIDMapping[documentType.Name] = documentType.ID
	}

	return documentTypeIDMapping, nil
}

// GetAllCorrespondents retrieves all correspondents from the Paperless-NGX API
func (paperlessClient *PaperlessClient) GetAllCorrespondents(ctx context.Context) (map[string]int, error) {
	return paperlessClient.lists.cached(ctx, "correspondents", paperlessClient.fetchAllCorrespondents)
}

func (paperlessClient *PaperlessClient) fetchAllCorrespondents(ctx context.Context) (map[string]int, error) {
	correspondentIDMapping := make(map[string]int)
	path := "api/correspondents/?page_size=9999"

	resp, err := paperlessClient.Do(ctx, "GET", path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("error fetching correspondents: %d, %s", resp.StatusCode, string(bodyBytes))
	}

	var correspondentsResponse CorrespondentResponse

	err = json.NewDecoder(resp.Body).Decode(&correspondentsResponse)
	if err != nil {
		return nil, err
	}

	for _, correspondent := range correspondentsResponse.Results {
		correspondentIDMapping[correspondent.Name] = correspondent.ID
	}

	return correspondentIDMapping, nil
}

func RemoveTagFromList(tags []string, tagToRemove string) []string {
	filteredTags := []string{}
	for _, tag := range tags {
		if tag != tagToRemove {
			filteredTags = append(filteredTags, tag)
		}
	}
	return filteredTags
}

func (paperlessClient *PaperlessClient) GetAllCustomFields(ctx context.Context) (map[string]int, error) {
	return paperlessClient.lists.cached(ctx, "custom_fields", paperlessClient.fetchAllCustomFields)
}

func (paperlessClient *PaperlessClient) fetchAllCustomFields(ctx context.Context) (map[string]int, error) {
	customFieldIDMapping := make(map[string]int)
	path := "api/custom_fields/?page_size=100000"

	resp, err := paperlessClient.Do(ctx, "GET", path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("error fetching custom fields: %d, %s", resp.StatusCode, string(bodyBytes))
	}

	var customFieldsResponse struct {
		Results []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"results"`
	}

	err = json.NewDecoder(resp.Body).Decode(&customFieldsResponse)
	if err != nil {
		return nil, err
	}

	for _, customField := range customFieldsResponse.Results {
		customFieldIDMapping[customField.Name] = customField.ID
	}

	return customFieldIDMapping, nil
}
