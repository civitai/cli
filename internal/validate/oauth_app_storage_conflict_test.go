package validate

import (
	"strings"
	"testing"
)

// wantOauthAppStorageConflictRefusal is the server's oauthAppStorageConflictError
// (civitai → src/server/services/block-manifest-validator.service.ts), pinned as
// a LITERAL — not read back from oauthAppStorageConflictMessage, which would
// only assert that the implementation equals itself. A reword fails here: pay
// it, and change the server's copy in the same breath.
const wantOauthAppStorageConflictRefusal = `auth "oauth" cannot be combined with app storage: this ` +
	`manifest declares apps:storage:read. App storage is served to a BLOCK TOKEN only today — ` +
	`an auth "oauth" app is minted an opaque OAuth access token instead of a block JWT, and ` +
	`the app-storage resolvers re-verify that bearer as a block JWT, so every storage read ` +
	`and write returns 401 as soon as a viewer signs in (it appears to work while signed out, ` +
	`because an anonymous viewer is still minted a block JWT). Fix it either way: set "auth" ` +
	`to "block-token", or remove apps:storage:read from "scopes". This is a CURRENT ` +
	`limitation, not a permanent one — teaching the app-storage resolvers to accept the ` +
	`claims the block-scope middleware has already resolved is the intended fix, and this ` +
	`rule is expected to be lifted then.`

// wantConflictNamed renders the server's pinned sentence for a different
// conflict list without calling the implementation's formatter.
func wantConflictNamed(named string) string {
	return strings.ReplaceAll(wantOauthAppStorageConflictRefusal, "apps:storage:read", named)
}

