# AGENTS.md item 13 — the CLI deliberately validates NOTHING about the generation graph

Evidence for item 13 of the *Intentional decisions that look wrong* list in
[`AGENTS.md`](../../AGENTS.md). AGENTS.md carries only this item's TRIGGER —
one line naming the situations that mean you should be reading this file.
Everything below the rule is the item itself, moved here VERBATIM: the thesis,
the measurements, the mutation matrices, the retractions and the enumerated
residuals, consulted when editing the code they are about rather than on every
session.

The list is append-only and never renumbered, so this file's number is stable.
Edit the body here, not in AGENTS.md; `agents_evidence_test.go` asserts the
pointer and the file agree, `agents_trigger_test.go` asserts the trigger is a
routing question rather than a label, and `agents_split_preserved_test.go` pins
the body against the text it was moved from.

## The stub thesis this item's trigger replaced

Waves 1–3 of the evidence split (#290, #305, #310) left a multi-line STUB in
AGENTS.md here. That stub was prose written for the split — a compression of the
body below, not a slice of it — so the trigger index preserves it rather than
deleting it:

> 13. **The CLI deliberately validates NOTHING about the generation graph, and
>     that is the feature.** `internal/genapi/graph.go` models a handful of fields
>     and `--input` passes a caller's graph through byte-for-byte. It does not
>     vendor, and must never vendor, the ecosystem keys, the ~51 per-engine
>     graphs, the sampler enum, the buckets, the per-ecosystem defaults, the tier
>     limits or any cost table: the server re-derives every one of them from state
>     the CLI cannot see, so a vendored copy buys no correctness and starts
>     **refusing valid new inputs**. Live lookups are not mirrors, which is why
>     `ResolveModelVersion` is allowed.

## 🔴 (a)'s CLAIM ABOUT `unknownKeyWarning` WAS FALSE WHEN WRITTEN — civitai/cli#343

**Read this before wording anything about an unmodelled key.** The body below is
byte-pinned against the commit it was moved from, so it cannot be edited in
place; this header is where the correction is recorded. The RULE in (a) stands
unchanged and is now actually implemented.

(a) says `unknownKeyWarning` "is worded to say exactly that and must stay worded
that way", where *that* is *"does the CLI model this key?"* rather than *"does
the server accept it?"*. It was not. The shipped warning ended:

> But the server SILENTLY IGNORES keys it does not declare: an unrecognised key
> returns HTTP 200, prices the same, and simply has no effect, so a typo here
> costs Buzz and produces a job that ran without it.

That is a claim about the server's node registry — the very thing this item
forbids vendoring — and it was **wrong**. Measured on a credentialed run: a
graph carrying `"priority": "high"` drew that warning and then priced at **28**
with a `fixed → priority 20` component three lines below it, against **8** for
`normal` and **8** for `low`; the job also cleared in ~40s rather than the
60–90 minutes the low-priority queue was quoting. The key was honoured, it more
than tripled the price, and the CLI's own cost breakdown disproved its own
warning on the same screen.

**The generalisation is the lesson, not the sentence.** The false claim came
from ONE measurement (`foobar:123` returned 200, priced identically and
vanished) written up as a rule covering every undeclared key. That is this
item's own failure mode in prose form: a vendored assertion about the server's
graph nodes, phrased as a warning instead of a table, and therefore invisible to
every guard aimed at tables. **The item's negative examples named "invalid key";
the direction that actually shipped was the opposite one, "the server ignores
it".** Both are verdicts on the server. Neither is available to this CLI.

The warning now says only: the key is not modelled here, it is sent exactly as
written, and what it does — including what it costs — is the server's answer;
`--dry-run` prices the graph with the key included, so that is where a price
effect would show. It is pinned by the golden
`internal/cmd/testdata/golden/generate_input_unknown_key_warning.txt`, because
this surface being unpinned is why a false money claim survived every green
suite.

## 🔴 THE VIDEO ECOSYSTEM TABLE — a bounded exception, recorded here on purpose

**Read this before adding, removing or widening a row of `videoEcosystems`
(`internal/cmd/generate_video.go`).** Image-to-video added the one vendored
per-ecosystem table this item says the generation path must never hold. It was
added deliberately, against the rule, and the exception is bounded as follows.

**Why the rule's own argument runs the other way on video.** Item 13 weighs a
stale table (refuses valid new input) against the gap it closes, and finds the
table worse. On the video graphs the gap is a charge every time, with no
signal: an undeclared node is deleted (`--aspect-ratio` on an img2vid graph that
derives its ratio from the image, `--duration` on Vidu Q1), a slider value is
SNAPPED to its bound (`--duration 20` on MiniMaxH3 bills 15 s), an aspect ratio
outside the set FALLS BACK to the default, and Veo3's duration input has no
option check at all. The whatIf reply echoes none of it, and there is no live
lookup to make instead (`generation.getGenerationConfig` carries gate state, not
graph options). So the only pre-spend place to catch it is locally.

**And without the table the path is not merely unchecked, it is wrong.** The
pre-change CLI sent `txt2img` + images for every ecosystem; the server routed a
video key to the image hub, whose ecosystem `correct` re-pointed it at an image
ecosystem. Measured on civitai.com, 2026-12-04, pre-change binary:
`--ecosystem Veo3 --image …` priced **1** Buzz with image factors
`{size, steps, scheduler, quantity}` — a still image, billed. The video
workflow value (`img2vid`) therefore has to be SENT, and sending it requires
knowing which keys are video ecosystems.

**The bounds that make it tolerable — keep all four:**

- **(i) It only ever REFUSES.** A stale row refuses a value the server would now
   accept; nothing in the table widens what is sent. That is the failure item 13
   names, accepted knowingly, in the direction that costs no Buzz.
- **(ii) Default model version only.** Options differ per version (Kling legacy
   5|10 s, V3 5–15, V4 3–30), so `--checkpoint`/`--lora` are refused on the video
   path rather than modelled.
- **(iii) Every row cites its graph file and line** (`source`, at civitai/civitai
   `0c378162b3`) and **was priced live with `--dry-run`** before it was added.
   HyV1 was dropped because its default model answered every estimate with
   "… is not enabled for generation" — an unverifiable row is not added.
   `TestVideoEcosystemTableLedger` makes adding or dropping a row deliberate.
- **(iv) The image path is untouched.** A non-video `--ecosystem` is still sent
   unexamined; "Grok", which is both an image and a video ecosystem, stays on the
   image-edit path.

**🔴 CORRECTION AFTER THE FIRST TWO PAID RUNS (2026-12-04) — the table first
read the GRAPHS only, and the HANDLERS decide what is sent.** Two operator-
approved smoke runs with a 1024x1280 (4:5) still failed; each workflow's own
record shows a debit and an equal credit (392 / 670):

- **Seedance** (`8753561-20261204204114375-b6gd`) was sent `aspectRatio: "16:9"`:
  its img2vid graph keeps an aspectRatio node whose default is 16:9, and
  `seedance.handler.ts:31` sends the node and never reads the image. The table
  had said nothing was sent unless `--aspect-ratio` was given. Its provider then
  refused the still: `externalTOSViolation: true`, message "… the input image
  'content[1]' may contain real person".
- **Veo3** (`8753561-20261204204121545-knwj`) was sent `aspectRatio: "1:1"`:
  `veo3.handler.ts:16-21,55-56` snaps the image to the nearest of
  16:9/1:1/9:16, and 4:5 is nearest 1:1. The SITE never sends that: its image
  input crops a Veo3 first frame to 16:9 or 9:16 first (`veo3.graph.ts:55`,
  imagesDef `aspectRatios`, "allowed aspect ratios for cropping",
  `ImageUploadMultipleInput.tsx:71-72`). The step failed in ~3 s with `output: {}`
  and no reason anywhere in `getWorkflow`: step `jobs` are not serialized by the
  orchestrator API (`blocks/workflow-failure.ts:19`), and no workflow-level field
  carries one. **Cause NOT established** (no message exists to read); the 1:1
  ratio for a frame the site would never send is the leading explanation.
  A photoreal-person refusal is not excluded, but the Seedance refusal arrived
  with a flag and a message, and this one carried neither.

So each row now carries a FRAME rule, read from the handler:
`frameSnapped` (Veo3, GeminiOmni 16:9|9:16; MiniMaxH3's five ratios — the still
must already be one of them, refused on its header before upload),
`frameFromFlag` (Seedance — `--aspect-ratio` required and must match the still),
`frameFromProvider` (Kling, Vidu, HappyHorse — no ratio sent, provider decides,
not checked). And a video step's `output.message` + `externalTOSViolation` are
now read as the failure reason.

**Which providers refuse photoreal people in the input image.** Seedance:
CONFIRMED by the measured refusal above. Every other supported ecosystem:
UNKNOWN — the server code states no such rule for any video engine
(`provider-errors.ts` only brands and sanitises messages; no handler or graph
mentions people), and no other provider policy is referenced in the code. Do
not record any of them as permitting it.

**🔴 THE KEY LISTS ARE A HAND-KEPT MIRROR AND DO NOT FAIL CLOSED.**
`videoEcosystems` plus `unsupportedVideoEcosystems` mirror the video hub's
branch keys in civitai/civitai
`src/shared/form-graph/generation/video/hub.graph.ts:94-121` — checked at
`0c378162b3` and re-checked unchanged at `317d279c09` (2026-12-05). A video
engine added upstream after that is in NEITHER list: it is not refused, goes out
as `txt2img`, and is re-pointed at an image ecosystem and billed — the original
hazard. Re-check both lists against that file whenever upstream adds a video
engine. The whatIf reply cannot close this at runtime: it echoes no workflow,
output type or ecosystem (`orchestration-new.service.ts` `whatIfFromGraph`
returns cost, transactions, ready, preparation and the substitution/warning
records only).

**The MUSIC key list has the same hole.** `aceEcosystem` plus
`unsupportedAudioEcosystems` (`internal/cmd/generate_music.go`) mirror the audio
hub's branch keys in civitai/civitai
`src/shared/form-graph/generation/audio/hub.graph.ts:46-54` (`Ace`,
`MiniMaxMusic3`, `YuE2`, `Sonilo`, `SeedAudio`) — checked at `42b38cae76`
(2026-12-05). An audio engine added upstream after that is in neither list: it
is not refused, goes out as `txt2img`, and is re-pointed at an image ecosystem
and billed. Re-check both lists against that file whenever upstream adds an
audio engine — and re-check this video list against `video/hub.graph.ts` at the
same time, since the two hubs move together.

**What it does NOT cover:** a NEW video ecosystem is neither driven nor refused
until listed (it goes out as `txt2img`, exactly the pre-change hazard); and
Wan/LTXV are refused because their handlers emit `suppressOutput` intermediate
steps the download path does not yet filter.

## 🔴 THE MUSIC PATH (`--ecosystem Ace`) — the same exception, extended

**Read this before changing `internal/cmd/generate_music.go`.** Music added a
second vendored per-ecosystem fact set under the video table's exception, with
the same four bounds, for the same reason. Every fact below was read at
civitai/civitai `42b38cae76`.

**Why it must be modelled at all.** Like a video key, `Ace` sent as `txt2img`
is re-pointed at an image ecosystem. Measured on civitai.com 2026-12-05 with the
pre-change binary: `generate "…" --ecosystem Ace --dry-run` priced **1** Buzz
with image factors `{quantity, scheduler, size, steps}`. So the workflow
`txt2music` (`src/shared/generation/config/workflows.ts:475-483`, no
`featureFlag`) is SENT, and sending it requires knowing that `Ace`
(`packages/civitai-shared/src/basemodel.constants.ts:991-996`; the audio hub's
branch, `src/shared/form-graph/generation/audio/hub.graph.ts:46-54`) is a music
key. With it, the same request priced **11** Buzz for 40 s with factors
`{base 16, duration 0.667, size, steps}`.

**What is vendored, and what deliberately is not:**

- (i) **Refuse-only.** The CLI sends `aceAudioMode` (`ace.graph.ts:180`) and,
  per arm, only that arm's nodes: simple → `prompt` (`:83-86`); custom →
  `musicDescription` (`:125-128`) + optional `lyrics` (`:129-132`).
  `--image` (a cover, `:165-167`, which the handler muxes into an MP4 for an
  account without the `music` flag, `ace.handler.ts:95-107`), `--checkpoint`,
  `--lora`, `--quantity`, `--negative-prompt` and `--aspect-ratio` are refused;
  so are a prompt with `--music` (custom declares no prompt node) and
  `--instrumental`/`--lyrics` without it (simple mode's handler drafts its own
  lyrics with a chat step and sings them, `ace.handler.ts:74-93,114-120`).
- (ii) **Default model only** (`basemodel.constants.ts:1960-1966`, model
  2864949, `modelLocked`). cfg/steps/bpm/weights are not exposed.
- (iii) **`--duration` is NOT range-checked locally, and that is measured, not
  forgotten.** Unlike the video sliders, ACE's duration (`ace.graph.ts:169-179`,
  1-190) uses `clampCoerce` as a `coerce`, which runs only on trusted writes,
  so the REQUEST parse refuses an out-of-range value rather than clamping it.
  Measured with `--dry-run`: 0 → `400 duration: Too small: expected number to
  be >=1`; 191 and 500 → `400 … <=190`; 1 and 190 priced (factors 0.0167 and
  3.167). The server already refuses before any spend, so a local copy of the
  bounds would only be a table that can go stale.
