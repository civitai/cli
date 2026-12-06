package cmd

// Music (ACE Audio) through `civitai generate --ecosystem Ace`.
//
// 🔴 THIS FILE USES ONLY generateOpts FIELDS THAT EXISTED BEFORE THE MUSIC
// PATH, on purpose — the same split generate_video_test.go makes. It compiles
// and runs against the pre-change code, which is how each regression guard
// here was shown to FAIL there before it was trusted to pass here. The
// --music / --lyrics / --instrumental cases need the new fields and live in
// generate_music_custom_test.go.
//
// Each refusal asserts its exit-code KIND (ErrUsage), the sentence naming the
// hazard, and ZERO calls on the upload, estimate and submit seams — paired with
// TestGenerateMusic_PositiveControl, which drives the same counters above zero
// through the same harness.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/civitai/cli/internal/genapi"
)

// musicOpts is a valid simple-mode music run: a prompt and --ecosystem Ace.
func musicOpts() generateOpts {
	o := baseOpts()
	o.prompt = "a mellow light jazz tune about rainy cafes"
	o.ecosystem = "Ace"
	return o
}

// 🔴 The regression: `--ecosystem Ace` must go out as `workflow: txt2music`
// with the arm selected. Before this, it went out as txt2img and the image
// hub re-pointed it at an image ecosystem — measured on civitai.com with the
// pre-change binary: priced 1 Buzz with image factors {quantity, scheduler,
// size, steps}. Asserted on the DECODED payload.
func TestGenerateMusic_SimpleModeSendsTheMusicGraph(t *testing.T) {
	s := &genSeams{}
	o := musicOpts()
	o.duration, o.durationSet = 40, true
	o.dryRun = true
	if _, _, err := runImg(t, s, o); err != nil {
		t.Fatalf("runGenerate: %v", err)
	}
	m := decodeGraph(t, s)
	want := map[string]any{
		"workflow":     "txt2music",
		"ecosystem":    "Ace",
		"aceAudioMode": "simple",
		"duration":     float64(40),
		"prompt":       "a mellow light jazz tune about rainy cafes",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %#v, want %#v", k, m[k], v)
		}
	}
	// Exactly those keys: the simple arm declares no other node this CLI sets.
	if len(m) != len(want) {
		t.Errorf("graph = %#v, want exactly the keys %v", m, want)
	}
}

// Item 14: with no --duration the key is ABSENT, so the server applies its
// own default (60 s, ace.graph.ts:61) — never a Go zero, which it refuses.
func TestGenerateMusic_UnsetDurationIsAbsent(t *testing.T) {
	s := &genSeams{}
	o := musicOpts()
	o.dryRun = true
	_, errb, err := runImg(t, s, o)
	if err != nil {
		t.Fatalf("runGenerate: %v", err)
	}
	m := decodeGraph(t, s)
	if m["workflow"] != "txt2music" {
		t.Fatalf("workflow = %v, want txt2music", m["workflow"])
	}
	if _, ok := m["duration"]; ok {
		t.Errorf("duration = %#v on the wire, want it absent", m["duration"])
	}
	if !strings.Contains(errb.String(), "  Duration:   the ecosystem's default (not sent)\n") {
		t.Errorf("the screen must say the length is the server's default:\n%s", errb.String())
	}
}

