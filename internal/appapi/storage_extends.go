package appapi

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// StorageExtendsError is one entry of a refused submit's `storageExtendsErrors`
// (civitai #10805): a collection whose `extends` the server refused, and why.
// Both submit routes return the list beside `message` (and beside
// `manifestErrors` when the manifest validator refused it), only when it is
// non-empty.
type StorageExtendsError struct {
	Collection string `json:"collection"`
	Reason     string `json:"reason"`
}

// storageExtendsReasonText explains each reason the server can return. A reason
// missing here (a newer server) is printed bare, never dropped.
var storageExtendsReasonText = map[string]string{
	// The manifest parser's. extends_not_available is returned only while the
	// server's extensions switch is OFF; with it on, a new extends from an
	// account the platform has not enabled is extends_not_in_cohort.
	"extends_not_available":    "extensions are not available yet; remove extends for now",
	"extends_requires_private": `extends applies only to a private collection of kind "docs" without keyedBy`,
	"extends_import_missing":   "no storage.imports entry covers the source app's collection",
	"extends_import_readwrite": `the import covering the source is "readwrite"; an extension needs access "read"`,
	"extends_limit":            "more than 4 collections declare extends",
	// The checks against stored manifests.
	"extends_not_in_cohort":      "extensions are in a limited rollout and the platform has not enabled them for the account that submitted the version; remove the new extends",
	"extends_base_not_found":     "the source app has no approved version, or its approved manifest does not declare that collection",
	"extends_not_exportable":     "the source collection is declared exportable: false",
	"extends_property_collision": "this collection's schema declares a top-level property the source collection's schema also declares",
	"extends_chain":              "the source collection itself extends another collection",
	"extends_immutable":          "an approved version declared this collection with a different extends, or none; declare a new collection instead",
}

// plainToken is what a collection name or reason is printed bare as; anything
// else (a malformed or hostile body) is quoted so it cannot inject terminal
// control sequences or fake extra lines.
var plainToken = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

func printableToken(s string) string {
	if plainToken.MatchString(s) {
		return s
	}
	return strconv.Quote(s)
}

// storageExtendsLines renders a refusal body's `storageExtendsErrors` as one
// line per collection, in the order the server first names it, each reason
// named and explained. It returns "" when the body carries none, or carries it
// in a shape this client cannot read (the server's message is still printed).
func storageExtendsLines(raw []byte) string {
	var body struct {
		StorageExtendsErrors []StorageExtendsError `json:"storageExtendsErrors"`
	}
	if json.Unmarshal(raw, &body) != nil || len(body.StorageExtendsErrors) == 0 {
		return ""
	}
	var order []string
	reasons := map[string][]string{}
	for _, e := range body.StorageExtendsErrors {
		if _, seen := reasons[e.Collection]; !seen {
			order = append(order, e.Collection)
		}
		r := printableToken(e.Reason)
		if text, ok := storageExtendsReasonText[e.Reason]; ok {
			r += " (" + text + ")"
		}
		reasons[e.Collection] = append(reasons[e.Collection], r)
	}
	var b strings.Builder
	b.WriteString("storage extends refused:")
	for _, c := range order {
		fmt.Fprintf(&b, "\n  %s: %s", printableToken(c), strings.Join(reasons[c], "; "))
	}
	return b.String()
}

// withStorageExtendsErrors appends the refusal's storageExtendsErrors lines to
// err's text. It wraps with %w, so the status classification (and the exit
// code) serverError attached is unchanged.
func withStorageExtendsErrors(err error, raw []byte) error {
	lines := storageExtendsLines(raw)
	if lines == "" {
		return err
	}
	return fmt.Errorf("%w\n%s", err, lines)
}