- (iv) **"Instrumental" is an ABSENT `lyrics` key, and the CLI makes the user
  say so.** The graph has no instrumental node; the site's song page treats "no
  lyrics" as instrumental (`src/components/Music/SongDetail/SongDetailStage.tsx:43,205`). Because "no lyrics" and "forgot --lyrics" are the
  same request, `--music` requires exactly one of `--instrumental` /
  `--lyrics <file>`, and an empty lyrics file is refused (the handler's
  `removeEmpty`, `ace.handler.ts:109`, would drop it). **Not verified on a paid
  run** that ACE produces no vocals with no lyrics at the default
  `vocalWeight` 0.5 (`:144-145`).

**The estimate strips `musicDescription` and `lyrics`** like the prompt
(item 15): `whatIfFromGraph` defaults both to `"cost-estimation"`
(`orchestration-new.service.ts:2287-2297`). They are audited at SUBMIT
(`:2037-2059`), so a clean `--dry-run` says nothing about moderation.

**Output.** `aceStepAudio` returns a singular `output.blob` of type `audio`
(`orchestration-new.service.ts:2851-2856`), already read by the `blob`
container. Its `{ext}` falls back to `.mp3` (`src/client-utils/edge-url.ts:42-46`,
and "the song stays an MP3" when no cover is sent, `ace.handler.ts:95-97`).
A failed song reports through `output.errors` (`blocks/workflow-failure.ts:8-11`,
"audio generation"), which was already read. Neither the extension nor the
failure shape has been observed on a live run from this CLI.