// 🔴 Each row would NOT be refused by the server: it would drop the node (or,
// for --image, mux a cover into a VIDEO), or re-point the ecosystem — and
// bill it. Every one must stop before any request.
func TestGenerateMusic_RefusesWhatTheServerWouldSilentlyRewrite(t *testing.T) {
	cases := []struct {
		name string
		mod  func(t *testing.T, o *generateOpts)
		want string
	}{
		{"an image (ACE's image is a cover, muxed into a video)",
			func(t *testing.T, o *generateOpts) {
				o.images = []string{writeFixture(t, t.TempDir(), "c.png", pngBytes(t, 8, 8))}
			},
			"--image is not supported with --ecosystem Ace"},
		{"a checkpoint",
			func(t *testing.T, o *generateOpts) { o.checkpoint, o.checkpointSet = 123, true },
			"--checkpoint and --lora are not supported with --ecosystem Ace"},
		{"a LoRA",
			func(t *testing.T, o *generateOpts) { o.loras = []string{"250712"} },
			"--checkpoint and --lora are not supported with --ecosystem Ace"},
		{"a quantity",
			func(t *testing.T, o *generateOpts) { o.quantity, o.quantitySet = 2, true },
			"--quantity is not supported with --ecosystem Ace"},
		{"a negative prompt",
			func(t *testing.T, o *generateOpts) { o.negativePrompt = "vocals" },
			"--negative-prompt is not accepted by --ecosystem Ace"},
		{"an aspect ratio",
			func(t *testing.T, o *generateOpts) { o.aspectRatio = "1:1" },
			"--aspect-ratio is not accepted by --ecosystem Ace"},
		{"the key in the wrong case",
			func(t *testing.T, o *generateOpts) { o.ecosystem = "ace" },
			`ecosystem keys are case-sensitive — did you mean "Ace"?`},
		{"a music engine this CLI does not drive",
			func(t *testing.T, o *generateOpts) { o.ecosystem = "YuE2" },
			"--ecosystem YuE2 is a music ecosystem this CLI does not drive yet"},
		{"another undriven music engine, wrong case",
			func(t *testing.T, o *generateOpts) { o.ecosystem = "minimaxmusic3" },
			"--ecosystem MiniMaxMusic3 is a music ecosystem this CLI does not drive yet"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &genSeams{}
			o := musicOpts()
			o.assumeYes = true
			tc.mod(t, &o)
			_, _, err := runImg(t, s, o)
			if err == nil {
				t.Fatal("must be refused before anything is sent")
			}
			if !errors.Is(err, ErrUsage) {
				t.Errorf("errors.Is(err, ErrUsage) = false — a refusal that spent nothing exits 2: %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q\nlacks %q", err, tc.want)
			}
			if s.uploadCalls != 0 || s.whatIfCalls != 0 || s.submitCalls != 0 || s.resolveCalls != 0 {
				t.Errorf("upload=%d whatIf=%d submit=%d resolve=%d, want all 0 — the refusal must precede every request",
					s.uploadCalls, s.whatIfCalls, s.submitCalls, s.resolveCalls)
			}
		})
	}
}

// POSITIVE CONTROL for every zero above, through the SAME harness and the same
// musicOpts: a valid music run with --yes prices once and submits once.
func TestGenerateMusic_PositiveControl(t *testing.T) {
	s := &genSeams{}
	o := musicOpts()
	o.assumeYes = true
	if _, _, err := runImg(t, s, o); err != nil {
		t.Fatalf("positive control FAILED: a valid music run was refused: %v", err)
	}
	if s.whatIfCalls != 1 || s.submitCalls != 1 {
		t.Fatalf("positive control FAILED: whatIf=%d submit=%d, want 1/1", s.whatIfCalls, s.submitCalls)
	}
}

