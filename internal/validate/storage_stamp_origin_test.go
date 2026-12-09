package validate

import (
	"strings"
	"testing"
)

// storage_stamp_origin_test.go pins the CLI's offline verdict on a collection's
// `stampOrigin` (civitai/civitai#12019, #12065).
//
// 🔴 THE ACCEPT ARM IS THE REGRESSION TEST. Before this re-vendor the
// collection's `additionalProperties: false` refused the `stampOrigin` key for
// every input, so `civitai app validate` rejected every manifest declaring it.

const stampAt = "storage.collections.clips"

// stampManifest is a manifest that is clean apart from the one private
// collection `clips`, whose remaining keys are the raw JSON members in extra.
func stampManifest(extra string) string {
	return docManifest(oneCollection("clips",
		`{"visibility":"private","schema":`+migrationsSchema+`,`+extra+`}`), "apps:storage")
}

func TestStampOriginAccepted(t *testing.T) {
	for _, tc := range []struct{ name, extra string }{
		{"a stamp field alone", `"stampOrigin":"origin"`},
		{"a stamp field beside a migration on another field", `"stampOrigin":"origin","migrations":[{"op":"remove","path":"/legacy"}]`},
		{"a stamp field whose name prefixes a migrated field", `"stampOrigin":"origin","migrations":[{"op":"remove","path":"/originals"}]`},
		{"an acknowledge naming the stamp field", `"stampOrigin":"origin","migrations":[{"op":"acknowledge","path":"/origin","keyword":"type"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertCleanResult(t, tc.name, stampManifest(tc.extra))
		})
	}
}

func TestStampOriginRefused(t *testing.T) {
	t.Run("a stamp field name the schema refuses", func(t *testing.T) {
		assertRefusedUnderMigrations(t, stampManifest(`"stampOrigin":"9origin"`), stampAt+".stampOrigin")
	})
	for _, tc := range []struct{ name, migrations string }{
		{"a remove of the stamp field", `[{"op":"remove","path":"/origin"}]`},
		{"a default below the stamp field", `[{"op":"default","path":"/origin/x","value":1}]`},
		{"a rename from the stamp field", `[{"op":"rename","from":"/origin","to":"/was"}]`},
		{"a rename onto the stamp field", `[{"op":"remove","path":"/legacy"},{"op":"rename","from":"/was","to":"/origin"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := manifestOnlyFindings(t, stampManifest(`"stampOrigin":"origin","migrations":`+tc.migrations))
			var hit bool
			for _, f := range fs {
				if strings.HasPrefix(f.Field, stampAt+".migrations[") &&
					strings.Contains(f.Message, "touches /origin, the stampOrigin field") {
					hit = true
				}
			}
			if !hit {
				t.Fatalf("want the stampOrigin migration refusal, got:%s", describe(fs))
			}
		})
	}
}
