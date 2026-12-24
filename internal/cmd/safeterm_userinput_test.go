package cmd

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// civitai/cli#393 — THE CLI DOES NOT SANITISE WHAT THE USER TYPED, AND THE
// APPROVAL SCREEN IS WHY.
//
// The first cut of #393 applied safeTerm to `o.prompt`. Measured live through
// the real interactive `confirmGenerate`: a typed Persian prompt `می\u200cروم روی
// اسب` — held apart by a ZWNJ — rendered as `میروم روی اسب`, joined, while the
// graph on the wire carried the original. So the last screen before an
// irreversible spend stopped showing what would be sent, on the CLI's only
// money path. `printGenerateQuote`'s own comment already said that screen
// "DOES echo the real prompt and must keep doing so".
//
// Two guards, because neither alone is enough:
//
//  1. TestSafeTermIsNeverAppliedToUserTypedInput is STRUCTURAL — it reads this
//     package's own source and fails if any call site routes a user-typed
//     option field through safeTerm again. It cannot see whether the value is
//     actually printed.
//  2. TestSameBytesTypedAndReceived_AreEchoedAndStripped is BEHAVIOURAL — it
//     drives the real approval screen and the real server-text renderer with
//     the SAME bytes and asserts the two opposite outcomes. It cannot see a new
//     call site that is never exercised.

// userTypedArgs are the argument expressions that unambiguously hold what the
// user typed on the command line. Bare identifiers (`id`, `workflowID`) are
// deliberately NOT listed: the same name holds a server-returned id at other
// call sites, so a name-based rule there would report the wrong answer with
// confidence. Those sites are covered by review and by the behavioural test.
var userTypedArgs = map[string]string{
	"o.prompt":          "the typed prompt — the screen must show what will be SENT",
	"o.negativePrompt":  "the typed negative prompt, same reason",
	"o.aspectRatio":     "a typed flag value",
	"o.ecosystem":       "a typed flag value",
	"o.images[i]":       "the path the user typed, printed so they can match it to the blob",
	"built.inputPath":   "the path the user typed to --input",
	"o.inputPath":       "the same value before it is resolved",
	"o.checkpoint":      "a typed flag value",
	"o.negativePrompts": "reserved: any future typed field",
}

