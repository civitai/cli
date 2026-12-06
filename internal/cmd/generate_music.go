package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/civitai/cli/internal/genapi"
)

// Music generation through `civitai generate --ecosystem Ace`.
//
// Every server fact below was read at civitai/civitai 42b38cae76. Paths are
// relative to that repo:
//
//	ECO  packages/civitai-shared/src/basemodel.constants.ts:991-996 (id
//	     ECO.AceAudio, key 'Ace'), :1960-1966 (default model 2864949, locked)
//	WF   src/shared/generation/config/workflows.ts:475-483 (txt2music, no
//	     featureFlag; ecosystems AceAudio, MiniMaxMusic3, YuE2, Sonilo, SeedAudio)
//	HUB  src/shared/form-graph/generation/audio/hub.graph.ts:46-54
//	GRAPH src/shared/form-graph/generation/audio/ace.graph.ts
//	HANDLER src/server/services/orchestrator/form-graph/ace.handler.ts
//
// This is the same bounded exception to AGENTS.md item 13 that the video table
// is, and it is recorded beside it (claudedocs/decisions/13, "THE MUSIC
// PATH"). It only ever REFUSES; nothing here widens what is sent.

// musicWorkflow is the workflow value a music run sends (WF :475).
//
// 🔴 SENT BY THE CLI, LIKE videoWorkflow, AND FOR THE SAME REASON. Without it
// the request goes out as txt2img, the image hub's ecosystem `correct`
// re-points `Ace` at an image ecosystem, and a still image is priced and
// billed. Measured on civitai.com 2026-12-05 with the pre-change binary:
// `generate "…" --ecosystem Ace --dry-run` priced 1 Buzz with image factors
// {quantity, scheduler, size, steps}.
const musicWorkflow = "txt2music"

// aceEcosystem is ACE Audio's ecosystem key (ECO :993, HUB :48). Exact case:
// the server's keys are case-sensitive.
const aceEcosystem = "Ace"

// The two arms of ACE's `aceAudioMode` branch (GRAPH :147-151, :180).
const (
	// aceModeSimple: one `prompt` (GRAPH :83-86). The HANDLER first runs a
	// chat-completion step that WRITES lyrics, a description, bpm and key from
	// it (HANDLER :74-93) and feeds those to the song step (:114-120) — so a
	// simple-mode song always has generated lyrics.
	aceModeSimple = "simple"
	// aceModeCustom: `musicDescription` (required, GRAPH :125-128) and
	// optional `lyrics` (:129-132), sent to the song step as written
	// (HANDLER :121-129). No lyrics means no words.
	aceModeCustom = "custom"
)

// unsupportedAudioEcosystems are the audio hub's OTHER keys (HUB :49-52).
// Refused by name, not sent, for the same reason as the unsupported video
// keys: without the music workflow they would be re-pointed at an image
// ecosystem and billed, and with it this CLI would be sending graphs (their
// own nodes, modes and instrumental switches) it has not read.
//
// 🔴 LIKE THE VIDEO LISTS, THIS DOES NOT FAIL CLOSED: an audio engine added
// upstream after 42b38cae76 is in neither place and goes out as txt2img.
var unsupportedAudioEcosystems = []string{"MiniMaxMusic3", "YuE2", "Sonilo", "SeedAudio"}

// maxLyricsFileBytes bounds what --lyrics reads. It is a guard on THIS
// process's memory, not a mirror of the server's lyrics limit (the server
// refuses an over-length value itself, GRAPH :129-132 -> defs.ts textDef,
// whose `coerce` never runs on the request parse).
const maxLyricsFileBytes = 1 << 20

// isMusicRun reports whether this invocation builds an ACE Audio music graph.
// validateMusicOpts has already refused every music invocation it cannot
// build, so past validation the exact key is the whole test.
func isMusicRun(o generateOpts) bool {
	return strings.TrimSpace(o.ecosystem) == aceEcosystem
}