**🔴 DOES NOT FAIL CLOSED, LIKE THE VIDEO LISTS.** `unsupportedAudioEcosystems`
(MiniMaxMusic3, YuE2, Sonilo, SeedAudio — `hub.graph.ts:49-52`) is a hand-kept
mirror. An audio engine added upstream later is in neither place and goes out as
`txt2img`. Re-check `hub.graph.ts` when upstream adds one.

## The sibling defect, and the REFUSAL THAT WAS DRAFTED AND WITHDRAWN

civitai/cli#342 is the same defect pointing the other way: on the same run a
graph carrying `resources:[{modelVersionId:128713,type:"Checkpoint"}]` **plus**
`--fail-on-substitution` was charged 28 Buzz and ran model version 2442439, with
no warning, no substitution report and no refusal. So the CLI warned about the
key the server honoured and stayed silent about the one it dropped.

**Detecting that `resources` was dropped is exactly what this item forbids** —
it needs a per-workflow table of which keys the server honours — and it was not
attempted, then or now.

🔴 **The first fix was a REFUSAL of the `--input` + `--fail-on-substitution`
combination, and it was withdrawn before merge. Do not reinstate it.** The
premise was that the flag "structurally cannot fire" on a raw graph. It is false.
`substitutionRefusal` reads `quote.ModelSubstitutions` — the record returned by
the **estimate** — not `o.checkpoint`, so on `--input` the flag is a **working
pre-spend guard**: it refuses before the submit, and nothing is charged.
Refusing the combination would have deleted a guard that works in order to close
a gap somewhere else, on the CLI's only irreversible-spend path.

