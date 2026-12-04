package cmd

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// videoWorkflow is the workflow value an image-to-video run sends.
//
// 🔴 UNLIKE img2img, THE CLI SENDS THE VIDEO WORKFLOW ITSELF, and that is not a
// departure from item 19(a). There is no server-side promotion to lean on: the
// server's `normalizeVideoWorkflow` only ever DEMOTES (`img2vid` with no images
// becomes `txt2vid`), and a `txt2img` request carrying a video ecosystem is
// routed to the IMAGE hub, whose ecosystem field `correct`s an incompatible key
// to an image ecosystem with no diagnostic — a still image is generated and
// billed. (civitai/civitai -> orchestration-new.service.ts `normalizeVideoWorkflow`;
// src/shared/form-graph/generation/shared.ts `ecosystemFieldSchemas` `correct`
// -> ecosystem-gates.ts `resolveCompatibleEcosystem`.)
const videoWorkflow = "img2vid"

// videoDuration is what an ecosystem's img2vid graph accepts for `duration`, in
// whole seconds: either a closed option set, or an inclusive range in steps of 1.
type videoDuration struct {
	options  []int
	min, max int
}

func (d videoDuration) accepts(n int) bool {
	if len(d.options) > 0 {
		for _, v := range d.options {
			if v == n {
				return true
			}
		}
		return false
	}
	return n >= d.min && n <= d.max
}

func (d videoDuration) String() string {
	if len(d.options) > 0 {
		parts := make([]string, len(d.options))
		for i, v := range d.options {
			parts[i] = strconv.Itoa(v)
		}
		return "one of " + strings.Join(parts, ", ")
	}
	return fmt.Sprintf("%d to %d", d.min, d.max)
}

// videoEcosystem is what this CLI knows about ONE video ecosystem's
// image-to-video graph, at the server's DEFAULT model version for it.
type videoEcosystem struct {
	// duration is nil when the img2vid graph declares NO duration node — the
	// engine picks the length itself, and a sent `duration` would be deleted.
	duration *videoDuration
	// aspectRatios is nil when the img2vid graph declares no aspectRatio node —
	// the ratio is DERIVED FROM THE SOURCE IMAGE, and a sent value would be
	// deleted. Otherwise it is the closed option set.
	aspectRatios []string
	// negativePrompt reports that the graph declares a negativePrompt node.
	negativePrompt bool
	// source is where each claim above was read, at civitai/civitai 0c378162b3,
	// under src/shared/form-graph/generation/video/. It is carried in the table
	// so a reviewer re-checking a row has the line to re-read.
	source string
}