// lookupAudioEcosystem classifies an --ecosystem value: isAudio reports that
// it names an audio ecosystem at all (any letter case), canonical is the key
// it names.
func lookupAudioEcosystem(raw string) (canonical string, isAudio bool) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", false
	}
	for _, k := range append([]string{aceEcosystem}, unsupportedAudioEcosystems...) {
		if strings.EqualFold(k, name) {
			return k, true
		}
	}
	return "", false
}

// musicFlagsUsed names the music-only flags given, for refusals.
func musicFlagsUsed(o generateOpts) []string {
	var used []string
	if o.musicSet {
		used = append(used, "--music")
	}
	if o.lyricsPath != "" {
		used = append(used, "--lyrics")
	}
	if o.instrumental {
		used = append(used, "--instrumental")
	}
	return used
}

// validateMusicOpts is the music path's local gate. It runs BEFORE any
// network call, and every refusal is a usage error (exit 2) that has spent
// nothing. It also reads the --lyrics file, so a missing or empty file is a
// local error rather than a song sent with no words.
//
// 🔴 EACH REFUSAL REPLACES A SILENT SERVER-SIDE OUTCOME THAT IS BILLED. The
// server does not reject an undeclared node: the graph engine drops it and
// the song is priced and generated without it.
func validateMusicOpts(o *generateOpts) error {
	canonical, isAudio := lookupAudioEcosystem(o.ecosystem)
	name := strings.TrimSpace(o.ecosystem)
	if !isAudio {
		if used := musicFlagsUsed(*o); len(used) > 0 {
			return asUsageError(fmt.Errorf(
				"%s %s music-only — pass --ecosystem %s. Nothing was priced or submitted; any other ecosystem's graph has no such node, so the server would drop the value without a word",
				strings.Join(used, ", "), plural(len(used), "is", "are"), aceEcosystem))
		}
		return nil
	}
	if name != aceEcosystem {
		if canonical == aceEcosystem {
			return asUsageError(fmt.Errorf(
				"--ecosystem %q: ecosystem keys are case-sensitive — did you mean %q? Nothing was priced or submitted; the server does not recognise %q",
				name, aceEcosystem, name))
		}
		return asUsageError(fmt.Errorf(
			"--ecosystem %s is a music ecosystem this CLI does not drive yet — supported for music: %s. Nothing was priced or submitted",
			canonical, aceEcosystem))
	}

	// Flags the ACE graph does not take. Each one would be dropped (or, for
	// --image, turn the song into a video) and the result billed.
	switch {
	case len(o.images) > 0:
		// GRAPH :165-167: ACE's `images` node is a COVER image, and for an
		// account without the site's music flag the handler muxes it into an
		// MP4 over the song (HANDLER :95-107). Not a reference image at all.
		return asUsageError(errors.New(
			"--image is not supported with --ecosystem Ace: ACE's image is an album COVER, and depending on your account the server would mux it with the song into a video instead of an audio file. " +
				"Drop --image. Nothing was uploaded or submitted"))
	case o.checkpointSet || len(o.loras) > 0:
		return asUsageError(errors.New(
			"--checkpoint and --lora are not supported with --ecosystem Ace: it runs its locked default model (ACE Audio XL Turbo), and this CLI does not model the other versions' settings. " +
				"Drop them. Nothing was priced or submitted"))
	case o.quantitySet:
		return asUsageError(errors.New(
			"--quantity is not supported with --ecosystem Ace: its music graph declares no quantity, so the server would ignore it and make one song. " +
				"Run the command once per song. Nothing was priced or submitted"))
	case o.negativePrompt != "":
		return asUsageError(errors.New(
			"--negative-prompt is not accepted by --ecosystem Ace: its music graph declares no negative prompt, so the server would drop it without a word. " +
				"Drop the flag. Nothing was priced or submitted"))
	case o.aspectRatio != "":
		return asUsageError(errors.New(
			"--aspect-ratio is not accepted by --ecosystem Ace: a song has no aspect ratio, so the server would drop it without a word. " +
				"Drop the flag. Nothing was priced or submitted"))
	}

	if !o.musicSet {
		// Simple mode: the positional prompt. The server writes the lyrics.
		if o.instrumental || o.lyricsPath != "" {
			return asUsageError(fmt.Errorf(
				"%s needs --music \"<description>\": without it the run uses ACE's simple mode, where the server drafts its OWN lyrics from your prompt with a chat model and sings them — "+
					"it takes no lyrics and has no instrumental switch, so the flag would be dropped. Nothing was priced or submitted",
				strings.Join(musicFlagsUsed(*o), " and ")))
		}
		return nil
	}

	// Custom mode.
	if strings.TrimSpace(o.prompt) != "" {
		return asUsageError(errors.New(
			"a prompt argument cannot be combined with --music: --music selects ACE's custom mode, whose graph has no prompt node, so the server would drop the prompt without a word. " +
				"Put the words in --music, or drop --music to let the server write the song from the prompt (simple mode)"))
	}
	if strings.TrimSpace(o.music) == "" {
		return asUsageError(errors.New(
			"--music is empty — describe the music, e.g. --music \"light jazz, brushed drums, upright bass\""))
	}
	switch {
	case o.instrumental && o.lyricsPath != "":
		return asUsageError(errors.New("--instrumental and --lyrics contradict each other — pass one"))
	case !o.instrumental && o.lyricsPath == "":
		// 🔴 On the wire "instrumental" and "forgot the lyrics" are the SAME
		// request (no `lyrics` key), and it is billed either way, so the
		// choice has to be stated rather than inferred from an absence.
		return asUsageError(errors.New(
			"--music needs --instrumental (no vocals) or --lyrics <file> (the words to sing) — the two send different songs and this CLI will not guess which you meant. Nothing was priced or submitted"))
	}
	if o.lyricsPath != "" {
		text, err := readLyricsFile(o.lyricsPath)
		if err != nil {
			return err
		}
		o.lyrics = text
	}
	return nil
}