func TestOauthAppStorageConflictChecks(t *testing.T) {
	cases := []struct {
		name    string
		generic map[string]any
		refused bool
		want    string // overrides the pinned literal when non-empty
	}{
		{"oauth with apps:storage:read → refused",
			map[string]any{"auth": "oauth", "scopes": []any{"user:read:self", "apps:storage:read"}}, true, wantOauthAppStorageConflictRefusal},
		{"oauth with bare apps:storage → refused naming it",
			map[string]any{"auth": "oauth", "scopes": []any{"apps:storage"}}, true, wantConflictNamed("apps:storage")},
		{"oauth with all seven storage scopes names them in declaration order",
			map[string]any{"auth": "oauth", "scopes": []any{
				"apps:storage:import", "apps:storage:shared:read", "apps:storage",
				"apps:storage:write", "apps:storage:shared:write", "apps:storage:publish", "apps:storage:read"}},
			true, wantConflictNamed("apps:storage:import, apps:storage:shared:read, apps:storage, " +
				"apps:storage:write, apps:storage:shared:write, apps:storage:publish, apps:storage:read")},
		{"oauth with a repeated storage scope keeps the repeat (server filter does not dedupe)",
			map[string]any{"auth": "oauth", "scopes": []any{"apps:storage:read", "apps:storage:read"}},
			true, wantConflictNamed("apps:storage:read, apps:storage:read")},
		{"non-string entries are ignored beside a conflicting scope",
			map[string]any{"auth": "oauth", "scopes": []any{42, "apps:storage:write"}},
			true, wantConflictNamed("apps:storage:write")},
		{"oauth with only non-storage scopes → accepted",
			map[string]any{"auth": "oauth", "scopes": []any{"user:read:self", "models:read:self"}}, false, ""},
		{"block-token with apps:storage:read → accepted",
			map[string]any{"auth": "block-token", "scopes": []any{"apps:storage:read"}}, false, ""},
		{"omitted auth with apps:storage:read → accepted",
			map[string]any{"scopes": []any{"apps:storage:read"}}, false, ""},
		// An invalid auth is the schema's finding; the server's predicate is
		// equality with "oauth", so it stays silent here too.
		{"wrong-case auth → silent (schema reports it)",
			map[string]any{"auth": "OAuth", "scopes": []any{"apps:storage:read"}}, false, ""},
		// A non-array scopes is the schema's finding; the server rule sits
		// inside its Array.isArray(scopes) arm.
		{"non-array scopes → silent (schema reports it)",
			map[string]any{"auth": "oauth", "scopes": "apps:storage:read"}, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := oauthAppStorageConflictChecks(tc.generic)
			if !tc.refused {
				if len(got) != 0 {
					t.Fatalf("want no finding, got %v", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("want exactly 1 finding, got %d: %v", len(got), got)
			}
			if got[0].Message != tc.want {
				t.Errorf("message drifted from the server's sentence:\n got: %s\nwant: %s",
					got[0].Message, tc.want)
			}
			if got[0].Field != "scopes" {
				t.Errorf("field = %q, want %q", got[0].Field, "scopes")
			}
		})
	}
}

// TestAppStorageScopesMatchTheSchemaFamily pins APP_STORAGE_SCOPES to the
// vendored schema's scope enum, filtered the way the server derives its set
// (isAppStorageScope: `apps:storage` itself or anything under `apps:storage:`).
// A re-vendor that adds a storage scope fails here until the Go set gains it,
// and dropping a member from the Go set fails here too — the hand-kept list
// cannot drift in either direction unnoticed.
func TestAppStorageScopesMatchTheSchemaFamily(t *testing.T) {
	want := map[string]struct{}{}
	for _, s := range schemaEnum(t, "properties", "scopes", "items", "enum") {
		if s == "apps:storage" || strings.HasPrefix(s, "apps:storage:") {
			want[s] = struct{}{}
		}
	}
	if len(want) == 0 {
		t.Fatal("the schema's scope enum has no apps:storage* entry — the filter or the schema path is wrong")
	}
	for s := range want {
		if _, ok := APP_STORAGE_SCOPES[s]; !ok {
			t.Errorf("schema declares app-storage scope %q but APP_STORAGE_SCOPES lacks it", s)
		}
	}
	for s := range APP_STORAGE_SCOPES {
		if _, ok := want[s]; !ok {
			t.Errorf("APP_STORAGE_SCOPES has %q, which is not an apps:storage* scope in the schema", s)
		}
	}
}

// TestOauthAppStorageConflictReachesTheRealValidator is the SEAM: the function
// above being right says nothing about whether `civitai app validate` calls it.
// The three manifests are the issue's closing condition: the refusal, and two
// positive controls proving the check discriminates rather than refusing
// everything.
func TestOauthAppStorageConflictReachesTheRealValidator(t *testing.T) {
	const base = `{"blockId":"ok-app","name":"x","version":"1.0.0","contentRating":"g",` +
		`"kind":"page","page":{"path":"/","title":"x"},` +
		`"iframe":{"sandbox":"allow-scripts","minHeight":100,"resizable":false}`

	const bad = base + `,"auth":"oauth","scopes":["user:read:self","apps:storage:read"]}`
	findings := manifestOnlyFindings(t, bad)
	if len(findings) != 1 || findings[0].Message != wantOauthAppStorageConflictRefusal {
		t.Fatalf("want exactly the oauth/app-storage refusal from the real ManifestOnly path, got %v", findings)
	}
	if findings[0].Field != "scopes" {
		t.Errorf("field = %q, want %q", findings[0].Field, "scopes")
	}

	// NEGATIVE CONTROL 1: the SAME manifest without the storage scope validates
	// clean, so the refusal above is for this rule and no other.
	const oauthOnly = base + `,"auth":"oauth","scopes":["user:read:self"]}`
	for _, f := range manifestOnlyFindings(t, oauthOnly) {
		t.Errorf("unexpected finding on the legal oauth-only manifest: %s: %s", f.Field, f.Message)
	}

	// NEGATIVE CONTROL 2: the SAME storage scope under block-token validates
	// clean, so the check gates the combination and not the storage scope.
	const blockToken = base + `,"auth":"block-token","scopes":["apps:storage:read"]}`
	for _, f := range manifestOnlyFindings(t, blockToken) {
		t.Errorf("unexpected finding on the legal block-token manifest: %s: %s", f.Field, f.Message)
	}
}
