package appapi

import (
	"errors"
	"net/http"
	"testing"

	"github.com/civitai/cli/pkg/civitai"
)

// The bodies below are the ones civitai #10805's route tests pin for both
// submit routes, so the CLI reads the shape the server sends.

// A manifest-validator refusal: storageExtendsErrors arrives beside
// manifestErrors, and each collection gets one line naming its reason.
func TestSubmitPrintsStorageExtendsErrorsBesideManifestErrors(t *testing.T) {
	body := `{"message":"Invalid manifest: storage.collections.notes.extends: at most 4 collections may declare extends",` +
		`"manifestErrors":["storage.collections.notes.extends: at most 4 collections may declare extends"],` +
		`"storageExtendsErrors":[{"collection":"notes","reason":"extends_limit"}]}`
	err := refuseWith(t, http.StatusBadRequest, body)
	want := "server returned 400: Invalid manifest: storage.collections.notes.extends: at most 4 collections may declare extends\n" +
		"storage extends refused:\n" +
		"  notes: extends_limit (more than 4 collections declare extends)"
	if got := err.Error(); got != want {
		t.Fatalf("error text:\n got: %q\nwant: %q", got, want)
	}
}

// A stored-manifest refusal carries storageExtendsErrors with no
// manifestErrors. Two reasons for one collection share its line, in the
// server's order; a second collection gets its own line.
func TestSubmitPrintsStorageExtendsErrorsOneLinePerCollection(t *testing.T) {
	body := `{"message":"storage extends: notes is not exportable",` +
		`"storageExtendsErrors":[` +
		`{"collection":"notes","reason":"extends_not_exportable"},` +
		`{"collection":"drafts","reason":"extends_chain"},` +
		`{"collection":"notes","reason":"extends_property_collision"}]}`
	err := refuseWith(t, http.StatusBadRequest, body)
	want := "server returned 400: storage extends: notes is not exportable\n" +
		"storage extends refused:\n" +
		"  notes: extends_not_exportable (the source collection is declared exportable: false); " +
		"extends_property_collision (this collection's schema declares a top-level property the source collection's schema also declares)\n" +
		"  drafts: extends_chain (the source collection itself extends another collection)"
	if got := err.Error(); got != want {
		t.Fatalf("error text:\n got: %q\nwant: %q", got, want)
	}
}

// Every reason civitai #10805 defines is explained, by its own text.
func TestSubmitExplainsEveryStorageExtendsReason(t *testing.T) {
	for reason, text := range map[string]string{
		"extends_not_available":      "extensions are not available yet; remove extends for now",
		"extends_requires_private":   `extends applies only to a private collection of kind "docs" without keyedBy`,
		"extends_import_missing":     "no storage.imports entry covers the source app's collection",
		"extends_import_readwrite":   `the import covering the source is "readwrite"; an extension needs access "read"`,
		"extends_limit":              "more than 4 collections declare extends",
		"extends_not_in_cohort":      "extensions are in a limited rollout and the platform has not enabled them for the account that submitted the version; remove the new extends",
		"extends_base_not_found":     "the source app has no approved version, or its approved manifest does not declare that collection",
		"extends_not_exportable":     "the source collection is declared exportable: false",
		"extends_property_collision": "this collection's schema declares a top-level property the source collection's schema also declares",
		"extends_chain":              "the source collection itself extends another collection",
		"extends_immutable":          "an approved version declared this collection with a different extends, or none; declare a new collection instead",
	} {
		t.Run(reason, func(t *testing.T) {
			err := refuseWith(t, http.StatusBadRequest,
				`{"message":"refused","storageExtendsErrors":[{"collection":"game_notes","reason":"`+reason+`"}]}`)
			want := "server returned 400: refused\nstorage extends refused:\n  game_notes: " + reason + " (" + text + ")"
			if got := err.Error(); got != want {
				t.Fatalf("error text:\n got: %q\nwant: %q", got, want)
			}
		})
	}
}

// A reason this client does not know (a newer server) is printed bare, not
// dropped; a collection or reason that is not a plain token is quoted, so a
// body cannot inject a fake line or a terminal escape.
func TestSubmitStorageExtendsErrorsUnknownAndHostile(t *testing.T) {
	body := `{"message":"refused","storageExtendsErrors":[` +
		`{"collection":"notes","reason":"extends_future_rule"},` +
		`{"collection":"x\n  fake: ok","reason":"\u001b[31mred"}]}`
	err := refuseWith(t, http.StatusBadRequest, body)
	want := "server returned 400: refused\nstorage extends refused:\n" +
		"  notes: extends_future_rule\n" +
		`  "x\n  fake: ok": "\x1b[31mred"`
	if got := err.Error(); got != want {
		t.Fatalf("error text:\n got: %q\nwant: %q", got, want)
	}
}

// The lines do not change the refusal's classification: still a
// SubmitRefusedError with its status, still ErrBadRequest (the exit code).
func TestSubmitStorageExtendsErrorsKeepTheStatusTag(t *testing.T) {
	err := refuseWith(t, http.StatusBadRequest,
		`{"message":"refused","storageExtendsErrors":[{"collection":"notes","reason":"extends_chain"}]}`)
	if !errors.Is(err, civitai.ErrBadRequest) {
		t.Fatalf("lost the ErrBadRequest tag: %v", err)
	}
	var refused *SubmitRefusedError
	if !errors.As(err, &refused) || refused.Status != http.StatusBadRequest {
		t.Fatalf("not a SubmitRefusedError with status 400: %v", err)
	}
}

// INVARIANT GUARD (the bug never touched this path): a refusal without
// storageExtendsErrors, or with an empty or unreadable one, prints exactly the
// server's message as before.
func TestSubmitWithoutStorageExtendsErrorsIsUnchanged(t *testing.T) {
	for name, body := range map[string]string{
		"absent":     `{"message":"Invalid manifest: name must be a string","manifestErrors":["name must be a string"]}`,
		"empty":      `{"message":"Invalid manifest: name must be a string","storageExtendsErrors":[]}`,
		"wrong type": `{"message":"Invalid manifest: name must be a string","storageExtendsErrors":"notes"}`,
	} {
		t.Run(name, func(t *testing.T) {
			err := refuseWith(t, http.StatusBadRequest, body)
			if got, want := err.Error(), "server returned 400: Invalid manifest: name must be a string"; got != want {
				t.Fatalf("error text:\n got: %q\nwant: %q", got, want)
			}
		})
	}
}
