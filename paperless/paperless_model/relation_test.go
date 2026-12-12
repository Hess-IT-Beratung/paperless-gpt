package paperless_model

import (
	"encoding/json"
	"testing"
)

func TestRelationIDReadsTheIDsPaperlessSends(t *testing.T) {
	var doc GetDocumentApiResponse
	if err := json.Unmarshal([]byte(`{"correspondent": 19, "document_type": null}`), &doc); err != nil {
		t.Fatal(err)
	}
	if got := RelationID(doc.Correspondent); got != 19 {
		t.Fatalf("RelationID(19) = %d, want 19", got)
	}
	if got := RelationID(doc.DocumentType); got != 0 {
		t.Fatalf("RelationID(null) = %d, want 0", got)
	}
}
