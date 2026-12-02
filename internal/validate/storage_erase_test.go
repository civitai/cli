package validate

import (
	"encoding/json"
	"strings"
	"testing"

	cli "github.com/civitai/cli"
)

// storage_erase_test.go pins `civitai app validate`'s reading of an "erase"
// migration op (civitai #10932). The canonical schema accepts it, but the
// server refuses a manifest declaring ANY erase, at submit and at approve,
// unless erase is on for the app (Flipt `app-blocks-storage-erase`;
// storage-erase-run.service.ts assertStorageEraseAllowed). The CLI cannot see
// the cohort, so it WARNS, as it does for the per-author `hook` rollout.

// eraseWarnings returns the erase-rollout advisories among fs.
func eraseWarnings(fs []Finding) []Finding {
	var out []Finding
	for _, f := range fs {
		if strings.Contains(f.Message, `declares "erase"`) {
			out = append(out, f)
		}
	}
	return out
}

// TestStorageEraseIsARolloutWarning — a well-formed erase op draws ONE warning
// per collection, naming every erase path in declaration order, and never an
// error. The message is a LITERAL, not built from storageEraseRolloutWarning.
func TestStorageEraseIsARolloutWarning(t *testing.T) {
	for _, tc := range []struct {
		name, decl, paths string
	}{
		{"one erase", `{"visibility":"private","migrations":[{"op":"erase","path":"/x"}]}`, `"/x"`},
		{"two erases beside a remove, in declaration order",
			`{"visibility":"private","migrations":[{"op":"erase","path":"/secret/b"},{"op":"remove","path":"/old"},{"op":"erase","path":"/a~1b"}]}`,
			`"/secret/b", "/a~1b"`},
		{"erase on a shared collection",
			`{"visibility":"shared","write":"own","migrations":[{"op":"erase","path":"/email"}]}`, `"/email"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scopes := []string{"apps:storage"}
			if strings.Contains(tc.decl, `"shared"`) {
				scopes = append(scopes, "apps:storage:publish")
			}
			res := manifestOnlyResult(t, docManifest(oneCollection("notes", tc.decl), scopes...))
			if len(res.Errors) != 0 {
				t.Errorf("an erase must not be an ERROR (submit blocks on errors), got:%s", describe(res.Errors))
			}
			if len(res.Warnings) != 1 {
				t.Fatalf("want exactly 1 warning, got %d:%s", len(res.Warnings), describe(res.Warnings))
			}
			at := "storage.collections.notes.migrations"
			want := "storage.collections.notes.migrations declares \"erase\" (" + tc.paths + "), which is in a " +
				"limited rollout: civitai.com refuses any \"erase\" migration op at submit and at approve unless " +
				"erase is enabled for this app, and always on an app's first version. If submit refuses it, use " +
				"\"remove\" instead, which covers the same changes and keeps the stored values unserved. It is a " +
				"warning here, not an error, because whether erase is enabled for this app is known only to civitai.com."
			if got := res.Warnings[0]; got.Message != want || got.Field != at {
				t.Errorf("got  [%s] %s\nwant [%s] %s", got.Field, got.Message, at, want)
			}
		})
	}
}

// TestStorageEraseWarningOnlyForAWellFormedOp — a malformed erase op already
// draws a schema ERROR, so it draws no rollout warning; and a list without an
// erase draws none at all (the accept twin).
func TestStorageEraseWarningOnlyForAWellFormedOp(t *testing.T) {
	for _, tc := range []struct {
		name, migrations string
		wantErr          bool
	}{
		{"remove only (twin)", `[{"op":"remove","path":"/x"}]`, false},
		{"a * segment", `[{"op":"erase","path":"/tags/*"}]`, true},
		{"not a pointer", `[{"op":"erase","path":"x"}]`, true},
		{"the root", `[{"op":"erase","path":""}]`, true},
		{"16 segments", `[{"op":"erase","path":"` + strings.Repeat("/a", 16) + `"}]`, true},
		{"513 characters", `[{"op":"erase","path":"/` + strings.Repeat("a", 512) + `"}]`, true},
		{"an extra key", `[{"op":"erase","path":"/x","keyword":"type"}]`, true},
		{"no path", `[{"op":"erase"}]`, true},
		{"path not a string", `[{"op":"erase","path":1}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := manifestOnlyResult(t, docManifest(oneCollection("notes",
				`{"visibility":"private","migrations":`+tc.migrations+`}`), "apps:storage"))
			if tc.wantErr != (len(res.Errors) > 0) {
				t.Fatalf("wantErr=%v, errors:%s", tc.wantErr, describe(res.Errors))
			}
			if w := eraseWarnings(res.Warnings); len(w) != 0 {
				t.Errorf("want no erase warning, got:%s", describe(w))
			}
		})
	}
	// Boundaries ACCEPTED: 15 segments and 512 characters each draw the warning.
	for _, p := range []string{strings.Repeat("/a", 15), "/" + strings.Repeat("a", 511)} {
		res := manifestOnlyResult(t, docManifest(oneCollection("notes",
			`{"visibility":"private","migrations":[{"op":"erase","path":"`+p+`"}]}`), "apps:storage"))
		if len(res.Errors) != 0 || len(eraseWarnings(res.Warnings)) != 1 {
			t.Errorf("path of %d chars: want no error and the warning, got errors:%s warnings:%s",
				len(p), describe(res.Errors), describe(res.Warnings))
		}
	}
}

// TestVendoredSchemaStillStatesTheEraseGate — DRIFT guard: the vendored
// canonical's erase op still says the platform enables it per app. When that
// sentence goes, re-read storageEraseRolloutWarning on the re-vendor PR.
func TestVendoredSchemaStillStatesTheEraseGate(t *testing.T) {
	var doc struct {
		Defs struct {
			Op struct {
				OneOf []struct {
					Properties struct {
						Op struct {
							Const       string `json:"const"`
							Description string `json:"description"`
						} `json:"op"`
					} `json:"properties"`
				} `json:"oneOf"`
			} `json:"storageMigrationOp"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(cli.SchemaJSON, &doc); err != nil {
		t.Fatalf("vendored schema: %v", err)
	}
	var desc string
	found := 0
	for _, m := range doc.Defs.Op.OneOf {
		if m.Properties.Op.Const == "erase" {
			desc = strings.Join(strings.Fields(m.Properties.Op.Description), " ")
			found++
		}
	}
	if found != 1 {
		t.Fatalf("want exactly one erase member in $defs.storageMigrationOp.oneOf, found %d", found)
	}
	const sentence = "Refused at submit unless the platform has enabled erase for the app."
	if !strings.Contains(desc, sentence) {
		t.Errorf("the vendored erase op no longer says:\n  %s\nre-read storageEraseRolloutWarning.\n  now: %s", sentence, desc)
	}
}