The defect was never "the flag is broken". It is that its coverage is **partial
and undocumented** — and the fix for undocumented is documentation.
`inputSubstitutionCoverageNote` is that documentation: an unconditional warning
whenever the two flags appear together, pinned by the golden
`generate_input_fail_on_substitution_coverage_note.txt`, and behaviourally
backed by `TestGenerateInput_FailOnSubstitutionStillFiresOnARawGraph`, which
proves the "LIVE" claim rather than asserting it.

🔴 **The note is UNCONDITIONAL on the two flags and never reads the graph, and
that is what makes it wordable.** A version that inspected the file — "does it
name a model at the top level, or under `resources`?" — would be the per-key
registry this item forbids. Firing always makes a claim about the FLAG's
coverage; firing selectively would make a claim about the FILE's contents.

🔴 **The tempting wrong sentence, and why it is this item's own error.** It is
natural to write *"covers top-level model substitutions only; nested `resources`
are not reported"*, because item 21(a) says `whatIfFromGraph` carries
**TOP-LEVEL** substitutions. But item 21(a) is about **where in the REPLY the
record is carried** — the reply's own top level, versus nested under
`metadata` — a fact about this CLI's transport. It says nothing about **which
model reference in the REQUEST graph** the server substitutes and reports on.
Reading the first as the second manufactures a per-key rule about the server's
graph registry out of one paid observation, which is precisely the mistake the
`unknownKeyWarning` retraction above documents. `generate_input_test.go` carries
a retraction check for those phrasings.