// INVARIANT GUARDS (the pre-change code refuses these too, on its txt2img
// graph): the spend gates are the same gates on a music run. Each is paired
// with the positive control above for the submit counter.
func TestGenerateMusic_SpendGatesStillApply(t *testing.T) {
	t.Run("non-TTY without --yes", func(t *testing.T) {
		withStdinTTY(t, false)
		s := &genSeams{}
		if _, _, err := runImg(t, s, musicOpts()); err == nil || !strings.Contains(err.Error(), "refusing to spend Buzz without --yes") {
			t.Fatalf("err = %v, want the non-interactive refusal", err)
		}
		if s.submitCalls != 0 {
			t.Errorf("🔴 submitted %d time(s) without --yes", s.submitCalls)
		}
	})
	t.Run("--max-cost below the estimate", func(t *testing.T) {
		s := &genSeams{}
		o := musicOpts()
		o.assumeYes = true
		o.maxCost, o.maxCostSet = 11, true // okQuote prices 12
		if _, _, err := runImg(t, s, o); err == nil || !strings.Contains(err.Error(), "exceeds --max-cost 11") {
			t.Fatalf("err = %v, want the --max-cost refusal", err)
		}
		if s.submitCalls != 0 {
			t.Errorf("🔴 submitted %d time(s) above --max-cost", s.submitCalls)
		}
	})
	t.Run("ready:false", func(t *testing.T) {
		s := &genSeams{}
		s.whatIf = func(context.Context, genapi.Graph) (*genapi.WhatIfResult, json.RawMessage, error) {
			q := okQuote(12)
			q.Ready = false
			return q, okQuoteRaw(12), nil
		}
		o := musicOpts()
		o.assumeYes = true
		if _, _, err := runImg(t, s, o); err == nil || !strings.Contains(err.Error(), "ready: false") {
			t.Fatalf("err = %v, want the not-ready refusal", err)
		}
		if s.submitCalls != 0 {
			t.Errorf("🔴 submitted %d time(s) on ready:false", s.submitCalls)
		}
	})
	t.Run("a reported substitution is shown before the spend", func(t *testing.T) {
		s := &genSeams{}
		withQuote(s, subQuote(genapi.SubstitutionUnrecognized), okQuoteRaw(12))
		o := musicOpts()
		o.dryRun = true
		_, errb, err := runImg(t, s, o)
		if err != nil {
			t.Fatalf("dry run: %v", err)
		}
		if !strings.Contains(errb.String(), "999999999") || !strings.Contains(errb.String(), "2436219") {
			t.Errorf("the substitution (both ids) must be reported on a music estimate:\n%s", errb.String())
		}
	})
}

// The quote names the job being bought: txt2music, the mode, no img2img caveat.
func TestGenerateMusic_DryRunScreenNamesTheMusicJob(t *testing.T) {
	s := &genSeams{}
	o := musicOpts()
	o.dryRun = true
	out, errb, err := runImg(t, s, o)
	if err != nil {
		t.Fatalf("runGenerate: %v", err)
	}
	stdout, stderr := out.String(), errb.String()
	if !strings.Contains(stdout, "Workflow:         txt2music\n") {
		t.Errorf("the quote must name the workflow as sent:\n%s", stdout)
	}
	if strings.Contains(stdout, "txt2img") {
		t.Errorf("the music quote names txt2img:\n%s", stdout)
	}
	if !strings.Contains(stderr, "  Mode:       simple — the server writes the lyrics") {
		t.Errorf("the screen must say the server writes the words in simple mode:\n%s", stderr)
	}
}

// --- the download half -------------------------------------------------------

// aceWorkflowPayload is a succeeded ACE simple-mode workflow in the
// orchestrator's shape (orchestration-new.service.ts:2851-2856): a suppressed
// chatCompletion step with no blob, then the aceStepAudio step whose SINGULAR
// `output.blob` is the song.
func aceWorkflowPayload(blobURL, blobID string) string {
	return `{"id":"wf_song","status":"succeeded","steps":[
	  {"$type":"chatCompletion","name":"0","status":"succeeded","metadata":{"suppressOutput":true},
	   "output":{"parsed":{"lyrics":"la la","musicDescription":"jazz","bpm":96,"key":"C"}}},
	  {"$type":"aceStepAudio","name":"1","status":"succeeded","metadata":{},
	   "output":{"blob":{"id":"` + blobID + `","type":"audio","available":true,"url":"` + blobURL + `"},"errors":[]}}]}`
}