// videoEcosystems is the VENDORED table of video ecosystems this CLI drives.
//
// 🔴 THIS IS A DELIBERATE, BOUNDED EXCEPTION TO AGENTS.md ITEM 13, AND THE
// EXCEPTION IS RECORDED THERE (claudedocs/decisions/13-…md, "the video
// ecosystem table"). Item 13 forbids vendoring per-ecosystem graph facts
// because a stale copy refuses valid input. On the video graphs the other
// failure is the expensive one: every flag a video graph does not declare is
// DELETED server-side with no diagnostic (the graph engine drops a node whose
// `when` is false), a slider value outside its range is SNAPPED to the bound,
// and an aspect ratio outside the option set FALLS BACK to the default — HTTP
// 200 and billed in every case, and the whatIf reply carries no echo of what
// the server kept. So `--duration 20` on MiniMaxH3 would bill a 15-second clip,
// and `--aspect-ratio 9:16` on Veo3 image-to-video would be thrown away and the
// ratio taken from the image. The only place either can be caught before the
// spend is here.
//
// The direction a stale row fails in is REFUSAL, never a charge: an out-of-date
// row refuses a value the server would now accept (fix: update the row), and an
// ecosystem missing from the table is refused by name. Nothing in it widens what
// is sent. Rows describe the DEFAULT model version only — options differ per
// version (Kling's legacy build takes 5 or 10 seconds, its V3 5–15, its V4
// 3–30), which is why --checkpoint is refused on the video path.
//
// Every row was read from the graph file named in `source`; the dry-run
// estimates in the PR that added this table priced each one live.
var videoEcosystems = map[string]videoEcosystem{
	// Veo 3, default "Fast". img2vid derives its ratio from the source (:72-76).
	// 🔴 Its duration INPUT is a bare z.coerce.number() with no option check
	// (:43, :77-88), so nothing server-side refuses a 5 — the only bound is the
	// option list the site offers (:32-36), held here.
	"Veo3": {
		duration:       &videoDuration{options: []int{4, 6, 8}},
		negativePrompt: true,
		source:         "veo3.graph.ts:32-36 (durations), :67 (default Fast), :71 (textBlock), :72-76 (aspectRatio txt2vid only), :77-88 (duration)",
	},
	// Kling, default V2.5 Turbo -> the legacy branch: duration enum '5'|'10',
	// no aspectRatio on img2vid, negative prompt via textBlock.
	"Kling": {
		duration:       &videoDuration{options: []int{5, 10}},
		negativePrompt: true,
		source:         "kling.graph.ts:49-52 (durations), :80 (textBlock), :81-85 (aspectRatio not on img2vid), :99 (duration enum), :220 (default V2.5 Turbo)",
	},
	// Seedance, default v2 mini: slider 4-15, and the ONE supported ecosystem
	// whose img2vid graph keeps an aspectRatio node.
	"Seedance": {
		duration:     &videoDuration{min: 4, max: 15},
		aspectRatios: []string{"21:9", "16:9", "4:3", "1:1", "3:4", "9:16"},
		source:       "seedance.graph.ts:46-53 (ratios), :80 (default v2 mini), :93-98 (aspectRatio, every workflow), :99-105 (duration 4-15 off the 30s builds), :109 (no negative prompt)",
	},
	// MiniMax H3, default comfy build: slider min 4 (comfy) to 15.
	"MiniMaxH3": {
		duration: &videoDuration{min: 4, max: 15},
		source:   "minimax.graph.ts:91-96 (comfy min 4), :187 (default comfy), :216-224 (aspectRatio not on img2vid), :225-228 (duration max 15), :230 (no negative prompt)",
	},
	// Vidu, default Q1: NO duration node at all on Q1, ratio derived on img2vid.
	"Vidu": {
		source: "vidu.graph.ts:100 (default Q1), :132-149 (no aspectRatio on img2vid), :152-157 (duration only on Q3/Q4), :164 (prompt only)",
	},
	// HappyHorse, default v1.1: slider 3-15, ratio derived on img2vid.
	"HappyHorse": {
		duration: &videoDuration{min: 3, max: 15},
		source:   "happy-horse.graph.ts:75 (default v1.1), :94-97 (aspectRatio txt2vid/ref2vid only), :99 (duration 3-15), :106 (prompt only)",
	},
	// Gemini Omni, default 1.2 Flash: with ONE image, slider 3-15 (a second
	// image would narrow it to 3-10, but this CLI sends exactly one).
	"GeminiOmni": {
		duration: &videoDuration{min: 3, max: 15},
		source:   "gemini-omni.graph.ts:36 (DURATION 3-15), :52 (default 1.2 Flash), :65 (no aspectRatio on img2vid), :66-69 (duration), :70 (prompt only)",
	},
}

