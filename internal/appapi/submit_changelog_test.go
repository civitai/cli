package appapi

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

// `--changelog` rides the submit body as `changelog`, and only when there are
// notes: a submit without them must send exactly the body an older server
// already accepts, with no `changelog` key at all (not "" and not null).
func TestSubmitSendsChangelogOnlyWhenSet(t *testing.T) {
	notes := "Adds dark mode.\nFixes the empty-gallery crash."
	on := bodyOf(t, Provenance{Changelog: notes})
	var got string
	if err := json.Unmarshal(on["changelog"], &got); err != nil {
		t.Fatalf("changelog not sent as a JSON string: %s (%v)", on["changelog"], err)
	}
	if got != notes {
		t.Fatalf("changelog = %q, want %q", got, notes)
	}
	off := bodyOf(t, Provenance{})
	if raw, ok := off["changelog"]; ok {
		t.Fatalf("changelog sent without notes: %s", raw)
	}
}

// SubmitBodySize is printed as the EXACT body size, so it must count the notes.
func TestSubmitBodySizeCountsTheChangelog(t *testing.T) {
	notes := `Line one "quoted" — and a second line` + "\n\tindented"
	want, err := json.Marshal(map[string]any{
		"bundleBase64": base64.StdEncoding.EncodeToString([]byte("ZIPDATA")),
		"changelog":    notes,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := SubmitBodySize(len("ZIPDATA"), Provenance{Changelog: notes}); got != len(want) {
		t.Fatalf("SubmitBodySize = %d, the body with the changelog is %d bytes", got, len(want))
	}
	if SubmitBodySize(7, Provenance{Changelog: notes}) == SubmitBodySize(7, Provenance{}) {
		t.Fatal("CONTROL: the changelog did not change the size")
	}
}