// 🔴 bareIdentArgs IS THE OTHER HALF OF THE GUARD, AND IT EXISTS BECAUSE THE
// FIRST HALF WAS BLIND TO A NAMING CONVENTION.
//
// userTypedArgs above pins argument SHAPES (`o.prompt`, `built.inputPath`). A
// delta audit found that `safeTerm(target)` in `download.go` carries the user's
// own `--out` path — `targetPath` returns `o.out` verbatim — and no assertion
// could see it, because the argument is spelled as a bare local. A guard that
// only understands one naming convention is the reason that survived.
//
// So every bare-identifier argument must be classified HERE. The ledger does
// not decide whether sanitising is right; it makes the decision impossible to
// skip. A new bare identifier fails this test until someone writes down where
// its bytes come from, which is the thinking that was missing for `target`.
//
// It fails in both directions: an unclassified name (the set grew) and a
// classified name that no longer appears (the set shrank, so the note is stale
// and the next reader would trust it).
//
// 🔴 KNOWN BLIND SPOT, STATED RATHER THAN PAPERED OVER: A SELECTOR EXPRESSION
// IS STRUCTURALLY INVISIBLE TO THIS LEDGER, AND ALWAYS HAS BEEN.
// scanSafeTermCallSites sets `bareIdent` from
// `_, bare := ce.Args[0].(*ast.Ident)`, and classifyBareIdents `continue`s on
// every site where that is false. So `safeTermSingle(j.target)` — the overwrite
// refusal in generate_output.go's downloadOutputs, a MIXED-ORIGIN path whose
// leaf carries the server's {workflow} and whose directory is the user's own
// --out-dir — can never be keyed here, and no row was ever demanded for it.
// userTypedArgs does not reach it either: that map is consulted by the rendered
// argument string and holds the shapes somebody thought to FORBID, not every
// selector that exists.
//
// Read the silence correctly: for a selector it means UNASKED, never
// CLASSIFIED. That is exactly the reassuring-direction reading this file exists
// to prevent, so civitai/cli#596 round 2 wrote that particular decision — the
// mixed origin, the documented saferune exception it rests on, and the open
// --out-dir residual it accepts — into a comment AT THE CALL SITE instead.
//
// Deliberately NOT fixed by widening the parser. A selector has no obvious key
// (`downloadOutputs::j.target` invents a second key format), and the thing it
// would classify is a struct FIELD whose origin is decided by whoever FILLS the
// struct rather than by the renderer — so the row would be a claim about a
// different function than the one it is filed under. Recorded as the shape to
// reconsider if a second mixed-origin selector argument ever appears.
var bareIdentArgs = map[string]string{
	// --- staff platform updates ---------------------------------------------
	"puText::s": "SERVER: a platform update's reason, username, paths or branch, the server's source-repository URL, a server error, or git's output from fetching the server's repository; never the slug or a directory the user typed (those are printed unsanitised by the callers)",
	// --- download path ------------------------------------------------------
	"checkTargetCollisions::target":  "MIXED: --out verbatim, else filepath.Base(SERVER file name) — see targetPath. The refusal that is the only thing between the user and a silent overwrite",
	"downloadBlobTo::target":         "MIXED: on generate's `Saved <target>` line. NOT via targetPath — on this path the target comes from planOutputTarget(o.outName,…), so the user half is the --out-name TEMPLATE rather than --out",
	"outputDirTargetError::target":   "MIXED: as downloadBlobTo::target — planOutputTarget(o.outName,…), the user's --out-dir as the directory and the server's {workflow} in the leaf; on generate's existing-directory refusal (civitai/cli#1030)",
	"downloadOne::target":            "MIXED: as targetPath, on the install error and the `Saved` line",
	"presentTargetSatisfies::target": "MIXED: as targetPath, on the two `already present` lines",
	"checkTargetNotDir::target":      "SERVER-LEAFED: only the non---out arm gates it, where targetPath built it as --out-dir/--layout dir joined with filepath.Base(SERVER file name); the --out arm prints o.out raw, because there the whole target is the user's own bytes (civitai/cli#1027)",
	"printDownloadPlan::target":      "MIXED: as targetPath, on the plan's `target:` line",
	"writePart::partPath":            "MIXED: `target` + \".part\", inheriting whichever origin its caller's target had — targetPath on the download path, planOutputTarget on the generate-output one",
	"downloadStatusError::name":      "SERVER: a published file name, re-assigned through the gate in place",
	"blobStatusError::name":          "SERVER: filepath.Base of a generate-output target built by planOutputTarget, whose {workflow} comes off the wire (renderOutName). Re-assigned through the gate in place, exactly as downloadStatusError does — the two are structural twins and #566 exists because two spellings of one rule drifted (civitai/cli#574)",
	"downloadBlobTo::name":           "🔴 MIXED, AND MOSTLY SERVER — filepath.Base(target) off planOutputTarget, so the LEAF is where the user's --out-name template lands and the server's {workflow} expands INTO that leaf. An earlier draft of this row called it SERVER and explained that the sibling `target` row is MIXED 'because it carries the --out-name template too' — backwards: the template lands in the leaf, --out-dir lands in the directory. That is exactly the reassuring-direction error writePart::name below warns about, in the ledger whose purpose is stopping one value acquiring two spellings. Gated because mostly-server wins, as download.go does for its own MIXED target",
	"emitPreDownloadNotes::name":     "SERVER: a published file name, in the no-SHA256 warning",
	"writePart::name":                "🔴 MIXED, AND MOSTLY SERVER — an earlier draft of this row called the second origin \"the USER's --out-name template\", which is wrong in the reassuring direction and would excuse leaving a sibling raw. writePart has TWO callers: download.go:935 passes the SERVER's f.Name, and generate_output.go:449 passes filepath.Base(target) off planOutputTarget(o.outName,…). That second value is SERVER-DERIVED BY DEFAULT: renderOutName expands the default template \"{workflow}-{n}{ext}\" with {workflow} = the server's workflow id and {ext} = a bounded URL extension, so with no --out-name the whole basename is the server's. The user half is only the literal text AROUND the placeholders when --out-name is passed. A (function, name) key cannot express two callers with two origins at all, which is why this row is MIXED by necessity rather than by measurement — recorded as R6 on civitai/cli#575",
	"printDownloadPlan::note":        "🔴 MIXED, not SERVER — an earlier draft of this row said SERVER and was wrong. routeDir (layout.go:145) interpolates `root`, the USER's --root, alongside the server file name. MEASURED: --root with a U+2800 in it prints the path without it, so the line whose whole job is to say WHERE THE FILE GOES names a directory that is not the directory",
	"downloadSelected::note":         "🔴 MIXED, not SERVER — the same routeDir note at its other call site, carrying the user's --root the same way",
	"actionsRunLine::sha":            "SERVER: the first 7 characters of actionsRunSource.sha off GET /api/v1/blocks/submissions",
	"printDownloadPlan::sha":         "SERVER: a published hash",
	"printDownloadPlan::w":           "SERVER-derived: a MIXED-TYPE warning (mixedTypeWarning), not a weight — see printImageResources::w, which is a different value under the same name",
	"warnMixedTypes::w":              "SERVER-derived: the mixed-type warning again, at its own call site",
	"reportBaseModel::w":             "🔴 MIXED, not SERVER — an earlier draft of this row said SERVER and was wrong. baseModelWarning(have, want) (compat.go:103) interpolates `want`, the USER's --for-base flag. MEASURED: a --for-base carrying a U+2800 renders without it at reportBaseModel's warn print (download.go:403; this row cited :336 for months, which is a different branch entirely — cite the FUNCTION, since a line number in prose nothing asserts on drifts every refactor). Now exercised by TestDownloadFiltersRootAndForBase rather than only recorded here. Accepted on this path for the same reason the ::target rows are, but the row has to SAY so",
	"reportBaseModel::baseModel":     "SERVER: a base-model label",

	// --- app feedback --------------------------------------------------------
	"feedbackDetailText::s":         "SERVER: one value of a feedback row's diagnostics (source commit, platform sha, fork upstream, environment, recent-error fields); the slug the user typed is never passed here",
	"feedbackHeader::s":             "SERVER: one header cell of a feedback row — created time, status, app version, build sha, surface, or the reporter's username — handed to the `cell` closure; never the slug the user typed",
	"feedbackMessageLines::message": "SERVER, and the least trusted text this CLI prints: a feedback message any signed-in site user wrote (appapi.Feedback.Message)",

	// --- feedback (platform) -------------------------------------------------
	"feedbackServerCell::s": "SERVER: one single-line value platformFeedback.create / getStatus returned — the report ref, the status word, fixedIn.component, fixedIn.version, firstSeenAt, updatedAt. Never the ref the user typed: printFeedbackStatus prints the ASKED-FOR ref raw and passes only the server's fields here",

	// --- read path ----------------------------------------------------------
	"printImageResources::w":  "SERVER: an image-metadata WEIGHT (r.WeightString()). Nothing to do with the download warnings also spelled `w` — which is exactly why this ledger is keyed per function",
	"printImageResources::h":  "SERVER: a hash out of image metadata",
	"joinTags::t":             "SERVER: a trained word",
	"nonModelFileMarker::typ": "SERVER: the primary file's published `type`, defaulted to \"Other\" when blank",

	// --- generate path ------------------------------------------------------
	"printCostMap::k":                     "SERVER: a cost-map key on the PRE-SPEND table",
	"joinQuoted::k":                       "🔴 NOT SERVER: a key out of the USER's own --input FILE (generate_input.go) — the documented file-content exception. The same name as printCostMap::k and a different origin; one row covering both is what this re-keying exists to stop",
	"parseGraphInput::workflow":           "the workflow value out of the user's --input FILE — the documented file-content exception",
	"printGenerateQuote::loraLabel":       "SERVER-derived: a describeVersion label out of resolvedGraph.loras, in the quote screen's tabwriter CELL (civitai/cli#575 R1)",
	"confirmGenerate::loraLabel":          "SERVER-derived: the same label on the APPROVAL screen's plain `LoRA:` line, four lines above `Generate? [y/N]:` (civitai/cli#575 R1)",
	"printSubmitted::workflowID":          "SERVER: the id from the submit reply — the only handle to a job already paid for",
	"printReattach::workflowID":           "SERVER: the same id on the re-attach hint",
	"printReattach::status":               "SERVER: a workflow status string",
	"waitAndCollect::workflowID":          "SERVER: the same id on the wait path",
	"downloadOutputs::workflowID":         "SERVER: the same id while collecting outputs",
	"(*quietPollReporter).finish::status": "SERVER: a workflow status string",
	"(*ttyPollReporter).finish::status":   "SERVER: a workflow status string",
	"serverReasonSuffix::reason":          "SERVER: an orchestrator failure reason",
	"printWorkflow::r":                    "SERVER: an orchestrator failure reason (workflows get)",
	"printWorkflowList::r":                "SERVER: an orchestrator failure reason (workflows list)",

	// --- app submit: App Storage schema-migration notes ---------------------
	"printStorageMigrationWarnings::warn": "SERVER: one storageMigrationWarnings string from the submit response",
}

