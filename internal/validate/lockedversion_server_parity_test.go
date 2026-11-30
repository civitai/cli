package validate

import (
	"os"
	"path/filepath"
	"testing"
)

// LockedVersion and StrictVersionBelow against the server's reader
// (civitai src/server/services/blocks/sdk-floor.ts lockedSdkVersions) and
// node-semver's strict `valid`, on the inputs where a looser reading used to
// find a version the server does not.

func lockedIn(t *testing.T, file, body, buildCommand string) (string, bool) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return LockedVersion(dir, buildCommand, "@civitai/sdk")
}

func TestLockedVersionNpmFallsBackOnlyWhenTheEntryIsNullish(t *testing.T) {
	for _, tc := range []struct {
		name, lock, want string
	}{
		{"v3 entry", `{"packages":{"node_modules/@civitai/sdk":{"version":"0.31.7"}},"dependencies":{"@civitai/sdk":{"version":"0.29.1"}}}`, "0.31.7"},
		{"no v3 entry: v1", `{"packages":{},"dependencies":{"@civitai/sdk":{"version":"0.29.1"}}}`, "0.29.1"},
		{"v3 entry without version: v1", `{"packages":{"node_modules/@civitai/sdk":{}},"dependencies":{"@civitai/sdk":{"version":"0.29.1"}}}`, "0.29.1"},
		{"v3 version null: v1", `{"packages":{"node_modules/@civitai/sdk":{"version":null}},"dependencies":{"@civitai/sdk":{"version":"0.29.1"}}}`, "0.29.1"},
		{"v3 version empty: none", `{"packages":{"node_modules/@civitai/sdk":{"version":""}},"dependencies":{"@civitai/sdk":{"version":"0.29.1"}}}`, ""},
		{"v3 version a number: none", `{"packages":{"node_modules/@civitai/sdk":{"version":31}},"dependencies":{"@civitai/sdk":{"version":"0.29.1"}}}`, ""},
		{"packages not an object: v1", `{"packages":"x","dependencies":{"@civitai/sdk":{"version":"0.29.1"}}}`, "0.29.1"},
		{"a non-string version ELSEWHERE does not hide ours", `{"packages":{"node_modules/x":{"version":7},"node_modules/@civitai/sdk":{"version":"0.31.7"}}}`, "0.31.7"},
		{"top level not an object: none", `["@civitai/sdk"]`, ""},
	} {
		got, ok := lockedIn(t, "package-lock.json", tc.lock, "")
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("%s: got (%q, %v), want %q", tc.name, got, ok, tc.want)
		}
	}
}

func TestLockedVersionPnpmStopsAtTheFirstSetNamingThePackage(t *testing.T) {
	lock := "lockfileVersion: '9.0'\nimporters:\n  .:\n    dependencies:\n      '@civitai/sdk':\n        specifier: ^0.32.0\n" +
		"    devDependencies:\n      '@civitai/sdk':\n        specifier: ^0.31.0\n        version: 0.31.2\n"
	if got, ok := lockedIn(t, "pnpm-lock.yaml", lock, "pnpm run build"); ok {
		t.Errorf("the first entry has no version, and the server does not read on; got %q", got)
	}
	control := "lockfileVersion: '9.0'\nimporters:\n  .:\n    devDependencies:\n      '@civitai/sdk':\n        specifier: ^0.31.0\n        version: 0.31.2\n"
	if got, ok := lockedIn(t, "pnpm-lock.yaml", control, "pnpm run build"); !ok || got != "0.31.2" {
		t.Errorf("devDependencies alone is read; got (%q, %v)", got, ok)
	}
}

func TestLockedVersionYarnStripsOneQuoteEachSide(t *testing.T) {
	doubled := "\"\"@civitai/sdk@^0.31.0\"\":\n  version \"0.31.7\"\n"
	if got, ok := lockedIn(t, "yarn.lock", doubled, "yarn run build"); ok {
		t.Errorf("a doubly quoted header does not name the package to the server; got %q", got)
	}
	quotedVersion := "\"@civitai/sdk@^0.31.0\":\n  version \"\"0.31.7\"\"\n"
	if got, ok := lockedIn(t, "yarn.lock", quotedVersion, "yarn run build"); !ok || got != `"0.31.7"` {
		t.Errorf("one quote off each end leaves %q, as the server reads it; got (%q, %v)", `"0.31.7"`, got, ok)
	}
	plain := "\"@civitai/sdk@^0.31.0\":\n  version \"0.31.7\"\n"
	if got, ok := lockedIn(t, "yarn.lock", plain, "yarn run build"); !ok || got != "0.31.7" {
		t.Errorf("control: a v1 entry reads; got (%q, %v)", got, ok)
	}
}

// TestStrictVersionBelowJudgesOnlyWhatNodeSemverTakes: each row's verdict was
// measured with node-semver 7.7.2 (`semver.valid(v)`, then
// `semver.lt(v, '0.33.0')`).
func TestStrictVersionBelowJudgesOnlyWhatNodeSemverTakes(t *testing.T) {
	for _, tc := range []struct {
		v         string
		below, ok bool
	}{
		{"0.32.0", true, true},
		{"v0.32.0", true, true},
		{" 0.32.0 ", true, true},
		{"0.32.0-rc.1", true, true},
		{"0.33.0-rc.1", true, true},
		{"0.32.0+b", true, true},
		{"0.33.0", false, true},
		{"0.40.0", false, true},
		{"=0.32.0", false, false},
		{"0.32", false, false},
		{"01.32.0", false, false},
		{"0.032.0", false, false},
		{"0.32.0-01", false, false},
		{"0.32.0-a_b", false, false},
		{"0.32.0-", false, false},
		{"V0.32.0", false, false},
		{"v=0.32.0", false, false},
		{"0.32.0 (x)", false, false},
		{"9007199254740992.0.0", false, false},
	} {
		below, ok := StrictVersionBelow(tc.v, "0.33.0")
		if below != tc.below || ok != tc.ok {
			t.Errorf("StrictVersionBelow(%q) = (%v, %v), want (%v, %v)", tc.v, below, ok, tc.below, tc.ok)
		}
	}
}
