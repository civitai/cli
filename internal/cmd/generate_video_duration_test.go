package cmd

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

// --duration, checked against what each video ecosystem's DEFAULT model accepts.
//
// 🔴 The values are LITERALS read off the server's graph files, never derived
// from videoEcosystems: a test that iterated the table would agree with any
// edit to it. Each range is probed at BOTH bounds and one step OUTSIDE each, so
// an off-by-one in either comparison fails here; each enum is probed with a
// member and a value between members.
func TestGenerateVideo_DurationIsCheckedPerEcosystem(t *testing.T) {
	cases := []struct {
		eco      string
		duration int
		ok       bool
		want     string // a fragment of the refusal
	}{
		// Veo3: options 4/6/8 (veo3.graph.ts:32-36) — the SERVER does not check it.
		{"Veo3", 4, true, ""},
		{"Veo3", 8, true, ""},
		{"Veo3", 5, false, "it takes one of 4, 6, 8 seconds"},
		// Kling legacy (default V2.5 Turbo): enum 5/10 (kling.graph.ts:49-52).
		{"Kling", 10, true, ""},
		{"Kling", 7, false, "it takes one of 5, 10 seconds"},
		// MiniMaxH3 comfy: slider 4-15, which SNAPS server-side.
		{"MiniMaxH3", 4, true, ""},
		{"MiniMaxH3", 15, true, ""},
		{"MiniMaxH3", 3, false, "it takes 4 to 15 seconds"},
		{"MiniMaxH3", 16, false, "it takes 4 to 15 seconds"},
		// Seedance v2 mini: 4-15.
		{"Seedance", 4, true, ""},
		{"Seedance", 16, false, "it takes 4 to 15 seconds"},
		// HappyHorse / GeminiOmni: 3-15.
		{"HappyHorse", 3, true, ""},
		{"HappyHorse", 2, false, "it takes 3 to 15 seconds"},
		{"GeminiOmni", 15, true, ""},
		{"GeminiOmni", 16, false, "it takes 3 to 15 seconds"},
		// Vidu Q1 declares NO duration node: any value would be deleted.
		{"Vidu", 5, false, "--duration is not accepted by --ecosystem Vidu"},
	}
	for _, tc := range cases {
		name := tc.eco + "/" + map[bool]string{true: "accepts ", false: "refuses "}[tc.ok] + strconv.Itoa(tc.duration)
		t.Run(name, func(t *testing.T) {
			s := &genSeams{}
			o := videoOpts(t, tc.eco)
			o.duration, o.durationSet = tc.duration, true
			o.dryRun = true
			_, _, err := runImg(t, s, o)
			if tc.ok {
				if err != nil {
					t.Fatalf("a valid --duration was refused: %v", err)
				}
				m := decodeGraph(t, s)
				if m["duration"] != float64(tc.duration) {
					t.Errorf("duration on the wire = %#v, want %d", m["duration"], tc.duration)
				}
				return
			}
			if err == nil {
				t.Fatalf("--duration %d on %s must be refused", tc.duration, tc.eco)
			}
			if !errors.Is(err, ErrUsage) {
				t.Errorf("errors.Is(err, ErrUsage) = false: %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q lacks %q", err, tc.want)
			}
			if s.uploadCalls != 0 || s.whatIfCalls != 0 {
				t.Errorf("upload=%d whatIf=%d, want 0/0 — the refusal must precede every request", s.uploadCalls, s.whatIfCalls)
			}
		})
	}
}

// --duration means nothing off the video path. An image graph has no duration
// node, so the value would be dropped without a word — refuse it.
func TestGenerateVideo_DurationOffTheVideoPathIsRefused(t *testing.T) {
	t.Run("an image ecosystem", func(t *testing.T) {
		s := &genSeams{}
		o := imgOpts("Qwen", writeFixture(t, t.TempDir(), "a.png", pngBytes(t, 8, 8)))
		o.duration, o.durationSet = 5, true
		o.dryRun = true
		_, _, err := runImg(t, s, o)
		if err == nil || !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "--duration applies to image-to-video and music only") {
			t.Fatalf("err = %v, want the image-to-video-only usage error", err)
		}
		if s.uploadCalls != 0 || s.whatIfCalls != 0 {
			t.Errorf("upload=%d whatIf=%d, want 0/0", s.uploadCalls, s.whatIfCalls)
		}
	})
	t.Run("plain text-to-image", func(t *testing.T) {
		s := &genSeams{}
		o := baseOpts()
		o.duration, o.durationSet = 5, true
		o.dryRun = true
		_, _, err := runImg(t, s, o)
		if err == nil || !strings.Contains(err.Error(), "--duration applies to image-to-video and music only") {
			t.Fatalf("err = %v, want the image-to-video-only usage error", err)
		}
	})
	t.Run("with --input", func(t *testing.T) {
		s := &genSeams{}
		o := baseOpts()
		o.prompt = ""
		o.inputPath = "g.json"
		o.duration, o.durationSet = 5, true
		o.dryRun = true
		_, _, err := runImg(t, s, o)
		if err == nil || !strings.Contains(err.Error(), "--input cannot be combined with --duration") {
			t.Fatalf("err = %v, want the --input mutual-exclusion error naming --duration", err)
		}
	})
}

// The quote states the length being bought when --duration is given.
func TestGenerateVideo_ScreenStatesTheDuration(t *testing.T) {
	s := &genSeams{}
	o := videoOpts(t, "Kling")
	o.duration, o.durationSet = 10, true
	o.dryRun = true
	_, errb, err := runImg(t, s, o)
	if err != nil {
		t.Fatalf("runGenerate: %v", err)
	}
	if !strings.Contains(errb.String(), "  Duration:   10 s\n") {
		t.Errorf("the pre-spend screen must state the requested length:\n%s", errb.String())
	}
}

// LEDGER, both directions: the set of ecosystems the CLI drives for
// image-to-video, as a literal. Adding a row (an ecosystem whose graph nobody
// re-read and priced) or dropping one fails here and has to be done on purpose.
// And the unsupported list must never capture Grok — an image ecosystem too.
func TestVideoEcosystemTableLedger(t *testing.T) {
	want := map[string]bool{"Veo3": true, "Kling": true, "Seedance": true, "MiniMaxH3": true,
		"Vidu": true, "HappyHorse": true, "GeminiOmni": true}
	for k := range videoEcosystems {
		if !want[k] {
			t.Errorf("videoEcosystems gained %q — re-read its graph, price it with --dry-run, then add it here", k)
		}
		if videoEcosystems[k].source == "" {
			t.Errorf("videoEcosystems[%q] has no source citation", k)
		}
	}
	for k := range want {
		if _, ok := videoEcosystems[k]; !ok {
			t.Errorf("videoEcosystems lost %q", k)
		}
	}
	for _, k := range unsupportedVideoEcosystems {
		if strings.EqualFold(k, "Grok") {
			t.Error("Grok must not be refused as a video ecosystem: --ecosystem Grok --image is a working image edit")
		}
		if _, ok := videoEcosystems[k]; ok {
			t.Errorf("%q is both supported and unsupported", k)
		}
	}
}