// sanitizerComposers are the functions IN safeterm.go that may call safeTerm on
// their own parameter. Such a call is one sanitizer DELEGATING to another; it is
// not a renderer handing safeTerm a value, which is the only thing #393 is about.
//
// 🔴 THIS IS A LEDGER, NOT A FILE EXEMPTION, AND THE DIFFERENCE IS THE WHOLE
// POINT. The obvious fix for the same problem is to allowlist the ARGUMENT NAME
// in bareIdentArgs — civitai/cli#554 proposed exactly that, with `"s"`. Measured
// on that branch: `s := userTypedPrompt; … safeTerm(s)` injected into images.go
// SURVIVED, while the identical injection named `zzUnknownIdent` was KILLED.
//
// ⚠ THE MECHANISM THAT MADE IT INVISIBLE IS GONE; THE CONCLUSION IS NOT. That
// injection survived because bareIdentArgs was keyed by the bare NAME across the
// package, so one `"s"` blinded the harness everywhere — this paragraph used to
// say "in all ~67 files at once", and civitai/cli#575 R5 made that false by
// re-keying to `enclosingFunction::argument`. A row now blinds ONE (function,
// name) PAIR, which may still be SEVERAL call sites — most rows govern one, some
// govern two, and at least one governs three.
//
// 🔴 NO COUNT IS QUOTED HERE ON PURPOSE, AND THAT IS THE FIX RATHER THAN A NEW
// NUMBER. This sentence has now been wrong three times in the same direction:
// "exactly one site" (retracted 200 lines below by the commit that wrote it),
// then "one call site for 29 of the 35 rows and two for the other six" — exact
// at this PR's merge base and falsified by this PR's OWN new rows, which added
// a third site to an existing pair. Nothing asserts on these totals: they are
// `t.Logf`-ed, under a comment that says so, so they can never go red and
// nothing will ever tell you they drifted. A number kept beside what it counts
// drifts; the property does not.
//
// ⚠ NO OUTPUT OF THIS PACKAGE PRINTS THE NUMBER THAT WAS DELETED, AND SAYING SO
// IS PART OF THE FIX. The `t.Logf` at the bottom of this file reports ROW count
// and TOTAL safeTerm call sites ("scanned N safeTerm call site(s); … bare-
// identifier origins are pinned") — the second figure counts EVERY expression
// shape, so pairing the two gives a ratio that is not the one this paragraph was
// about, and the bare-identifier SITE total is not printed anywhere. It is also
// a `t.Logf`, so `make ci` (no `-v`) shows nothing: you need
// `go test ./internal/cmd -v -run TestSafeTermIsNeverAppliedToUserTypedInput`.
// If you need the site total or the distribution, measure it — do not infer it
// from the log line, and do not write the answer back into this comment.
// What still holds is why composers are a LEDGER: a file-wide exemption would
// pass every future function added to safeterm.go without anyone naming it.
//
// Keyed by enclosing function rather than by file so that adding a NEW function
// to safeterm.go does not silently inherit the pass — a new composer has to be
// named here, and TestSanitizerComposersAreLedgered fails if this set names a
// function that no longer exists.
var sanitizerComposers = map[string]string{
	"safeTermSingle":  "collapses \\n to a space for single-line/tabwriter fields; delegates to safeTerm first",
	"safeTermErr":     "strips a WRAPPED CAUSE's message while leaving errors.Is/As reaching the original; delegates to safeTermSingle, because download.go's `%s: %w` pairs are single-line surfaces on both halves (civitai/cli#577)",
	"safeTermBounded": "caps a single-line server operand at maxServerLineRunes AFTER the strip, so a soft wrap cannot author an unbounded number of display rows; delegates to safeTermSingle, because the rune class still has to go (civitai/cli#605, civitai/cli#624)",
}

