package validate

import (
	"encoding/json"
	"strings"
	"testing"
)

// storage_read_hooks_test.go pins `civitai app validate`'s reading of a
// collection's `readHook` against civitai #11246 / #11270, which added it beside
// the write `hook` with the same shape and file rules, behind the `readHooks`
// feature switch, which ships OFF:
//
//   - a readHook the server's parseHook (kind "read") accepts draws the
//     "not available yet" FEATURE-GATE WARNING, in the server's words;
//   - a readHook whose file is inside the manifest's `outputDir` is the
//     server's HARD ERROR, the same one the write hook draws, at `.readHook.file`;
//   - a readHook beside `registry` is refused (by the vendored schema).

func readHookDecl(file string) string {
	return `{"visibility":"private","readHook":{"file":"` + file + `","sha256":"` + testHookSHA + `"}}`
}

// TestStorageReadHookIsNotAvailableYet — a well-formed readHook is refused at
// submit today (`readHooks` is off). The CLI warns, never errors, in the
// server's text: notYet(`${at}.readHook`, 'read hooks', 'remove readHook').
// The message is a LITERAL, not built from storageNotYet.
func TestStorageReadHookIsNotAvailableYet(t *testing.T) {
	for _, tc := range []struct {
		name, collection, decl, twin string
		scopes                       []string
	}{
		{
			name: "readHook with timeoutMs", collection: "board",
			decl:   `{"visibility":"shared","write":"own","readHook":{"file":"hooks/board-view.js","sha256":"` + testHookSHA + `","timeoutMs":500}}`,
			twin:   `{"visibility":"shared","write":"own"}`,
			scopes: []string{"apps:storage", "apps:storage:publish"},
		},
		// The server allows a readHook on a viewer-keyed (keyedBy) collection.
		{
			name: "readHook on a viewer-keyed collection", collection: "votes",
			decl:   `{"visibility":"shared","write":"own","keyedBy":"viewer","readHook":{"file":"hooks/vote-view.mjs","sha256":"` + testHookSHA + `"}}`,
			twin:   `{"visibility":"shared","write":"own","keyedBy":"viewer"}`,
			scopes: []string{"apps:storage", "apps:storage:publish"},
		},
		// Exactly APP_STORAGE_HOOK_FILE_MAX_LENGTH (200) characters: the bound is inclusive.
		{
			name: "readHook with a 200-character file", collection: "long_path",
			decl:   readHookDecl("h/" + strings.Repeat("a", 195) + ".js"),
			twin:   `{"visibility":"private"}`,
			scopes: []string{"apps:storage"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			twin := manifestOnlyResult(t, docManifest(oneCollection(tc.collection, tc.twin), tc.scopes...))
			if len(twin.Errors) != 0 || len(twin.Warnings) != 0 {
				t.Errorf("accept twin: want nothing, got errors:%s\n warnings:%s",
					describe(twin.Errors), describe(twin.Warnings))
			}
			res := manifestOnlyResult(t, docManifest(oneCollection(tc.collection, tc.decl), tc.scopes...))
			if len(res.Errors) != 0 {
				t.Errorf("a readHook must not be an ERROR (submit blocks on errors), got:%s", describe(res.Errors))
			}
			if len(res.Warnings) != 1 {
				t.Fatalf("want exactly 1 warning, got %d:%s", len(res.Warnings), describe(res.Warnings))
			}
			at := "storage.collections." + tc.collection + ".readHook"
			want := at + " is not available yet — read hooks arrive in a later phase of App Storage; " +
				"remove readHook. civitai.com refuses this at submit today; it is a warning here, not an " +
				"error, because the platform enables these features with a server-side switch and a CLI " +
				"already installed must not refuse a manifest the server has started to accept."
			if got := res.Warnings[0]; got.Message != want || got.Field != at {
				t.Errorf("got  [%s] %s\nwant [%s] %s", got.Field, got.Message, at, want)
			}
		})
	}
}