---

13. **The CLI deliberately validates NOTHING about the generation graph, and
    that is the feature.** `internal/genapi/graph.go` models a handful of fields
    and `--input` passes a caller's graph through byte-for-byte. It does not
    vendor, and must never vendor: the ecosystem keys, the ~51 per-engine
    graphs, the sampler enum, the resolution/aspect-ratio buckets, the
    per-ecosystem defaults, the tier limits, or any cost table. The server
    re-derives every one of them at submit time from state the CLI cannot see —
    a caller's usable (non-disabled, non-memberOnly) ecosystem set, for one, so
    even the *default* model differs between a free and a member account — so a
    vendored copy buys no correctness, goes stale, and starts **refusing valid
    new inputs**, which is worse than the gap it closes. This is the same
    anti-mirror judgement as item 8, with money on it.
    Two consequences that look like missing features:
    (a) `KnownGraphKeys()` (`graph.go`) is derived by REFLECTION over the struct
    tags, never hand-listed, and it answers *"does the CLI model this key?"* —
    **not** *"does the server accept it?"*. `unknownKeyWarning`
    (`internal/cmd/generate_input.go`) is worded to say exactly that and must
    stay worded that way; a warning phrased as "invalid key" would be a
    validation claim this CLI has no authority to make.
    (b) The one bounded exception is `serverQuantityClamp` in
    `internal/cmd/generate.go` — a **warn-only** constant, currently 10, that
    **fails soft**: it warns and sends anyway. It exists because the server
    silently CLAMPS an out-of-range quantity (measured: 10000 → 10, −5 → 1) with
    no error, so a `--quantity 40` typo charges for 10 and gives the user no
    signal at all. Because it only warns, a stale number produces a needless
    note, never a blocked valid request. Do not promote it to validation, and do
    not add siblings for the other clamped fields without the same fail-soft
    shape.
    **Live lookups are not mirrors**, which is why one is allowed:
    `ResolveModelVersion` (`internal/genapi/versions.go`) resolves
    `--checkpoint` / `--lora` ids against the existing public
    `GET /api/v1/model-versions/{id}` before submitting. It is a round-trip, so
    it carries no drift cost, and it buys two things nothing else can. A
    **nonexistent** checkpoint id is otherwise accepted with HTTP 200, the
    ecosystem default silently substituted, and **billed** (measured on one
    ecosystem: the correct id priced 160, while a nonexistent id, a
    foreign-ecosystem id, and no model at all ALL priced 60 — the server's own
    comment says this correction is visible on-site and invisible through a
    non-browser path). And `Graph.Resources` entries **require** `model:{type}`,
    which is not derivable from a version id — a bare id and `{id}` alone are
    both 400s, while a *wrong* type is silently accepted. The type must come
    from the lookup, never a guess.