// sanitizerFile is the one file whose safeTerm calls are composition rather than
// rendering. Both conditions must hold — file AND ledgered function.
const sanitizerFile = "safeterm.go"

// minSafeTermCallsScanned is the POSITIVE CONTROL. A parser that has stopped
// finding calls — a moved package, a renamed helper, the wrong directory —
// scans nothing, finds no violation and reports a serene pass. There are 153
// calls today.
const minSafeTermCallsScanned = 100

// safeTermSite is one safeTerm(...) call, ATTRIBUTED TO THE FUNCTION THAT
// ENCLOSES IT.
type safeTermSite struct {
	// pos is file:line:col, for a failure message a reader can jump to.
	pos string
	// enclosing is the ledger key: the bare name for a top-level func, or
	// `(*T).name` for a method, so two methods of different types that share a
	// name stay distinguishable.
	enclosing string
	// arg is the rendered argument expression, and bareIdent says whether it was
	// spelled as a bare local.
	arg       string
	bareIdent bool
}

// scanSafeTermCallSites parses this package's own non-test sources and returns
// every one-argument safeTerm(...) call with its enclosing function.
//
// 🔴 IT WALKS file.Decls AND RECURSES INTO EACH *ast.FuncDecl, AND THAT ONE
// STRUCTURAL DIFFERENCE IS WHAT #399 TURNED ON. The original walk here was a
// flat `ast.Inspect(file, …)`: it saw every call and knew where NONE of them
// lived, so the only thing it could count was a total. Deleting a safeTerm call
// moved that total from ~151 to ~150 — nowhere near the floor below — and the
// suite stayed green, which is exactly the defect #399 reports (20 of 25 sampled
// sites survived deletion). Attribution is what lets a ledger be keyed by
// SOMETHING THAT SHRINKS TO ZERO when a function's last call is removed.
//
// Two controls run here rather than in either caller, so both get them:
//
//  1. the file and call counts, against the floors above;
//  2. 🔴 TOTALITY — a flat count of the same calls must equal the attributed
//     count. A call in a package-level var initialiser, or in a func literal
//     assigned outside any FuncDecl, is invisible to a Decls walk; without this
//     it would silently be attributed to nothing and be covered by no row,
//     which reads exactly like "no such site exists".
func scanSafeTermCallSites(t *testing.T) []safeTermSite {
	t.Helper()
	// parser.ParseFile over an explicit file list rather than parser.ParseDir,
	// which Go 1.25 deprecated. The list is the package's own non-test sources;
	// a read that returns none of them trips the control below.
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("CONTROL failure, not a finding: cannot read the package directory: %v", err)
	}
	fset := token.NewFileSet()
	files, flat := 0, 0
	var sites []safeTermSite
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, perr := parser.ParseFile(fset, name, nil, 0)
		if perr != nil {
			t.Fatalf("CONTROL failure, not a finding: cannot parse %s: %v", name, perr)
		}
		files++
		ast.Inspect(file, func(n ast.Node) bool {
			if isSafeTermCall(n) != nil {
				flat++
			}
			return true
		})
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			key := safeTermFuncKey(fd)
			ast.Inspect(fd, func(n ast.Node) bool {
				ce := isSafeTermCall(n)
				if ce == nil {
					return true
				}
				_, bare := ce.Args[0].(*ast.Ident)
				sites = append(sites, safeTermSite{
					pos:       fset.Position(ce.Lparen).String(),
					enclosing: key,
					arg:       renderExpr(ce.Args[0]),
					bareIdent: bare,
				})
				return true
			})
		}
	}
	if files < 20 {
		t.Fatalf("CONTROL failure, not a finding: only %d source file(s) parsed in this package", files)
	}
	if len(sites) < minSafeTermCallsScanned {
		t.Fatalf("CONTROL failure, not a finding: only %d safeTerm call(s) found, want >= %d. The scan is "+
			"broken, and a clean result from it means nothing.", len(sites), minSafeTermCallsScanned)
	}
	if flat != len(sites) {
		t.Fatalf("CONTROL failure, not a finding: %d safeTerm call(s) exist but only %d sit inside a func "+
			"declaration. The missing one is in a package-level initialiser or a func literal outside any "+
			"FuncDecl, so no enclosing function owns it and no ledger row can cover it. Widen this walk "+
			"before trusting either test that reads it.", flat, len(sites))
	}
	return sites
}