// TestStorageReadHookGateOrderMirrorsTheServer — the server gates only a
// readHook its parseHook accepted, so a malformed one gets the shape error (the
// schema's here) and never the gate.
func TestStorageReadHookGateOrderMirrorsTheServer(t *testing.T) {
	for _, tc := range []struct{ name, decl string }{
		{"malformed sha256", `{"visibility":"private","readHook":{"file":"hooks/v.js","sha256":"ABC"}}`},
		{"timeoutMs 501", `{"visibility":"private","readHook":{"file":"hooks/v.js","sha256":"` + testHookSHA + `","timeoutMs":501}}`},
		{"timeoutMs 0", `{"visibility":"private","readHook":{"file":"hooks/v.js","sha256":"` + testHookSHA + `","timeoutMs":0}}`},
		{"file not a .js module", `{"visibility":"private","readHook":{"file":"hooks/v.ts","sha256":"` + testHookSHA + `"}}`},
		{"file of 201 characters", `{"visibility":"private","readHook":{"file":"h/` + strings.Repeat("a", 196) + `.js","sha256":"` + testHookSHA + `"}}`},
		{"file inside node_modules", `{"visibility":"private","readHook":{"file":"node_modules/x/v.js","sha256":"` + testHookSHA + `"}}`},
		{"without sha256", `{"visibility":"private","readHook":{"file":"hooks/v.js"}}`},
		{"unknown key", `{"visibility":"private","readHook":{"file":"hooks/v.js","sha256":"` + testHookSHA + `","decide":"x"}}`},
		{"not an object", `{"visibility":"private","readHook":"hooks/v.js"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := manifestOnlyResult(t, docManifest(oneCollection("board", tc.decl), "apps:storage"))
			if len(res.Errors) == 0 {
				t.Fatal("the schema accepted it — this row no longer exercises the ordering")
			}
			if g := gateWarnings(res.Warnings); len(g) != 0 {
				t.Errorf("read-hook gate fired on a value the server rejects for another reason first:%s", describe(g))
			}
		})
	}
}

// TestStorageReadHookFileInsideOutputDirIsRefused — parseHook's outputDir
// refusal applies to `readHook` exactly as to `hook` (one parser, kind "read"):
// a refused readHook draws the error at `<readHook>.file` and NOT the gate
// warning (parseHook returned null); an accepted one draws no error and the gate.
func TestStorageReadHookFileInsideOutputDirIsRefused(t *testing.T) {
	for _, tc := range []struct {
		outputDir, file string
		refused         bool
	}{
		{"dist", "dist/hooks/view.js", true},
		{"./dist/", "dist/view.js", true},
		{".", "hooks/view.js", true},
		{"build/web", "build/web/view.mjs", true},
		{"dist", "dist-hooks/view.js", false},
		{"dist", "dist2/view.js", false},
		{"build/web", "build/view.js", false},
	} {
		t.Run(tc.outputDir+" | "+tc.file, func(t *testing.T) {
			res := manifestOnlyResult(t, builtManifest(tc.outputDir, oneCollection("cards", readHookDecl(tc.file)), "apps:storage"))
			gate := gateWarnings(res.Warnings)
			if !tc.refused {
				if len(res.Errors) != 0 {
					t.Errorf("want no error, got:%s", describe(res.Errors))
				}
				if len(gate) != 1 || gate[0].Field != "storage.collections.cards.readHook" {
					t.Errorf("an accepted readHook draws the gate warning, got:%s", describe(res.Warnings))
				}
				return
			}
			fileJSON, _ := json.Marshal(tc.file)
			want := "storage.collections.cards.readHook.file " + string(fileJSON) +
				" is inside the build output (outputDir) — a hook must be a committed source file of the " +
				"bundle, shipped verbatim, so its sha256 can be checked at submit"
			if len(res.Errors) != 1 || res.Errors[0].Message != want ||
				res.Errors[0].Field != "storage.collections.cards.readHook.file" {
				t.Errorf("want exactly [storage.collections.cards.readHook.file] %s\ngot %d:%s", want, len(res.Errors), describe(res.Errors))
			}
			if len(gate) != 0 {
				t.Errorf("a refused readHook must not also draw the gate warning, got:%s", describe(gate))
			}
		})
	}
}

// TestStorageHookAndReadHookOutputDirAreEachReported — the two keys are parsed
// independently, so a collection with BOTH inside outputDir gets two errors,
// one per key, and neither key's error stands in for the other's.
func TestStorageHookAndReadHookOutputDirAreEachReported(t *testing.T) {
	decl := `{"visibility":"private","hook":{"file":"dist/guard.js","sha256":"` + testHookSHA +
		`"},"readHook":{"file":"dist/view.js","sha256":"` + testHookSHA + `"}}`
	res := manifestOnlyResult(t, builtManifest("dist", oneCollection("cards", decl), "apps:storage"))
	got := map[string]bool{}
	for _, f := range res.Errors {
		got[f.Field] = true
	}
	if len(res.Errors) != 2 || !got["storage.collections.cards.hook.file"] || !got["storage.collections.cards.readHook.file"] {
		t.Errorf("want exactly the hook.file and readHook.file outputDir errors, got:%s", describe(res.Errors))
	}
}

// TestStorageReadHookBesideRegistryIsRefused — the vendored schema refuses
// `registry` on a collection that declares a `readHook` (the registry export is
// read with no viewer). The server's parser says the same once `readHooks` is on.
func TestStorageReadHookBesideRegistryIsRefused(t *testing.T) {
	decl := `{"visibility":"shared","write":"own","registry":"public","readHook":{"file":"hooks/v.js","sha256":"` + testHookSHA + `"}}`
	res := manifestOnlyResult(t, docManifest(oneCollection("board", decl), "apps:storage", "apps:storage:publish"))
	found := false
	for _, f := range res.Errors {
		if f.Field == "storage.collections.board.registry" {
			found = true
		}
	}
	if !found {
		t.Errorf("want a schema error at storage.collections.board.registry, got:%s", describe(res.Errors))
	}
	// Control: the same collection without readHook draws no registry ERROR (only its gate warning).
	ctl := `{"visibility":"shared","write":"own","registry":"public"}`
	res = manifestOnlyResult(t, docManifest(oneCollection("board", ctl), "apps:storage", "apps:storage:publish"))
	if len(res.Errors) != 0 {
		t.Errorf("control: registry without readHook must not error, got:%s", describe(res.Errors))
	}
}
