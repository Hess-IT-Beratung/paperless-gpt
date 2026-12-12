package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"paperless-gpt/paperless/paperless_model"
	paperless_service "paperless-gpt/paperless/paperless_service"
	"testing"
)

func TestJsonPromptDataCarriesTheCurrentValues(t *testing.T) {
	doc := paperless_model.Document{ID: 7, Title: "Beispieldokument", CorrespondentName: "Musterfirma", DocumentTypeName: "Beispieltyp"}
	data := jsonPromptData("de", "text", nil, nil, nil, nil, nil, doc)
	if data["CurrentCorrespondent"] != "Musterfirma" || data["CurrentDocumentType"] != "Beispieltyp" {
		t.Fatalf("current values missing from the template data: %v / %v", data["CurrentCorrespondent"], data["CurrentDocumentType"])
	}
	if data["Content"] != "text" {
		t.Fatalf("content = %v", data["Content"])
	}
}

func TestResolveCurrentNamesUsesEachIDWithItsOwnList(t *testing.T) {
	// Correspondents and document types reuse the same ids, so swapping either the ids
	// or the lists gives a wrong name.
	list := func(items ...map[string]any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"results": items})
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/correspondents/", list(map[string]any{"id": 4, "name": "Musterfirma"}, map[string]any{"id": 6, "name": "Beispiel AG"}))
	mux.HandleFunc("/api/document_types/", list(map[string]any{"id": 4, "name": "Beispieltyp"}, map[string]any{"id": 6, "name": "Anderer Typ"}))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	app := &App{PaperlessClient: paperless_service.NewPaperlessClient(srv.URL, "token")}

	doc := paperless_model.Document{ID: 7, CorrespondentID: 4, DocumentTypeID: 6}
	if err := app.resolveCurrentNames(context.Background(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.CorrespondentName != "Musterfirma" || doc.DocumentTypeName != "Anderer Typ" {
		t.Fatalf("got correspondent %q and type %q, want Musterfirma and Anderer Typ", doc.CorrespondentName, doc.DocumentTypeName)
	}
}

func TestEmptyContentMarksTheTitleOnce(t *testing.T) {
	// Every run over a document without text used to prepend another "ERROR: ".
	app := &App{}
	for _, tc := range []struct{ title, want string }{
		{"Scan", "ERROR: Scan"},
		{"ERROR: Scan", "ERROR: Scan"},
		{`Brief "Muster"`, `ERROR: Brief "Muster"`},
	} {
		got, err := app.getSuggestedJson(context.Background(), " \n", nil, nil, nil, nil, nil, paperless_model.Document{ID: 7, Title: tc.title})
		if err != nil {
			t.Fatalf("title %q: %v", tc.title, err)
		}
		if got.Title == nil || *got.Title != tc.want {
			t.Fatalf("title %q became %v, want %q", tc.title, got.Title, tc.want)
		}
	}
}