// unsupportedVideoEcosystems are the video hub's OTHER ecosystem keys
// (civitai/civitai -> src/shared/form-graph/generation/video/hub.graph.ts:94-121).
// They are refused by name rather than sent, because the alternative is worse
// than a refusal: without the video workflow the request lands on the image hub
// and is silently re-pointed at an image ecosystem (see videoWorkflow).
//
// Why each family is not driven yet — the reason is the point of the list:
//   - Wan* and LTXV2*: their handlers emit intermediate `suppressOutput` steps
//     (wan.handler.ts:178-192, ltx.handler.ts:73), which the download path does
//     not yet filter, so the pre-interpolation clip would be saved as a result;
//     Wan also derives its backend ecosystem from the resolution.
//   - Flux3Video: options depend on a keyframe/draft model this CLI does not model.
//   - HyV1: its default model answered every estimate with a 400 ("… is not
//     enabled for generation", civitai.com, 2026-12-04), so no row could be
//     priced live, and an unverified row is the thing this table must not hold.
//
// 🔴 "Grok" IS DELIBERATELY ABSENT. It is both a video AND an image ecosystem
// (workflows.ts TXT2IMG_IDS), and `--ecosystem Grok --image x` is a working
// image edit today. Refusing it here would break that.
var unsupportedVideoEcosystems = []string{
	"WanVideo", "WanVideo14B_T2V", "WanVideo14B_I2V_720p", "WanVideo14B_I2V_480p",
	"WanVideo-22-T2V-A14B", "WanVideo-22-I2V-A14B", "WanVideo-22-TI2V-5B",
	"WanVideo-25-T2V", "WanVideo-25-I2V", "WanVideo27", "WanVideo30",
	"LTXV2", "LTXV23", "LTXV25", "Flux3Video", "HyV1",
}

// supportedVideoEcosystemList renders the table's keys, sorted, for messages.
func supportedVideoEcosystemList() string {
	keys := make([]string, 0, len(videoEcosystems))
	for k := range videoEcosystems {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

// videoEcosystemHelp renders the per-ecosystem options for `generate --help`
// FROM THE TABLE, so the help cannot state a range the check does not enforce.
func videoEcosystemHelp() string {
	keys := make([]string, 0, len(videoEcosystems))
	for k := range videoEcosystems {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		e := videoEcosystems[k]
		dur := "no --duration (the model picks the length)"
		if e.duration != nil {
			dur = "--duration " + e.duration.String() + " s"
		}
		ratio := "ratio from the image"
		if e.aspectRatios != nil {
			ratio = "--aspect-ratio " + strings.Join(e.aspectRatios, "|")
		}
		neg := ""
		if e.negativePrompt {
			neg = "; --negative-prompt"
		}
		fmt.Fprintf(&b, "  %-11s %s; %s%s\n", k, dur, ratio, neg)
	}
	return strings.TrimRight(b.String(), "\n")
}

// lookupVideoEcosystem classifies an --ecosystem value. `isVideo` reports that
// it names a video ecosystem at all (supported or not, any letter case); `spec`
// is set only for an EXACT, supported key.
func lookupVideoEcosystem(raw string) (spec *videoEcosystem, canonical string, isVideo bool) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return nil, "", false
	}
	if s, ok := videoEcosystems[name]; ok {
		return &s, name, true
	}
	for k := range videoEcosystems {
		if strings.EqualFold(k, name) {
			return nil, k, true
		}
	}
	for _, k := range unsupportedVideoEcosystems {
		if strings.EqualFold(k, name) {
			return nil, k, true
		}
	}
	return nil, "", false
}

// isVideoRun reports whether this invocation builds an image-to-video graph.
// validateVideoOpts has already refused every video invocation it cannot build,
// so past validation "names a supported video ecosystem" is the whole test.
func isVideoRun(o generateOpts) bool {
	spec, _, _ := lookupVideoEcosystem(o.ecosystem)
	return spec != nil
}

