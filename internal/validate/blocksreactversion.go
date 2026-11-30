package validate

// blocksreactversion.go is the VERSION GATE on the SDK-mount finding
// (readyack.go's sdkMountChecks).
//
// WHY IT EXISTS. The SDK-mount finding is true only for `@civitai/blocks-react`
// versions BEFORE civitai/civitai-app-starters#632 ("every hook connects the
// transport at mount"). On a release carrying that fix every hook connects in a
// mount effect, so an app using only `useBuzzWorkflow` acks correctly — and an
// ungated finding would be a false warning (rc=1 under `--strict`) at a correct
// app, the expensive direction.
//
// 🔴 THE GATE IS A KNOWN UPPER BOUND, NOT THE FIX RELEASE. It fires only for a
// lockfile-resolved version <= blocksReactLastPreFixVersion, the newest release
// MEASURED to lack the fix. The alternative — "below the first release carrying
// #632" — needs a number that does not exist until #632 publishes, and a
// placeholder for it would ship CLI binaries (releases are near-daily) that
// false-warn at every correct app on the fixed SDK for as long as anyone runs
// them. The upper bound's only error is the CHEAP one: a pre-fix release
// published AFTER 0.72.0 but before #632 ships is not covered, and apps on it
// get silence (a false negative).
//
// WHY THE LOCKFILE, NOT package.json. The range in package.json does not say
// what is installed: `page-money` scaffolds `^0.71.0`, and on 0.x a caret stays
// inside the minor, so `^0.71.0` never resolves to a 0.72.x fix — while `^0.72.0`
// may resolve either side of it. The lockfile is what the platform build
// installs from (`npm ci` / frozen installs; lockfile.go makes it mandatory), so
// it is the version that actually ships.
//
// "CANNOT OBSERVE" IS SILENCE. A lockfile that is
// missing, unreadable, over the size cap, unparseable, has no entry for the
// package, or resolves it to more than one version gives no version — and the
// finding stays quiet (a false negative, the cheap direction; a missing lockfile
// is already a hard error from lockfileChecks).

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/civitai/cli/internal/blockproto"
	"gopkg.in/yaml.v3"
)

// blocksReactLastPreFixVersion is the newest `@civitai/blocks-react` release
// measured to LACK civitai/civitai-app-starters#632: npm `latest` on 2026-10-12,
// whose hook source is identical to civitai-app-starters 14bde2eb (the commit
// the mount-connecting set was derived from), and whose published
// dist/hooks/useBuzzWorkflow.js reaches getTransport() only inside its returned
// functions. Raise it only after measuring a newer release the same way; never
// set it to a release that contains #632.
const blocksReactLastPreFixVersion = "0.72.0"

// blocksReactPreFix reports whether the SDK-mount finding applies to the
// project in dir: its lockfile resolves `@civitai/blocks-react` to a version
// <= lastPreFix. A pre-release orders per SemVer — 0.72.0-rc.1 is BELOW 0.72.0
// (pre-fix, fires), 0.72.1-next.0 is ABOVE it (unmeasured, silent).
// Taking `lastPreFix` as a parameter keeps the comparison testable at other
// bounds.
func blocksReactPreFix(dir, buildCommand, lastPreFix string) bool {
	bound, ok := parseSemver(lastPreFix)
	if !ok {
		return false
	}
	locked, ok := lockedBlocksReactVersion(dir, buildCommand)
	if !ok {
		return false
	}
	v, ok := parseSemver(locked)
	if !ok {
		return false
	}
	return !bound.less(v)
}

// lockedBlocksReactVersion returns the version of `@civitai/blocks-react` that
// the lockfile the platform build installs from resolves the app's DIRECT
// dependency to. The lockfile is chosen exactly as lockfileChecks chooses it
// (packageManagerFor on buildCommand).
func lockedBlocksReactVersion(dir, buildCommand string) (string, bool) {
	return LockedVersion(dir, buildCommand, blockproto.BlocksReactPackage)
}

