package validate

import "testing"

// wantOauthBaselineRefusal is the server's oauthMissingBaselineScopeError
// (civitai → src/server/services/block-manifest-validator.service.ts), pinned as
// a LITERAL — not read back from oauthMissingBaselineScopeMessage, which would
// only assert that the implementation equals itself. A reword fails here: pay
// it, and change the server's copy in the same breath.
const wantOauthBaselineRefusal = `auth "oauth" requires the user:read:self scope: this manifest sets "auth" ` +
	`to "oauth" but does not declare user:read:self in "scopes". Every OAuth token carries ` +
	`user:read:self, so without it no OAuth token can be minted for this app — the host falls ` +
	`back to a block token, and APIs that need an OAuth token (the orchestrator, for one) reject ` +
	`that block token with 401. Fix it either way: add "user:read:self" to "scopes", or set ` +
	`"auth" to "block-token".`

func TestOauthBaselineScopeChecks(t *testing.T) {
	cases := []struct {
		name    string
		generic map[string]any
		refused bool
	}{
		{"oauth with another scope only → refused",
			map[string]any{"auth": "oauth", "scopes": []any{"models:read:self"}}, true},
		{"oauth with no scopes → refused",
			map[string]any{"auth": "oauth", "scopes": []any{}}, true},
		{"oauth with user:read:self → accepted",
			map[string]any{"auth": "oauth", "scopes": []any{"models:read:self", "user:read:self"}}, false},
		{"block-token without user:read:self → accepted",
			map[string]any{"auth": "block-token", "scopes": []any{"models:read:self"}}, false},
		{"omitted auth without user:read:self → accepted",
			map[string]any{"scopes": []any{"models:read:self"}}, false},
		// An invalid auth is the schema's finding; the server's predicate is
		// equality with "oauth", so it stays silent here too.
		{"wrong-case auth → silent (schema reports it)",
			map[string]any{"auth": "OAuth", "scopes": []any{}}, false},
		// A non-array scopes is the schema's finding; the server rule sits
		// inside its Array.isArray(scopes) arm.
		{"non-array scopes → silent (schema reports it)",
			map[string]any{"auth": "oauth", "scopes": "user:read:self"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := oauthBaselineScopeChecks(tc.generic)
			if !tc.refused {
				if len(got) != 0 {
					t.Fatalf("want no finding, got %v", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("want exactly 1 finding, got %d: %v", len(got), got)
			}
			if got[0].Message != wantOauthBaselineRefusal {
				t.Errorf("message drifted from the server's sentence:\n got: %s\nwant: %s",
					got[0].Message, wantOauthBaselineRefusal)
			}
			if got[0].Field != "scopes" {
				t.Errorf("field = %q, want %q", got[0].Field, "scopes")
			}
		})
	}
}

// TestOauthBaselineScopeReachesTheRealValidator is the SEAM: the function above
// being right says nothing about whether `civitai app validate` calls it.
func TestOauthBaselineScopeReachesTheRealValidator(t *testing.T) {
	const bad = `{"blockId":"ok-app","name":"x","version":"1.0.0","contentRating":"g","auth":"oauth",` +
		`"scopes":["models:read:self"],"kind":"page","page":{"path":"/","title":"x"},` +
		`"iframe":{"sandbox":"allow-scripts","minHeight":100,"resizable":false}}`
	findings := manifestOnlyFindings(t, bad)
	if len(findings) != 1 || findings[0].Message != wantOauthBaselineRefusal {
		t.Fatalf("want exactly the oauth-baseline refusal from the real ManifestOnly path, got %v", findings)
	}

	// NEGATIVE CONTROL on the same path: the same manifest declaring the scope
	// validates clean, so the row above is red for this rule and no other.
	const ok = `{"blockId":"ok-app","name":"x","version":"1.0.0","contentRating":"g","auth":"oauth",` +
		`"scopes":["models:read:self","user:read:self"],"kind":"page","page":{"path":"/","title":"x"},` +
		`"iframe":{"sandbox":"allow-scripts","minHeight":100,"resizable":false}}`
	for _, f := range manifestOnlyFindings(t, ok) {
		t.Errorf("unexpected finding on the legal manifest: %s: %s", f.Field, f.Message)
	}
}