// validateVideoOpts is the video path's local gate. Like validateImageOpts it
// runs BEFORE any network call — before the upload, the estimate and the submit
// — and every refusal is a usage error (exit 2) that has spent nothing.
//
// 🔴 EACH REFUSAL BELOW REPLACES A SILENT SERVER-SIDE REWRITE THAT IS BILLED.
// The server does not reject any of these: it deletes the undeclared node,
// snaps the out-of-range slider, falls back to the default ratio, or routes the
// request to a different ecosystem — and charges for the result. See
// videoEcosystems for the evidence and for why the table is vendored.
func validateVideoOpts(o *generateOpts) error {
	spec, canonical, isVideo := lookupVideoEcosystem(o.ecosystem)
	if !isVideo {
		if o.durationSet {
			return asUsageError(fmt.Errorf(
				"--duration applies to image-to-video only — pass a video --ecosystem (%s) and one --image. "+
					"Nothing was priced or submitted; an image graph has no duration node, so the server would drop the value without a word",
				supportedVideoEcosystemList()))
		}
		return nil
	}
	name := strings.TrimSpace(o.ecosystem)
	if spec == nil {
		if canonical != name && videoEcosystemsHas(canonical) {
			return asUsageError(fmt.Errorf(
				"--ecosystem %q: ecosystem keys are case-sensitive — did you mean %q? Nothing was priced or submitted; the server does not recognise %q and would generate with its default ecosystem instead",
				name, canonical, name))
		}
		return asUsageError(fmt.Errorf(
			"--ecosystem %s is a video ecosystem this CLI does not drive yet — supported for image-to-video: %s. Nothing was priced or submitted",
			canonical, supportedVideoEcosystemList()))
	}

	switch {
	case len(o.images) == 0:
		return asUsageError(fmt.Errorf(
			"--ecosystem %s is a video ecosystem: this command does image-to-video, so pass exactly one --image (the clip's first frame). "+
				"Without it the request would not be a video job at all. Nothing was priced or submitted", name))
	case len(o.images) > 1:
		return asUsageError(fmt.Errorf(
			"image-to-video takes exactly one --image (the clip's first frame); %d were given. Nothing was uploaded or submitted — "+
				"a second image would be read by some engines as a LAST frame and silently dropped by others",
			len(o.images)))
	case o.checkpointSet || len(o.loras) > 0:
		return asUsageError(fmt.Errorf(
			"--checkpoint and --lora are not supported with a video ecosystem: this CLI only knows the options of %s's DEFAULT model version, "+
				"and the options differ per version. Drop them to use the default. Nothing was priced or submitted", name))
	case o.quantitySet:
		return asUsageError(fmt.Errorf(
			"--quantity is not supported with --ecosystem %s: its video graph declares no quantity, so the server would ignore it and make one clip. "+
				"Run the command once per clip. Nothing was priced or submitted", name))
	case o.negativePrompt != "" && !spec.negativePrompt:
		return asUsageError(fmt.Errorf(
			"--negative-prompt is not accepted by --ecosystem %s: its video graph declares no negative prompt, so the server would drop it without a word. "+
				"Drop the flag. Nothing was priced or submitted", name))
	}

	if o.aspectRatio != "" {
		if spec.aspectRatios == nil {
			return asUsageError(fmt.Errorf(
				"--aspect-ratio is not accepted by --ecosystem %s for image-to-video: it takes the clip's shape FROM THE --image, and the server would drop the value without a word. "+
					"Crop or pad the image to the ratio you want instead. Nothing was priced or submitted", name))
		}
		if !containsString(spec.aspectRatios, o.aspectRatio) {
			return asUsageError(fmt.Errorf(
				"--aspect-ratio %q is not one --ecosystem %s offers (%s) — the server would not refuse it, it would silently use its default ratio. Nothing was priced or submitted",
				o.aspectRatio, name, strings.Join(spec.aspectRatios, ", ")))
		}
	}

	if o.durationSet {
		if spec.duration == nil {
			return asUsageError(fmt.Errorf(
				"--duration is not accepted by --ecosystem %s: its default model picks the clip length itself and declares no duration, so the server would drop the value without a word. "+
					"Drop the flag. Nothing was priced or submitted", name))
		}
		if !spec.duration.accepts(o.duration) {
			return asUsageError(fmt.Errorf(
				"--duration %d is not accepted by --ecosystem %s — it takes %s seconds. Nothing was priced or submitted; "+
					"the server would not reliably refuse it (out-of-range values are snapped to the nearest bound and billed)",
				o.duration, name, spec.duration))
		}
	}
	return nil
}

func videoEcosystemsHas(k string) bool {
	_, ok := videoEcosystems[k]
	return ok
}

// videoDurationLine renders the Duration row of the pre-spend surfaces. With no
// --duration the key is ABSENT from the request (item 14), so the line says the
// server picks, and names no number: the default is the server's to apply.
func videoDurationLine(o generateOpts) string {
	if o.durationSet {
		return fmt.Sprintf("%d s", o.duration)
	}
	return "the ecosystem's default (not sent)"
}