// LockedVersion returns the version of the package `name` that the lockfile
// the platform build installs from resolves the app's DIRECT dependency to —
// the INSTALLED version, not package.json's range. The lockfile is chosen
// exactly as lockfileChecks chooses it (packageManagerFor on buildCommand), and
// every case that cannot name one version (no lockfile, symlinked, over the
// size cap, unparseable, no entry, or more than one version in a yarn.lock)
// answers ("", false).
//
// `app submit`'s outdated-SDK guard reads it too, so the version that check
// refuses on is the one this file's SDK-mount gate already reads.
func LockedVersion(dir, buildCommand, name string) (string, bool) {
	pm := packageManagerFor(strings.TrimSpace(buildCommand))
	path := filepath.Join(dir, pm.lockfile)
	// Same gate as lockfileContentDefect: a symlinked lockfile is not in the
	// submitted bundle, and an oversized one is not read.
	if !regularFileExists(path) {
		return "", false
	}
	info, err := os.Lstat(path)
	if err != nil || info.Size() > maxLockfileBytes {
		return "", false
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	for bytes.HasPrefix(body, []byte("\xef\xbb\xbf")) {
		body = body[3:]
	}
	switch pm.name {
	case pmPnpm.name:
		return pnpmLockedVersion(body, name)
	case pmYarn.name:
		return yarnLockedVersion(body, name)
	default:
		return npmLockedVersion(body, name)
	}
}

// LockfileFor names the lockfile, and the package-manager command that
// upgrades a dependency, for a project built by buildCommand — the same
// choice LockedVersion reads from.
func LockfileFor(buildCommand string) (lockfile, addCmd string) {
	pm := packageManagerFor(strings.TrimSpace(buildCommand))
	return pm.lockfile, pm.addCmd
}

// VersionBelow reports whether installed orders BELOW minimum under SemVer
// precedence (a pre-release of the minimum is below it). ok is false when
// either is not a MAJOR.MINOR.PATCH[-PRE][+BUILD] version, and the caller
// then judges neither way.
func VersionBelow(installed, minimum string) (below, ok bool) {
	have, ok1 := parseSemver(installed)
	want, ok2 := parseSemver(minimum)
	if !ok1 || !ok2 {
		return false, false
	}
	return have.less(want), true
}

// npmLockedVersion reads package-lock.json: `packages["node_modules/<name>"]`
// (lockfileVersion 2 and 3), falling back to the v1 `dependencies[<name>]`.
// Only the ROOT install is read — a copy nested under another package is not
// the one the app imports.
//
// 🔴 THE FALLBACK IS THE SERVER'S `??`, NOT "EMPTY → TRY THE NEXT". civitai's
// npmLockfile (src/server/services/blocks/sdk-floor.ts) reads
// `packages[…]?.version ?? dependencies[…]?.version`, so it falls back only when
// the v2/v3 entry or its version is ABSENT or null. A present `"version": ""`
// (or a non-string) stops there and resolves nothing; reading on to the v1
// entry would find a version the server never reads, and the storage SDK floor
// refuses on it with no override.
func npmLockedVersion(body []byte, name string) (string, bool) {
	var lock json.RawMessage
	if err := json.Unmarshal(body, &lock); err != nil {
		return "", false
	}
	v, ok := jsonMember(jsonMember2(lock, "packages", "node_modules/"+name), "version")
	if !ok {
		v, ok = jsonMember(jsonMember2(lock, "dependencies", name), "version")
	}
	if !ok {
		return "", false
	}
	var s string
	if json.Unmarshal(v, &s) != nil || s == "" {
		return "", false
	}
	return s, true
}

// jsonMember is JavaScript's `raw?.[key]` over JSON, as the nullish test sees
// it: the member's value when raw is an object that has key and the value is
// not null; otherwise (raw absent, not an object, no such key, or null) false.
// A duplicated key keeps its LAST value, as JSON.parse does.
func jsonMember(raw json.RawMessage, key string) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil, false
	}
	v, ok := obj[key]
	if !ok || string(bytes.TrimSpace(v)) == "null" {
		return nil, false
	}
	return v, true
}

// jsonMember2 is `raw?.[a]?.[b]`; nil when either step is nullish.
func jsonMember2(raw json.RawMessage, a, b string) json.RawMessage {
	first, ok := jsonMember(raw, a)
	if !ok {
		return nil
	}
	second, _ := jsonMember(first, b)
	return second
}

