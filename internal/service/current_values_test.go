package service

import (
	"paperless-gpt/paperless/paperless_model"
	"testing"
)

func TestNameByIDFindsTheName(t *testing.T) {
	names := map[string]int{"Finanzagentur": 19, "MVB": 21}
	if got := nameByID(names, 21); got != "MVB" {
		t.Fatalf("nameByID(21) = %q, want MVB", got)
	}
	if got := nameByID(names, 0); got != "" {
		t.Fatalf("nameByID(0) = %q, want empty: 0 means the document has none", got)
	}
	if got := nameByID(names, 99); got != "" {
		t.Fatalf("nameByID(99) = %q, want empty for an id that no longer exists", got)
	}
}

func TestJsonPromptDataCarriesTheCurrentValues(t *testing.T) {
	doc := paperless_model.Document{ID: 7, Title: "Lohnabrechnung", CorrespondentName: "Finanzagentur", DocumentTypeName: "Lohnabrechnung"}
	data := jsonPromptData("de", "text", nil, nil, nil, nil, nil, doc)
	if data["CurrentCorrespondent"] != "Finanzagentur" || data["CurrentDocumentType"] != "Lohnabrechnung" {
		t.Fatalf("current values missing from the template data: %v / %v", data["CurrentCorrespondent"], data["CurrentDocumentType"])
	}
	if data["Content"] != "text" {
		t.Fatalf("content = %v", data["Content"])
	}
}
