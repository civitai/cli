package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"reflect"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// DEPENDENCY FILES: the server's second reading of "does this file hold the
// update" (civitai `platform-update-containment.ts`, `dependencyGaps`), ported
// so the CLI and the submit check agree on a package.json or pnpm-lock.yaml.
//
// A path named `package.json` or `pnpm-lock.yaml` (at any depth) also holds an
// update when every side parses and the file has each dependency change the
// update makes, whatever else differs: the owner's later bumps of other
// packages, key order, formatting. A lockfile's unrelated churn can never pass
// the line rule (puPathHolds), so without this an SDK bump — the most common
// staff update — conflicts forever in any app whose lockfile moved.
//
//   - package.json: every value the update changes, compared key by key down
//     through objects (arrays and scalars whole), must equal the update's; every
//     key it removes must be absent.
//   - pnpm-lock.yaml: each importer's direct dependencies (peer suffix
//     stripped) — every package the update pins to a new version must resolve to
//     it in the same importer, every package it drops must be gone.
//
// The parity fixture (testdata/platform-update-deps) is generated from the
// server's own `platform-update-dependency-files.fixture.ts`.

// puPnpmDirectDependencyCap mirrors PNPM_DIRECT_DEPENDENCY_CAP.
const puPnpmDirectDependencyCap = 50_000

// puUndefined stands for a JavaScript `undefined`: a key that is absent.
type puUndefined struct{}

var puUndef any = puUndefined{}

func puIsUndef(v any) bool { _, ok := v.(puUndefined); return ok }

func puIsObject(v any) bool { _, ok := v.(map[string]any); return ok }

func puJSONEqual(a, b any) bool { return reflect.DeepEqual(a, b) }

type puJSONChange struct {
	path []string
	want any
}

func puJSONChanges(base, want any, p []string, out *[]puJSONChange) {
	if puJSONEqual(base, want) {
		return
	}
	objOrNone := func(v any) bool { return puIsUndef(v) || puIsObject(v) }
	if (puIsObject(want) || puIsObject(base)) && objOrNone(want) && objOrNone(base) {
		from, _ := base.(map[string]any)
		to, _ := want.(map[string]any)
		keys := map[string]bool{}
		for k := range from {
			keys[k] = true
		}
		for k := range to {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		own := func(m map[string]any, k string) any {
			if v, ok := m[k]; ok {
				return v
			}
			return puUndef
		}
		for _, k := range sorted {
			puJSONChanges(own(from, k), own(to, k), append(append([]string(nil), p...), k), out)
		}
		return
	}
	*out = append(*out, puJSONChange{path: p, want: want})
}

func puJSONAt(root any, p []string) any {
	node := root
	for _, k := range p {
		m, ok := node.(map[string]any)
		if !ok {
			return puUndef
		}
		v, ok := m[k]
		if !ok {
			return puUndef
		}
		node = v
	}
	return node
}

var puDependencySections = map[string]bool{"dependencies": true, "devDependencies": true, "peerDependencies": true, "optionalDependencies": true}

func puShown(v any) string {
	text, ok := v.(string)
	if !ok {
		b, _ := json.Marshal(v)
		text = string(b)
	}
	if len(text) > 80 {
		return text[:77] + "..."
	}
	return text
}

func puDescribeJSONGap(file string, p []string, want, have any) string {
	what := "the file"
	switch {
	case len(p) == 2 && puDependencySections[p[0]]:
		what = p[1] + " (" + p[0] + ")"
	case len(p) > 0:
		what = strings.Join(p, ".")
	}
	if puIsUndef(want) {
		return fmt.Sprintf("%s: %s must be removed, bundle has %s", file, what, puShown(have))
	}
	has := "bundle has none"
	if !puIsUndef(have) {
		has = "bundle has " + puShown(have)
	}
	return fmt.Sprintf("%s: %s must be %s, %s", file, what, puShown(want), has)
}

func puParseJSON(s string) (any, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return v, true
}

// puPackageJSONGaps: nil, false when this reading does not apply.
func puPackageJSONGaps(file, want string, base *string, have string) ([]string, bool) {
	w, ok1 := puParseJSON(want)
	h, ok2 := puParseJSON(have)
	if !ok1 || !ok2 {
		return nil, false
	}
	b := puUndef
	if base != nil {
		v, ok := puParseJSON(*base)
		if !ok {
			return nil, false
		}
		b = v
	}
	var changes []puJSONChange
	puJSONChanges(b, w, nil, &changes)
	if len(changes) == 0 {
		return nil, false
	}
	gaps := []string{}
	for _, c := range changes {
		hv := puJSONAt(h, c.path)
		if !puJSONEqual(hv, c.want) {
			gaps = append(gaps, puDescribeJSONGap(file, c.path, c.want, hv))
		}
	}
	return gaps, true
}

// puPnpmDirectDependencies mirrors `pnpmDirectDependencies`: importer → package
// → resolved version, from the LAST YAML document.
func puPnpmDirectDependencies(body string) (map[string]map[string]string, []string, error) {
	dec := yaml.NewDecoder(strings.NewReader(body))
	var lock any
	for {
		var doc any
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		lock = doc
	}
	if lock == nil {
		lock = map[string]any{}
	}
	root, ok := lock.(map[string]any)
	if !ok {
		return nil, nil, errors.New("not a lockfile object")
	}
	type imp struct {
		name string
		sets any
	}
	var importers []imp
	if m, ok := root["importers"].(map[string]any); ok {
		for k, v := range m {
			importers = append(importers, imp{k, v})
		}
		sort.Slice(importers, func(i, j int) bool { return importers[i].name < importers[j].name })
	} else {
		importers = []imp{{".", root}}
	}
	out := map[string]map[string]string{}
	order := []string{}
	read := 0
	for _, im := range importers {
		sets, ok := im.sets.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("importer %s is not a mapping", im.name)
		}
		deps := map[string]string{}
		for _, set := range []string{"dependencies", "devDependencies", "optionalDependencies"} {
			raw, present := sets[set]
			if !present || raw == nil {
				continue
			}
			entries, ok := raw.(map[string]any)
			if !ok {
				return nil, nil, fmt.Errorf("%s %s is not a mapping", im.name, set)
			}
			read += len(entries)
			if read > puPnpmDirectDependencyCap {
				return nil, nil, fmt.Errorf("more than %d direct dependency entries", puPnpmDirectDependencyCap)
			}
			for name, node := range entries {
				if _, seen := deps[name]; seen {
					continue
				}
				v, ok := puPnpmResolvedVersion(node)
				if !ok {
					return nil, nil, fmt.Errorf("%s %s has no version", im.name, name)
				}
				deps[name] = v
			}
		}
		out[im.name] = deps
		order = append(order, im.name)
	}
	return out, order, nil
}