// readLyricsFile reads --lyrics. An empty or whitespace-only file is refused:
// the handler drops an empty value (HANDLER :109, removeEmpty), so it would go
// out as an instrumental the user did not ask for.
func readLyricsFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", asUsageError(fmt.Errorf("--lyrics %s: %w", path, err))
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxLyricsFileBytes+1))
	if err != nil {
		return "", asUsageError(fmt.Errorf("--lyrics %s: %w", path, err))
	}
	if len(data) > maxLyricsFileBytes {
		return "", asUsageError(fmt.Errorf("--lyrics %s is larger than %d bytes — that is not a lyrics sheet", path, maxLyricsFileBytes))
	}
	if !utf8.Valid(data) {
		return "", asUsageError(fmt.Errorf("--lyrics %s is not UTF-8 text", path))
	}
	text := string(data)
	if strings.TrimSpace(text) == "" {
		return "", asUsageError(fmt.Errorf(
			"--lyrics %s is empty — an empty lyrics value is dropped by the server and the song would be made with no words. Pass --instrumental for that", path))
	}
	return text, nil
}

// applyMusicGraph turns a validated music invocation into the ACE graph. Only
// nodes the chosen arm declares are set.
func applyMusicGraph(o generateOpts, built *resolvedGraph) {
	g := &built.graph
	g.Workflow = musicWorkflow
	built.music = true
	if o.durationSet {
		g.Duration = genapi.Ptr(o.duration)
	}
	if !o.musicSet {
		g.AceAudioMode = aceModeSimple
		return
	}
	g.AceAudioMode = aceModeCustom
	g.MusicDescription = o.music
	g.Lyrics = o.lyrics // "" for --instrumental: omitempty keeps the key ABSENT
}

// musicModeLine renders the Mode row of the pre-spend screens.
func musicModeLine(o generateOpts) string {
	switch {
	case !o.musicSet:
		return "simple — the server writes the lyrics, description, tempo and key from your prompt with a chat model, then sings them"
	case o.instrumental:
		return "custom, instrumental — your --music description, no lyrics sent"
	default:
		return "custom — your --music description and the lyrics in " + o.lyricsPath
	}
}