// isSafeTermCall returns the call when n is a one-argument safeTerm(...), and
// nil otherwise. ONE spelling of the match, used by both halves of the totality
// control above — two copies of it could disagree and the disagreement would
// read as a finding.
func isSafeTermCall(n ast.Node) *ast.CallExpr {
	ce, ok := n.(*ast.CallExpr)
	if !ok {
		return nil
	}
	id, ok := ce.Fun.(*ast.Ident)
	if !ok || !scannedSanitizers[id.Name] || len(ce.Args) != 1 {
		return nil
	}
	return ce
}

// scannedSanitizers are the sanitizer entry points this harness treats as
// equivalent for #393 purposes: each one hands its argument to safeTerm, so
// applying EITHER to user-typed input is the same defect.
//
// 🔴 MATCHING ONLY "safeTerm" SILENTLY DROPS COVERAGE THE MOMENT A WRAPPER IS
// INTRODUCED, AND THAT IS NOT HYPOTHETICAL. civitai/cli#554 converts 16 call
// sites in images.go from safeTerm to safeTermSingle. Merging that branch with a
// matcher keyed to the single name "safeTerm" takes the scanned total from 152 to
// 137 — those 16 sites leave this harness's view entirely — and the only thing
// that says so is bareIdentArgs' shrank-direction check tripping on a now-unused
// entry ("h"), which reads as a stale note rather than as lost coverage.
//
// ⚠ CORRECTION, measured after the above was written: "the only thing" is wrong.
// TestSafeTermCallSitesAreCoveredByANamedTest ALSO reddens, and with an accurate
// message ("CALL REMOVED: that is the #399 defect happening"). The narrowing is
// still worth preventing here — this is the guard that should name it — but the
// tree is not as blind to it as this paragraph claimed.
//
// So: a new wrapper around safeTerm belongs HERE, in the same commit that adds it.
// civitai/cli#605 / #624 add the third — safeTermBounded, safeTermSingle plus a
// LENGTH cap — and this is that same commit. Without the entry its two call sites
// leave this harness's view and both enclosing functions read as having stopped
// sanitising, which is the "CALL REMOVED" direction of the paragraph above.
var scannedSanitizers = map[string]bool{
	"safeTerm":        true,
	"safeTermSingle":  true,
	"safeTermBounded": true,
}

// safeTermFuncKey is the ledger key for a function declaration.
func safeTermFuncKey(fd *ast.FuncDecl) string {
	if fd.Recv != nil && len(fd.Recv.List) > 0 {
		return "(" + renderExpr(fd.Recv.List[0].Type) + ")." + fd.Name.Name
	}
	return fd.Name.Name
}

// bareIdentKey is the ledger key for one bare-identifier call site, and it is
// the ONE place the keying rule lives — civitai/cli#575 R5.
//
// 🔴 THE ARGUMENT NAME ALONE IS NOT AN IDENTITY. `w` is four different values in
// this package (a mixed-type warning, the same warning at a second site, a
// base-model warning, and an image-metadata WEIGHT) and `k` is a SERVER cost-map
// key in printCostMap and a key out of the USER's own --input file in joinQuoted.
// Keyed by name, one row vouched for every site sharing that name, so a new
// safeTerm(<short name>) anywhere in internal/cmd arrived pre-approved by a
// sentence written about a different function.
//
// MEASURED both ways, with a REACHABLE plant at a site that has no dedicated
// guard of its own: `w := d.Name; … safeTerm(w)` in printAppDetail (apps.go) —
// `w` being ledgered in four OTHER functions — is GREEN across the whole package
// at 3457c5d and is KILLED and NAMED here (apps.go:372:40).
//
// 🔴 THE SITE MATTERS, AND THE FIRST DEMONSTRATION PICKED A BAD ONE. It planted
// into printGenerateQuote inside an `if false` block. That is green at base and
// red here too, so the claim was literally true — but printGenerateQuote is the
// MOST-guarded function in this package for exactly this hazard
// (TestGenerateDryRun_DoesNotEchoTheUncheckedPrompt, TestGoldenSpendCopy and the
// tabwriter ledger all watch it), and the `if false` dodged their runtime reach.
// A reader would have concluded nothing else catches this, which is false there
// and true at printAppDetail. Pick the unguarded site, and make the plant
// reachable.
//
// 🔴 AND THE ROW COUNT IS NOT A SITE COUNT. A row is a claim about one
// (function, name) PAIR — not about one call site, which an earlier draft of
// this comment said. One pair can occur several times in its function, so the
// site total is always >= the row total, and a single row can be covering more
// sites than the day it was written.
//
// 🔴 THE TOTALS AND THE ENUMERATED LIST THAT USED TO SIT HERE ARE DELETED, NOT
// UPDATED. They read "35 rows govern 41 bare-identifier call sites: six rows
// cover two sites each (…)" and named the six. Every part was exact at this PR's
// merge base and every part was falsified by this PR's own new rows — which also
// pushed one of those pairs from two sites to three, so the list's implicit
// "two is the maximum" became false as well. The enumeration is the worst part:
// it reads as exhaustive, so a reader auditing ledger completeness against it
// goes hunting for a row that does not exist.
// Nothing asserts on any of it — see the `t.Logf` at the bottom of this file and
// the comment above it saying LOGGED, NOT ASSERTED — so it cannot go red and
// nothing will tell you it drifted. ⚠ That log line does NOT print the deleted
// figure: it reports the ROW count and the total over ALL safeTerm expression
// shapes, not the bare-identifier site count, and being a `t.Logf` it is silent
// without `-v`. Measure if you need it; do not write it back here.
func bareIdentKey(s safeTermSite) string { return s.enclosing + "::" + s.arg }