func puPnpmResolvedVersion(node any) (string, bool) {
	v := node
	if m, ok := node.(map[string]any); ok {
		v = m["version"]
	}
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	if i := strings.IndexAny(s, "(_"); i >= 0 {
		s = s[:i]
	}
	return s, s != ""
}

func puPnpmLockGaps(file, want string, base *string, have string) ([]string, bool) {
	w, wo, err := puPnpmDirectDependencies(want)
	if err != nil {
		return nil, false
	}
	b := map[string]map[string]string{}
	var bo []string
	if base != nil {
		if b, bo, err = puPnpmDirectDependencies(*base); err != nil {
			return nil, false
		}
	}
	h, _, err := puPnpmDirectDependencies(have)
	if err != nil {
		return nil, false
	}
	seen := map[string]bool{}
	var importers []string
	for _, n := range append(append([]string(nil), bo...), wo...) {
		if !seen[n] {
			seen[n] = true
			importers = append(importers, n)
		}
	}
	changed := false
	gaps := []string{}
	for _, importer := range importers {
		wi, bi, hi := w[importer], b[importer], h[importer]
		where := file
		if importer != "." {
			where = fmt.Sprintf("%s (importer %s)", file, importer)
		}
		names := map[string]bool{}
		for n := range bi {
			names[n] = true
		}
		for n := range wi {
			names[n] = true
		}
		sorted := make([]string, 0, len(names))
		for n := range names {
			sorted = append(sorted, n)
		}
		sort.Strings(sorted)
		for _, name := range sorted {
			wv, wok := wi[name]
			bv, bok := bi[name]
			if wok == bok && wv == bv {
				continue
			}
			changed = true
			hv, hok := hi[name]
			if hok == wok && hv == wv {
				continue
			}
			if !wok {
				gaps = append(gaps, fmt.Sprintf("%s: %s must be removed, bundle resolves %s", where, name, hv))
			} else if !hok {
				gaps = append(gaps, fmt.Sprintf("%s: %s must resolve to %s, bundle has none", where, name, wv))
			} else {
				gaps = append(gaps, fmt.Sprintf("%s: %s must resolve to %s, bundle has %s", where, name, wv, hv))
			}
		}
	}
	if !changed {
		return nil, false
	}
	return gaps, true
}

func puDepText(b []byte) (string, bool) {
	if !utf8.Valid(b) {
		return "", false
	}
	return strings.TrimLeft(string(b), "\ufeff"), true
}

// puDependencyGaps is `dependencyGaps`: the dependency changes `have` lacks
// (empty: it holds every one), or ok false when this reading does not apply.
func puDependencyGaps(p string, want, base, have []byte) ([]string, bool) {
	file := path.Base(p)
	if file != "package.json" && file != "pnpm-lock.yaml" {
		return nil, false
	}
	if want == nil || have == nil {
		return nil, false
	}
	w, ok1 := puDepText(want)
	h, ok2 := puDepText(have)
	if !ok1 || !ok2 {
		return nil, false
	}
	var bp *string
	if base != nil {
		bt, ok := puDepText(base)
		if !ok {
			return nil, false
		}
		bp = &bt
	}
	if file == "package.json" {
		return puPackageJSONGaps(p, w, bp, h)
	}
	return puPnpmLockGaps(p, w, bp, h)
}

// puHolds is the server's `updatePathGaps(...) === null`: the line rule, or the
// dependency reading with no change missing.
func puHolds(p string, want, base, have []byte) bool {
	if puPathHolds(want, base, have) {
		return true
	}
	gaps, ok := puDependencyGaps(p, want, base, have)
	return ok && len(gaps) == 0
}

// puIsLockfile names a lockfile the CLI never 3-way merges by hand on a
// conflict: the developer's package manager rewrites it.
func puIsLockfile(p string) bool { return path.Base(p) == "pnpm-lock.yaml" }