// pnpmLockedVersion reads pnpm-lock.yaml's LAST YAML document (the project
// lockfile; see the decode loop below). The direct dependency's resolved
// version sits under `importers["."]` (lockfile v6+ with importers, and v9) or
// at the top level (single-project v5/v6), either as a bare string (v5) or as
// `{specifier, version}` (v6+). A peer suffix — `0.71.0(react@19.0.0)` (v6+) or
// `0.71.0_react@19.0.0` (v5) — is stripped.
func pnpmLockedVersion(body []byte, name string) (string, bool) {
	type depSets struct {
		Dependencies    map[string]yaml.Node `yaml:"dependencies"`
		DevDependencies map[string]yaml.Node `yaml:"devDependencies"`
	}
	var lock struct {
		Dependencies    map[string]yaml.Node `yaml:"dependencies"`
		DevDependencies map[string]yaml.Node `yaml:"devDependencies"`
		Importers       map[string]depSets   `yaml:"importers"`
	}
	// pnpm 11+ may write TWO documents: a leading one (pnpm's own version and
	// config dependencies, which also carries importers["."]) and then the
	// project lockfile, always LAST. yaml.Unmarshal reads only the first, so
	// every document is decoded and the last one kept — the same choice the
	// server-side SDK floor check makes. Broken YAML in any document, or a last
	// document that is not a mapping, is unreadable; an empty file has no
	// document and resolves nothing.
	dec := yaml.NewDecoder(bytes.NewReader(body))
	var last yaml.Node
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", false
		}
		last = doc
	}
	// An empty file leaves last as the zero Node, which decodes to an empty
	// lockfile: no entry, no version.
	if err := last.Decode(&lock); err != nil {
		return "", false
	}
	sets := []depSets{{lock.Dependencies, lock.DevDependencies}}
	if root, ok := lock.Importers["."]; ok {
		sets = append([]depSets{root}, sets...)
	}
	for _, s := range sets {
		for _, m := range []map[string]yaml.Node{s.Dependencies, s.DevDependencies} {
			n, ok := m[name]
			if !ok {
				continue
			}
			var v string
			switch n.Kind {
			case yaml.ScalarNode:
				v = n.Value
			case yaml.MappingNode:
				var e struct {
					Version string `yaml:"version"`
				}
				if n.Decode(&e) != nil {
					return "", false
				}
				v = e.Version
			}
			if i := strings.IndexAny(v, "(_"); i >= 0 {
				v = v[:i]
			}
			// The FIRST set that names the package answers, version or not, as
			// the server's pnpmLockfile returns pnpmResolvedVersion of the first
			// entry it finds: an entry with no version does not read on to
			// devDependencies or the top level.
			return v, v != ""
		}
	}
	return "", false
}

// yarnLockedVersion reads yarn.lock, v1 (`"name@^1":` then `  version "1.0.0"`)
// and berry (`"name@npm:^1":` then `  version: 1.0.0`). Every entry whose header
// names the package is read; more than one DISTINCT version means we cannot say
// which one the app imports, so it is unobservable.
func yarnLockedVersion(body []byte, name string) (string, bool) {
	found := map[string]bool{}
	inEntry := false
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			inEntry = false
			header := strings.TrimSuffix(line, ":")
			for _, spec := range strings.Split(header, ",") {
				// ONE quote off each end, as the server's `replace(/^"|"$/g, '')`.
				spec = trimOneQuote(strings.TrimSpace(spec))
				if strings.HasPrefix(spec, name+"@") {
					inEntry = true
				}
			}
			continue
		}
		if !inEntry {
			continue
		}
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "version") {
			continue
		}
		v := strings.TrimSpace(strings.TrimPrefix(t, "version"))
		v = strings.TrimSpace(strings.TrimPrefix(v, ":"))
		v = trimOneQuote(v)
		if v != "" {
			found[v] = true
		}
	}
	if len(found) != 1 {
		return "", false
	}
	for v := range found {
		return v, true
	}
	return "", false
}

// trimOneQuote drops at most one `"` from each end of s.
func trimOneQuote(s string) string {
	return strings.TrimSuffix(strings.TrimPrefix(s, `"`), `"`)
}

// nodeSemverFull is node-semver's strict FULL grammar (semver 7.7, the
// `internal/re.js` tokens NUMERICIDENTIFIER, NONNUMERICIDENTIFIER, PRERELEASE,
// BUILD, FULLPLAIN): an optional `v`, MAJOR.MINOR.PATCH with no leading zero,
// pre-release identifiers with no leading zero on a numeric one, and build
// metadata.
var nodeSemverFull = regexp.MustCompile(
	`^v?(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)` +
		`(?:-((?:\d*[a-zA-Z-][a-zA-Z0-9-]*|0|[1-9]\d*)(?:\.(?:\d*[a-zA-Z-][a-zA-Z0-9-]*|0|[1-9]\d*))*))?` +
		`(?:\+([a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)*))?$`)