// classifyBareIdents is the unclassified half of the guard, as a pure function of
// (sites, ledger), so TestBareIdentLedgerIsKeyedPerFunction can run the REAL rule
// over synthetic sites rather than a copy of it.
func classifyBareIdents(sites []safeTermSite, ledger map[string]string) (unclassified []string, seen map[string]bool) {
	seen = map[string]bool{}
	for _, s := range sites {
		if !s.bareIdent {
			continue
		}
		// A sanitizer in safeterm.go delegating to safeTerm is composition, not
		// rendering — see sanitizerComposers. It moved here with the rest of the
		// rule so this function IS the rule: leaving it at the call site made the
		// live guard and the synthetic one disagree about one site, which is the
		// failure a shared helper exists to prevent.
		if strings.HasPrefix(s.pos, sanitizerFile+":") {
			if _, composer := sanitizerComposers[s.enclosing]; composer {
				continue
			}
		}
		key := bareIdentKey(s)
		if _, known := ledger[key]; !known {
			unclassified = append(unclassified, fmt.Sprintf("%s: safeTerm(%s) in %s", s.pos, s.arg, s.enclosing))
		}
		seen[key] = true
	}
	return unclassified, seen
}

// TestBareIdentLedgerIsKeyedPerFunction is the regression guard for
// civitai/cli#575 R5, and it runs the real rule (classifyBareIdents) rather than
// re-implementing it.
//
// The control is the last case: a ledger that rejected everything would satisfy
// every case above it while asserting nothing.
func TestBareIdentLedgerIsKeyedPerFunction(t *testing.T) {
	// 🔴 THE LEDGER IS BUILT THROUGH bareIdentKey, NOT SPELLED WITH "::".
	// A hand-spelled "alpha::w" is written in the key format under test, so
	// reverting the keying to the bare name made NOTHING match and every case was
	// refused — the mutant died on the POSITIVE CONTROL while the case meant to
	// detect it passed for the wrong reason. Measured; that is why this is
	// constructed. Built this way, the discriminating property survives any
	// keying: alpha's own `w` must be ACCEPTED while beta's must be REFUSED, and
	// a name-keyed rule cannot tell them apart in either direction.
	alpha := safeTermSite{pos: "zz.go:4:1", enclosing: "alpha", arg: "w", bareIdent: true}
	ledger := map[string]string{bareIdentKey(alpha): "SERVER: alpha's own w"}
	for _, tc := range []struct {
		name       string
		site       safeTermSite
		wantRefuse bool
	}{
		{
			// 🔴 THE DEFECT ITSELF: the same NAME, a different FUNCTION. Under the
			// name-keyed ledger this was accepted because `w` was classified
			// somewhere; the origin of beta's `w` had never been written down.
			name:       "same argument name, different function",
			site:       safeTermSite{pos: "zz.go:1:1", enclosing: "beta", arg: "w", bareIdent: true},
			wantRefuse: true,
		},
		{
			name:       "a name nobody has classified at all",
			site:       safeTermSite{pos: "zz.go:2:1", enclosing: "alpha", arg: "zzUnknown", bareIdent: true},
			wantRefuse: true,
		},
		{
			// Not a bare identifier, so this guard is not the one that answers for
			// it — userTypedArgs is.
			name:       "not a bare identifier",
			site:       safeTermSite{pos: "zz.go:3:1", enclosing: "beta", arg: "o.prompt", bareIdent: false},
			wantRefuse: false,
		},
		{
			name:       "POSITIVE CONTROL: the exact pair the ledger classifies",
			site:       alpha,
			wantRefuse: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := classifyBareIdents([]safeTermSite{tc.site}, ledger)
			if tc.wantRefuse && len(got) == 0 {
				t.Errorf("safeTerm(%s) in %s was ACCEPTED. civitai/cli#575 R5 is back: a row written about "+
					"one function vouches for a bare identifier in another, so a new call site arrives "+
					"pre-approved by a sentence that is not about it.", tc.site.arg, tc.site.enclosing)
			}
			if !tc.wantRefuse && len(got) != 0 {
				t.Errorf("the control was REFUSED (%v), so the cases above it prove nothing — a rule that "+
					"rejects everything passes them all.", got)
			}
		})
	}
}

