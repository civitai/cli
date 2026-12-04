package cmd

// The image-to-video FRAME rule and the failure reasons of a refused video run.
//
// 🔴 Every case here is regression coverage for a PAID failure, measured on
// civitai.com on 2026-12-04 with this branch at d598de2 and a 1024x1280 (4:5)
// still:
//   - Seedance, workflow 8753561-20261204204114375-b6gd: sent `aspectRatio:
//     "16:9"` (its node's default — the image is never consulted), then refused
//     by the provider: "… may contain real person".
//   - Veo3, workflow 8753561-20261204204121545-knwj: sent `aspectRatio: "1:1"`
//     (the handler's nearest of 16:9/1:1/9:16 to 4:5); failed with an empty
//     output and no reason.
// Each test here was run against d598de2 and failed there.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// portraitStill is the measured still's shape: 1024x1280, 4:5 — NOT a ratio any
// snapping ecosystem sends.
func portraitStill(t *testing.T) string {
	t.Helper()
	return writeFixture(t, t.TempDir(), "still-4x5.png", pngBytes(t, 1024, 1280))
}

func TestGenerateVideo_FrameRuleRefusesAMismatchedStill(t *testing.T) {
	cases := []struct {
		name, eco, aspect string
		want              []string
	}{
		{"Veo3 snaps a 4:5 still to 1:1 (the measured failure)", "Veo3", "",
			[]string{"is 1024x1280", "needs a first frame that is already 16:9 or 9:16", "Crop the image to 9:16 first"}},
		{"GeminiOmni snaps to 16:9|9:16", "GeminiOmni", "",
			[]string{"needs a first frame that is already 16:9 or 9:16", "Crop the image to 9:16 first"}},
		{"MiniMaxH3 snaps to its five ratios", "MiniMaxH3", "",
			[]string{"needs a first frame that is already 16:9 or 4:3 or 1:1 or 3:4 or 9:16", "Crop the image to 3:4 first"}},
		{"Seedance sends --aspect-ratio, which must match the still", "Seedance", "9:16",
			[]string{"is 1024x1280, which is not --aspect-ratio 9:16", "nearest offered: 3:4"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &genSeams{}
			o := baseOpts()
			o.ecosystem = tc.eco
			o.images = []string{portraitStill(t)}
			o.aspectRatio = tc.aspect
			o.assumeYes = true
			_, _, err := runImg(t, s, o)
			if err == nil {
				t.Fatal("a still whose shape disagrees with the ratio the server sends must be refused")
			}
			if !errors.Is(err, ErrUsage) {
				t.Errorf("errors.Is(err, ErrUsage) = false: %v", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q\nlacks %q", err, w)
				}
			}
			// 🔴 Refused on the HEADER, before the upload.
			if s.uploadCalls != 0 || s.whatIfCalls != 0 || s.submitCalls != 0 {
				t.Errorf("upload=%d whatIf=%d submit=%d, want 0/0/0", s.uploadCalls, s.whatIfCalls, s.submitCalls)
			}
		})
	}
}

// Seedance never reads the image: without --aspect-ratio the server sends its
// default 16:9 (the measured run). Refused before anything is read or uploaded.
func TestGenerateVideo_SeedanceRequiresAnAspectRatio(t *testing.T) {
	s := &genSeams{}
	o := baseOpts()
	o.ecosystem = "Seedance"
	o.images = []string{portraitStill(t)}
	o.assumeYes = true
	_, _, err := runImg(t, s, o)
	if err == nil || !errors.Is(err, ErrUsage) {
		t.Fatalf("err = %v, want a usage error", err)
	}
	for _, w := range []string{"--ecosystem Seedance needs --aspect-ratio", "sends its default 16:9"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q lacks %q", err, w)
		}
	}
	if s.uploadCalls != 0 || s.whatIfCalls != 0 {
		t.Errorf("upload=%d whatIf=%d, want 0/0", s.uploadCalls, s.whatIfCalls)
	}
}

// The remote (https) --image path is checked too, on the fetched header.
func TestGenerateVideo_FrameRuleAppliesToARemoteImage(t *testing.T) {
	body := pngBytes(t, 1024, 1280)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	s := &genSeams{downloadBlob: func(ctx context.Context, u string) (*http.Response, error) {
		return http.Get(srv.URL) //nolint:noctx // loopback fixture
	}}
	o := baseOpts()
	o.ecosystem = "Veo3"
	o.images = []string{"https://example.com/still.png"}
	o.dryRun = true
	_, _, err := runImg(t, s, o)
	if err == nil || !strings.Contains(err.Error(), "needs a first frame that is already 16:9 or 9:16") {
		t.Fatalf("err = %v, want the frame refusal", err)
	}
	if s.whatIfCalls != 0 {
		t.Errorf("whatIf=%d, want 0", s.whatIfCalls)
	}
}