// nodeSemverMaxLength and nodeSemverMaxSafeInteger are node-semver's
// MAX_LENGTH and Number.MAX_SAFE_INTEGER.
const (
	nodeSemverMaxLength      = 256
	nodeSemverMaxSafeInteger = 1<<53 - 1
)

// StrictVersionBelow is VersionBelow for a check that REFUSES with no
// override (the storage SDK floor): ok is false unless BOTH versions pass
// node-semver's strict `semver.valid`, which is how the server decides a
// lockfile version can be judged at all (`!semver.valid(installed)` → not
// refused). parseSemver alone is looser — it takes `01.2.3`, `1.2.3-01` and
// `1.2.3-a_b`, which the server does not judge — and stays as it is for the
// advisory checks, whose refusal has an override.
func StrictVersionBelow(installed, minimum string) (below, ok bool) {
	if !nodeSemverValid(installed) || !nodeSemverValid(minimum) {
		return false, false
	}
	return VersionBelow(strings.TrimFunc(installed, isJSWhitespace), strings.TrimFunc(minimum, isJSWhitespace))
}

// nodeSemverValid is node-semver's `semver.valid(s) !== null` in its default
// (strict) mode: s, after String.prototype.trim, is one FULL version, at most
// MAX_LENGTH long before the trim, with no main component past
// Number.MAX_SAFE_INTEGER.
func nodeSemverValid(s string) bool {
	if utf16Len(s) > nodeSemverMaxLength {
		return false
	}
	m := nodeSemverFull.FindStringSubmatch(strings.TrimFunc(s, isJSWhitespace))
	if m == nil {
		return false
	}
	for _, part := range m[1:4] {
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil || n > nodeSemverMaxSafeInteger {
			return false
		}
	}
	return true
}

// utf16Len is a JavaScript string's `length` for s.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r > 0xFFFF {
			n++
		}
	}
	return n
}

// isJSWhitespace is the set String.prototype.trim removes: WhiteSpace and
// LineTerminator in ECMA-262 (Zs, TAB, VT, FF, ZWNBSP, LF, CR, LS, PS).
func isJSWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', '\u00a0', '\u1680', '\u2028', '\u2029',
		'\u202f', '\u205f', '\u3000', '\ufeff':
		return true
	}
	return r >= '\u2000' && r <= '\u200a'
}

// semver is the subset of SemVer 2.0 precedence this gate needs.
type semver struct {
	major, minor, patch int
	pre                 string // "" for a release
}

// parseSemver parses MAJOR.MINOR.PATCH[-PRE][+BUILD]. Anything else is not a
// version, and the caller treats that as unobservable.
func parseSemver(s string) (semver, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	var v semver
	if i := strings.IndexByte(s, '-'); i >= 0 {
		v.pre, s = s[i+1:], s[:i]
		if v.pre == "" {
			return semver{}, false
		}
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	nums := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p == "" {
			return semver{}, false
		}
		nums[i] = n
	}
	v.major, v.minor, v.patch = nums[0], nums[1], nums[2]
	return v, true
}

// less is SemVer precedence for this subset: numeric triple first, then a
// pre-release sorts BELOW its release. Two pre-releases of one triple compare
// by identifiers (numeric ones numerically, numeric below alphanumeric).
func (a semver) less(b semver) bool {
	if a.major != b.major {
		return a.major < b.major
	}
	if a.minor != b.minor {
		return a.minor < b.minor
	}
	if a.patch != b.patch {
		return a.patch < b.patch
	}
	switch {
	case a.pre == b.pre:
		return false
	case a.pre == "":
		return false
	case b.pre == "":
		return true
	}
	ai, bi := strings.Split(a.pre, "."), strings.Split(b.pre, ".")
	for i := 0; i < len(ai) && i < len(bi); i++ {
		if ai[i] == bi[i] {
			continue
		}
		an, aerr := strconv.Atoi(ai[i])
		bn, berr := strconv.Atoi(bi[i])
		switch {
		case aerr == nil && berr == nil:
			return an < bn
		case aerr == nil:
			return true
		case berr == nil:
			return false
		}
		return ai[i] < bi[i]
	}
	return len(ai) < len(bi)
}