func TestSafeTermIsNeverAppliedToUserTypedInput(t *testing.T) {
	sites := scanSafeTermCallSites(t)
	var bad []string
	// 🔴 ONE RULE, ONE PLACE. The bare-identifier half runs through
	// classifyBareIdents, which TestBareIdentLedgerIsKeyedPerFunction drives with
	// synthetic sites — so that guard exercises THIS code rather than a second
	// copy of it. An earlier draft of this change inlined the loop here as well,
	// and a mutation caught it: breaking the keying left the synthetic test red
	// for the wrong reason while the live one was unaffected.
	unclassified, seenBare := classifyBareIdents(sites, bareIdentArgs)
	for _, s := range sites {
		if why, forbidden := userTypedArgs[s.arg]; forbidden {
			bad = append(bad, fmt.Sprintf("%s: safeTerm(%s) — %s", s.pos, s.arg, why))
		}
		// NOTE: the userTypedArgs check above applies to composers too — composing
		// is no licence to sanitise the user's own bytes. Only the BARE-IDENT half
		// exempts them, and that exemption now lives in classifyBareIdents.
	}
	if len(bad) > 0 {
		t.Errorf("%d call site(s) sanitise input the USER typed:\n  %s\n\n"+
			"safeTerm is for SERVER-supplied text. Rewriting the user's own bytes makes the pre-spend approval "+
			"screen stop describing the job it is approving — civitai/cli#393. See internal/saferune's package doc.",
			len(bad), strings.Join(bad, "\n  "))
	}
	if len(unclassified) > 0 {
		t.Errorf("%d safeTerm call site(s) pass a bare local whose ORIGIN is not written down:\n  %s\n\n"+
			"Add it to bareIdentArgs under the key `enclosingFunction::argument`, saying where ITS bytes "+
			"come from. A bare name hides the answer — `safeTerm(target)` carries the user's own --out path "+
			"and no guard could see it until this ledger existed — and a name alone is not an identity: a "+
			"row for `w` in one function must not vouch for `w` in another (civitai/cli#575 R5).",
			len(unclassified), strings.Join(unclassified, "\n  "))
	}
	for key := range bareIdentArgs {
		if !seenBare[key] {
			t.Errorf("bareIdentArgs classifies %q, which is no longer a bare safeTerm argument in that "+
				"function. A stale note reads as coverage; delete it, or fix the key if the function was "+
				"renamed. Keys are `enclosingFunction::argument`.", key)
		}
	}
	// 🔴 LOGGED, NOT ASSERTED. An earlier draft made this a test
	// (TestBareIdentLedgerCoversAMultiFunctionName) that failed when NO name was
	// shared. That is an invariant guard: losing every shared name is not a
	// defect, no mutant kills it alone, and both its arms were already covered —
	// the `::` arm by the SHRANK loop above, the rest by
	// TestBareIdentLedgerIsKeyedPerFunction. Deleted; the numbers are worth
	// printing, which is a different thing from being worth asserting.
	byName := map[string][]string{}
	for key := range bareIdentArgs {
		if i := strings.LastIndex(key, "::"); i >= 0 {
			byName[key[i+2:]] = append(byName[key[i+2:]], key[:i])
		}
	}
	for _, name := range twSortedKeys(byName) {
		if fns := byName[name]; len(fns) > 1 {
			t.Logf("%-12s is a bare safeTerm argument in %d functions: %v — one row each, since "+
				"civitai/cli#575 R5", name, len(fns), fns)
		}
	}
	t.Logf("scanned %d safeTerm call site(s); %d forbidden shapes and %d bare-identifier origins are pinned",
		len(sites), len(userTypedArgs), len(bareIdentArgs))
}

// renderExpr prints the small set of expression shapes safeTerm arguments take.
// Anything else renders as a form that cannot collide with a pinned name, so an
// unrecognised shape is never silently treated as safe-by-default.
func renderExpr(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return renderExpr(v.X) + "." + v.Sel.Name
	case *ast.IndexExpr:
		return renderExpr(v.X) + "[" + renderExpr(v.Index) + "]"
	case *ast.StarExpr:
		return "*" + renderExpr(v.X)
	case *ast.CallExpr:
		var args []string
		for _, a := range v.Args {
			args = append(args, renderExpr(a))
		}
		return renderExpr(v.Fun) + "(" + strings.Join(args, ", ") + ")"
	default:
		return "<expr>"
	}
}

