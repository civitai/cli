package cmd

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Parity with civitai's platform-update-containment.test.ts "dependency files"
// cases, on its own fixture (testdata generated from
// platform-update-dependency-files.fixture.ts).
func TestPlatformUpdateDependencyContainmentParity(t *testing.T) {
	b := func(s string) []byte { return []byte(s) }
	gaps := func(p, want, base, have string) ([]string, bool) {
		g, ok := puDependencyGaps(p, b(want), b(base), b(have))
		sort.Strings(g)
		return g, ok
	}
	pkg := func(n string) string { return depFixture(t, n+".package.json") }
	lock := func(n string) string { return depFixture(t, n+".pnpm-lock.yaml") }

	// The owner's later dev-only bumps: the line rule cannot hold the lockfile,
	// the dependency reading holds both.
	if puPathHolds(b(lock("update")), b(lock("base")), b(lock("owner"))) {
		t.Fatal("CONTROL: the line rule should not hold the owner's lockfile")
	}
	for _, f := range []string{"package.json", "pnpm-lock.yaml"} {
		read := pkg
		if f == "pnpm-lock.yaml" {
			read = lock
		}
		if !puHolds(f, b(read("update")), b(read("base")), b(read("owner"))) {
			t.Errorf("%s: the owner's bundle should hold the update", f)
		}
	}
	// pnpm 11+ two-document lockfile.
	if !puHolds("pnpm-lock.yaml", b(lock("update.two-docs")), b(lock("base.two-docs")), b(lock("owner.two-docs"))) {
		t.Error("two-document lockfile should hold")
	}
	// An older @civitai/sdk: both files miss it, named as the server names it.
	if g, ok := gaps("package.json", pkg("update"), pkg("base"), pkg("old-sdk")); !ok ||
		strings.Join(g, "|") != "package.json: @civitai/sdk (dependencies) must be 0.34.0, bundle has 0.33.7" {
		t.Errorf("package.json gaps = %q (%v)", g, ok)
	}
	if g, ok := gaps("pnpm-lock.yaml", lock("update"), lock("base"), lock("old-sdk")); !ok ||
		strings.Join(g, "|") != "pnpm-lock.yaml: @civitai/sdk must resolve to 0.34.0, bundle has 0.33.7" {
		t.Errorf("pnpm-lock.yaml gaps = %q (%v)", g, ok)
	}
	// Only the lockfile behind.
	if g, ok := gaps("pnpm-lock.yaml", lock("update"), lock("base"), lock("lock-behind")); !ok ||
		strings.Join(g, "|") != "pnpm-lock.yaml: @civitai/blocks-react must resolve to 0.88.0, bundle has 0.87.9" {
		t.Errorf("lock-behind gaps = %q (%v)", g, ok)
	}
	// Unparseable lockfile: fail closed (the reading does not apply).
	broken := lock("owner") + "\n  '@civitai/sdk@0.34.0: {[unclosed\n"
	if _, ok := gaps("pnpm-lock.yaml", lock("update"), lock("base"), broken); ok || puHolds("pnpm-lock.yaml", b(lock("update")), b(lock("base")), b(broken)) {
		t.Error("an unparseable lockfile must not hold")
	}
	// Key order and other keys do not matter in package.json.
	var owner map[string]any
	if err := json.Unmarshal(b(pkg("owner")), &owner); err != nil {
		t.Fatal(err)
	}
	owner["scripts"].(map[string]any)["lint"] = "eslint ."
	reordered, _ := json.Marshal(owner) // Go sorts keys: a different order
	if !puHolds("package.json", b(pkg("update")), b(pkg("base")), reordered) {
		t.Error("reordered package.json with an extra script should hold")
	}
	// A dependency the update removes must be gone.
	withPad := func(s string) []byte {
		var m map[string]any
		_ = json.Unmarshal(b(s), &m)
		m["optionalDependencies"] = map[string]any{"left-pad": "^1.3.0"}
		out, _ := json.Marshal(m)
		return out
	}
	if g, ok := puDependencyGaps("package.json", b(pkg("update")), withPad(pkg("base")), withPad(pkg("owner"))); !ok ||
		strings.Join(g, "|") != "package.json: left-pad (optionalDependencies) must be removed, bundle has ^1.3.0" {
		t.Errorf("removed-dependency gaps = %q (%v)", g, ok)
	}
	// By file name only, at any depth.
	if puHolds("deps.yaml", b(lock("update")), b(lock("base")), b(lock("owner"))) {
		t.Error("another file name must keep the line rule")
	}
	if !puHolds("app/pnpm-lock.yaml", b(lock("update")), b(lock("base")), b(lock("owner"))) {
		t.Error("a lockfile in a subdirectory gets the dependency reading")
	}
	// The alias fan-out: not walked, so not held.
	var bomb strings.Builder
	bomb.WriteString("lockfileVersion: '9.0'\nimporters:\n  .:\n    dependencies: &d\n")
	for i := 0; i < 300; i++ {
		bomb.WriteString("      p" + strconv.Itoa(i) + ": {specifier: ^1.0." + strconv.Itoa(i) + ", version: 1.0." + strconv.Itoa(i) + "}\n")
	}
	for i := 0; i < 300; i++ {
		bomb.WriteString("  i" + strconv.Itoa(i) + ":\n    dependencies: *d\n")
	}
	if puHolds("pnpm-lock.yaml", b(lock("update")), b(lock("base")), b(bomb.String())) {
		t.Error("an alias fan-out lockfile must not hold")
	}
}