// 🔴 The calling contract, end to end against fakes: `--out-dir DIR --out-name
// 'track-{n}{ext}' --yes --json` writes exactly DIR/track-1.<ext> and puts the
// workflow document on stdout.
//
// Each row's expected extension is DISTINCT from the audio default (.mp3)
// except the one row that tests the default, so deleting a source cannot be
// masked by the fallback producing the same name (the mutant
// generate_video_test.go records surviving until its rows were made distinct).
// The traversal row puts path segments in the blob id: the name must still be
// a plain file inside DIR.
func TestGenerateMusic_SavesTheSongWithAnAudioExtension(t *testing.T) {
	cases := []struct {
		name, path, id, want string
	}{
		{"extension on the URL path", "/v2/consumer/blobs/abc.flac", "abc.flac", "track-1.flac"},
		{"extension only on the blob id", "/v2/consumer/blobs/abc", "abc.wav", "track-1.wav"},
		{"no extension anywhere: the audio type's default", "/v2/consumer/blobs/abc", "abc", "track-1.mp3"},
		{"a path-traversal blob id", "/v2/consumer/blobs/abc", "../../../../tmp/evil", "track-1.mp3"},
		{"an unbounded extension is not used", "/v2/consumer/blobs/abc", "abc.mp3%2F..%2Fx", "track-1.mp3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withStdinTTY(t, false)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "mp3-bytes-"+filepath.Base(r.URL.Path))
			}))
			t.Cleanup(srv.Close)
			parent := t.TempDir()
			dir := filepath.Join(parent, "songs")

			clock := newFakeClock()
			calls := 0
			s := &genSeams{poll: clock.cfg(), downloadBlob: presignedFetcher(t, srv.URL, "")}
			s.getWorkflow = scriptedWorkflows(&calls, aceWorkflowPayload(srv.URL+tc.path+"?sig=x", tc.id))

			o := musicOpts()
			o.noWait = false
			o.assumeYes = true
			o.jsonOut = true
			o.outDir = dir
			o.outName = "track-{n}{ext}"
			o.timeout = 0
			c, out, errb := genCmd("")
			if err := runGenerate(c, s.deps(t), o); err != nil {
				t.Fatalf("generate: %v\nstderr:\n%s", err, errb.String())
			}
			entries, _ := filepath.Glob(filepath.Join(dir, "*"))
			if len(entries) != 1 || filepath.Base(entries[0]) != tc.want {
				t.Fatalf("files written = %v, want exactly [%s] — one song, the suppressed chat step yields nothing", entries, tc.want)
			}
			// Nothing outside DIR: the parent holds only DIR itself.
			if siblings, _ := os.ReadDir(parent); len(siblings) != 1 {
				t.Errorf("%d entries beside the out dir, want 0 — a file escaped --out-dir", len(siblings)-1)
			}
			body, err := os.ReadFile(entries[0])
			if err != nil || !strings.HasPrefix(string(body), "mp3-bytes-") {
				t.Errorf("%s = %q, %v — want the served bytes", tc.want, body, err)
			}
			var doc map[string]any
			if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
				t.Fatalf("--json stdout is not one JSON document: %v\n%s", err, out.String())
			}
			if doc["id"] != "wf_song" {
				t.Errorf("stdout id = %v, want wf_song", doc["id"])
			}
		})
	}
}

// INVARIANT GUARD (the errors container was already read): a failed
// aceStepAudio step reports its reason where audio generation writes it,
// `output.errors` (civitai/civitai -> src/server/services/blocks/
// workflow-failure.ts:8-11, "audio generation").
func TestGenerateMusic_FailureReasonIsSurfaced(t *testing.T) {
	withStdinTTY(t, false)
	const said = "ACE worker ran out of memory"
	payload := `{"id":"wf_song","status":"failed","steps":[{"$type":"aceStepAudio","name":"0","status":"failed","metadata":{},
	  "output":{"errors":["` + said + `"]}}]}`
	clock := newFakeClock()
	calls := 0
	s := &genSeams{poll: clock.cfg()}
	s.getWorkflow = scriptedWorkflows(&calls, payload)
	s.downloadBlob = func(context.Context, string) (*http.Response, error) {
		return nil, errors.New("nothing is deliverable, so no fetch should happen")
	}
	o := musicOpts()
	o.noWait = false
	o.assumeYes = true
	o.outDir = t.TempDir()
	o.timeout = 0
	c, _, _ := genCmd("")
	err := runGenerate(c, s.deps(t), o)
	if err == nil {
		t.Fatal("a failed song reported success")
	}
	if !strings.Contains(err.Error(), said) {
		t.Errorf("the server's reason is missing:\n%s", err)
	}
}