// POSITIVE CONTROLS for the zeros above, same harness: a 9:16 still (1080x1920)
// on Veo3 uploads, prices and names the ratio the server will send; and a 4:5
// still on Kling — which sends no ratio — is NOT refused (invariant guard).
func TestGenerateVideo_FrameRulePositiveControls(t *testing.T) {
	t.Run("Veo3 with a 9:16 still", func(t *testing.T) {
		s := &genSeams{}
		o := baseOpts()
		o.ecosystem = "Veo3"
		o.images = []string{writeFixture(t, t.TempDir(), "still-9x16.png", pngBytes(t, 1080, 1920))}
		o.dryRun = true
		_, errb, err := runImg(t, s, o)
		if err != nil {
			t.Fatalf("a 9:16 still on Veo3 was refused: %v", err)
		}
		if s.uploadCalls != 1 || s.whatIfCalls != 1 {
			t.Fatalf("upload=%d whatIf=%d, want 1/1", s.uploadCalls, s.whatIfCalls)
		}
		if !strings.Contains(errb.String(), "  Shape:      9:16 (from the image; the server sends this ratio)\n") {
			t.Errorf("the screen must state the ratio the server will send:\n%s", errb.String())
		}
	})
	t.Run("Kling with a 4:5 still (no ratio is sent)", func(t *testing.T) {
		s := &genSeams{}
		o := baseOpts()
		o.ecosystem = "Kling"
		o.images = []string{portraitStill(t)}
		o.dryRun = true
		_, errb, err := runImg(t, s, o)
		if err != nil {
			t.Fatalf("Kling sends no ratio, so a 4:5 still must not be refused: %v", err)
		}
		if !strings.Contains(errb.String(), "1024x1280 image, sent as given (the provider decides; not checked here)") {
			t.Errorf("the screen must say the provider decides:\n%s", errb.String())
		}
	})
}

// --- failure reasons ---------------------------------------------------------

// refusedSeedanceWorkflow is the measured Seedance failure, redacted to its
// shape: a `videoGen` step whose reason is a single `output.message` beside
// `externalTOSViolation: true` — no `errors` array at all.
const refusedSeedanceWorkflow = `{"id":"wf_refused","status":"failed","steps":[{"$type":"videoGen","name":"$0","status":"failed","metadata":{},
  "output":{"externalTOSViolation":true,"message":"The request failed because the input image 'content[1]' may contain real person. Request id: 0217"}}]}`

// 🔴 The CLI printed "the orchestrator often supplies no failure reason" while
// the payload held the provider's reason. It must print the reason, and — keyed
// off the boolean, not the words — that the same input will be refused again.
func TestGenerateVideo_FailedRunPrintsTheProvidersRefusal(t *testing.T) {
	withStdinTTY(t, false)
	clock := newFakeClock()
	calls := 0
	s := &genSeams{poll: clock.cfg()}
	s.getWorkflow = scriptedWorkflows(&calls, refusedSeedanceWorkflow)
	o := videoOpts(t, "Seedance")
	o.noWait = false
	o.assumeYes = true
	o.outDir = t.TempDir()
	o.timeout = 0
	c, _, _ := genCmd("")
	err := runGenerate(c, s.deps(t), o)
	if err == nil {
		t.Fatal("a failed workflow must be an error")
	}
	msg := err.Error()
	for _, w := range []string{
		"The server reported: The request failed because the input image 'content[1]' may contain real person",
		// Literal, not the constant: this file must compile against d598de2.
		"flagged this as a content-policy refusal of the input (externalTOSViolation)",
	} {
		if !strings.Contains(msg, w) {
			t.Errorf("error lacks %q:\n%s", w, msg)
		}
	}
	if strings.Contains(msg, noFailureReasonNote) {
		t.Errorf("the 'no failure reason' caveat printed although the payload carried one:\n%s", msg)
	}
}

// INVARIANT GUARD: the Veo3 shape — failed, `output: {}` — still gets the
// no-reason caveat and NO content-refusal note (there is no flag to key off).
func TestGenerateVideo_FailedRunWithNoReasonSaysSo(t *testing.T) {
	withStdinTTY(t, false)
	clock := newFakeClock()
	calls := 0
	s := &genSeams{poll: clock.cfg()}
	s.getWorkflow = scriptedWorkflows(&calls,
		`{"id":"wf_veo","status":"failed","steps":[{"$type":"videoGen","name":"$0","status":"failed","metadata":{},"output":{}}]}`)
	o := videoOpts(t, "Veo3")
	o.noWait = false
	o.assumeYes = true
	o.outDir = t.TempDir()
	o.timeout = 0
	c, _, _ := genCmd("")
	err := runGenerate(c, s.deps(t), o)
	if err == nil || !strings.Contains(err.Error(), noFailureReasonNote) {
		t.Fatalf("err = %v, want the no-reason caveat", err)
	}
	if strings.Contains(err.Error(), "content-policy refusal") {
		t.Errorf("a content-refusal note printed with no externalTOSViolation flag:\n%s", err)
	}
}