// 🔴 THE SAME BYTES, TWO ORIGINS, TWO OPPOSITE OUTCOMES — WHICH IS THE WHOLE
// RULE IN ONE ASSERTION. Typed by the user, the string is echoed exactly.
// Received from the server, the same string loses the class. A test that only
// checked one direction is satisfiable by a build that sanitises everything
// (the bug) or nothing (the other bug).
//
// The corpus spans the class rather than listing the three runes from the
// issue: a C0 escape, the zero-width and bidi Cf runes, the blank-but-graphic
// residue, the `Mn` rune the category cut missed, a non-emoji variation
// selector, and — as the control on the class itself — the emoji presentation
// selector and a must-be-drawn mark, which survive BOTH paths.
func TestSameBytesTypedAndReceived_AreEchoedAndStripped(t *testing.T) {
	for _, probe := range []struct {
		name    string
		rune_   string
		survive bool // true when the rune is not in the class at all
	}{
		// One rune per probe, so "stripped to the surrounding words" is the same
		// assertion for every row.
		{"C0 escape", "\x1b", false},
		{"zero width space", "\u200b", false},
		{"right-to-left override", "\u202e", false},
		{"braille pattern blank", "\u2800", false},
		{"combining grapheme joiner", "͏", false},
		{"zero width non-joiner", "\u200c", false},
		{"text presentation selector", "︎", false},
		{"emoji presentation selector", "️", true},
		{"arabic end of ayah", "\u06dd", true},
		{"ordinary CJK", "日", true},
	} {
		t.Run(probe.name, func(t *testing.T) {
			typed := "FIXTURE alpha" + probe.rune_ + "beta"

			// --- typed by the user: echoed byte-for-byte ---------------------
			withStdinTTY(t, true)
			c, _, errb := genCmd("n\n")
			o := generateOpts{prompt: typed}
			if err := confirmGenerate(c, o, &resolvedGraph{}, 100, 1000, true); err == nil {
				t.Fatal("CONTROL failure, not a finding: answering 'n' did not refuse, so this is not the " +
					"interactive approval screen")
			}
			screen := errb.String()
			if !strings.Contains(screen, "Generate? [y/N]") {
				t.Fatalf("CONTROL failure, not a finding: the approval screen did not render:\n%q", screen)
			}
			if !strings.Contains(screen, typed) {
				t.Errorf("the approval screen did not echo the typed prompt byte-for-byte.\n want: %q\n"+
					" got:  %q\n\nThis screen is the last thing shown before an irreversible spend, so it has "+
					"to show what will actually be sent (civitai/cli#393).", typed, screen)
			}

			// --- received from the server: the class is removed ---------------
			c2, out, _ := genCmd("")
			if err := runWorkflowsGet(c2, wfGetDeps(wfWithReason(typed), nil),
				workflowsGetOpts{baseURL: "https://civitai.com"}, "wf_123"); err != nil {
				t.Fatalf("workflows get: %v", err)
			}
			rendered := out.String()
			if !strings.Contains(rendered, "FIXTURE alpha") {
				t.Fatalf("CONTROL failure, not a finding: the reason never rendered:\n%q", rendered)
			}
			switch {
			case probe.survive:
				if !strings.Contains(rendered, typed) {
					t.Errorf("the server reason lost %s, which is NOT in the class — it must survive both "+
						"paths:\n %q", probe.name, rendered)
				}
			default:
				if strings.Contains(rendered, typed) {
					t.Errorf("the server reason kept %s. Typed by the user it is echoed; sent by the server it "+
						"must be removed — that asymmetry is the rule:\n %q", probe.name, rendered)
				}
				if !strings.Contains(rendered, "FIXTURE alphabeta") {
					t.Errorf("the server reason was not stripped to the surrounding words:\n %q", rendered)
				}
			}
		})
	}
}

// TestSanitizerComposersAreLedgered pins sanitizerComposers in BOTH directions.
//
// 🔴 A ONE-SIDED CHECK HERE WOULD BE WORSE THAN NONE. If the set only had to be
// a SUPERSET, a composer could be deleted and the stale entry would keep reading
// as coverage; if only a SUBSET, a new function in safeterm.go could quietly
// inherit the pass that sanitizerComposers exists to withhold. So: every name
// here must exist in safeterm.go AND actually call safeTerm, and every safeTerm
// call in safeterm.go must be enclosed by a name that is here.
func TestSanitizerComposersAreLedgered(t *testing.T) {
	sites := scanSafeTermCallSites(t)

	inFile := map[string]bool{}
	for _, s := range sites {
		if strings.HasPrefix(s.pos, sanitizerFile+":") {
			inFile[s.enclosing] = true
		}
	}

	// GREW: a safeTerm call in safeterm.go whose enclosing function is unledgered.
	for fn := range inFile {
		if _, ok := sanitizerComposers[fn]; !ok {
			t.Errorf("UNLEDGERED COMPOSER: %s in %s calls safeTerm but is not in sanitizerComposers.\n"+
				"A new function in %s does NOT silently inherit the composition pass. Either add it with a "+
				"reason, or — if it RENDERS rather than composes — it belongs outside %s.",
				fn, sanitizerFile, sanitizerFile, sanitizerFile)
		}
	}

	// SHRANK: a ledgered composer that no longer calls safeTerm at all.
	for fn, why := range sanitizerComposers {
		if !inFile[fn] {
			t.Errorf("STALE COMPOSER: sanitizerComposers names %q (%s) but no safeTerm call in %s is enclosed by it.\n"+
				"It was renamed, deleted, or no longer delegates. Remove the entry — a stale one reads as coverage "+
				"while providing none.", fn, why, sanitizerFile)
		}
	}

	// POSITIVE CONTROL: a zero here is indistinguishable from a scanner that
	// stopped finding anything, so require the set to be non-empty and matched.
	if len(sanitizerComposers) == 0 {
		t.Fatal("CONTROL failure, not a finding: sanitizerComposers is empty, so both loops above are vacuous")
	}
	if len(inFile) == 0 {
		t.Fatalf("CONTROL failure, not a finding: no safeTerm call in %s was attributed to any function; "+
			"the scanner or the file moved", sanitizerFile)
	}
}
