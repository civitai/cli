package cmd

// Image-to-video through `civitai generate`.
//
// 🔴 THIS FILE USES ONLY generateOpts FIELDS THAT EXISTED BEFORE THE VIDEO PATH,
// on purpose: it is the half of the coverage that can be compiled and run
// against the pre-change code, which is how each guard here was shown to FAIL
// there before it was trusted to pass here. The --duration cases need the new
// field and live in generate_video_duration_test.go.
//
// Every refusal is asserted with its exit-code KIND (ErrUsage), the specific
// sentence that names the hazard, and ZERO calls on the upload, estimate and
// submit seams — paired with TestGenerateVideo_PositiveControl, which drives
// the same counters above zero through the same harness.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// videoOpts is a valid image-to-video invocation on `eco` with one local 9:16
// image (72x128). Seedance never reads the image's shape, so it also needs the
// matching --aspect-ratio to be valid.
func videoOpts(t *testing.T, eco string) generateOpts {
	t.Helper()
	o := baseOpts()
	o.ecosystem = eco
	o.images = []string{writeFixture(t, t.TempDir(), "still.png", pngBytes(t, 72, 128))}
	if eco == "Seedance" {
		o.aspectRatio = "9:16"
	}
	return o
}

func decodeGraph(t *testing.T, s *genSeams) map[string]any {
	t.Helper()
	raw, err := json.Marshal(s.lastGraph)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return m
}

// 🔴 The regression: a video ecosystem must go out as `workflow: img2vid`.
// Before this, the CLI sent `txt2img` + images for EVERY ecosystem, and the
// server routed a video key to the image hub, whose ecosystem `correct`
// re-pointed it at an image ecosystem — measured on civitai.com with the
// pre-change binary: `--ecosystem Veo3 --image …` priced 1 Buzz with image
// factors {size, steps, scheduler, quantity}, i.e. a still image, billed.
// Asserted on the DECODED payload, never a substring.
func TestGenerateVideo_SendsTheImg2vidWorkflow(t *testing.T) {
	for _, eco := range []string{"Veo3", "Kling", "Seedance", "MiniMaxH3", "Vidu", "HappyHorse", "GeminiOmni"} {
		t.Run(eco, func(t *testing.T) {
			s := &genSeams{uploadReplyURL: "https://orchestration.civitai.com/v2/consumer/blobs/STILL.png"}
			o := videoOpts(t, eco)
			o.dryRun = true
			if _, _, err := runImg(t, s, o); err != nil {
				t.Fatalf("runGenerate: %v", err)
			}
			m := decodeGraph(t, s)
			if m["workflow"] != "img2vid" {
				t.Errorf("workflow = %v, want \"img2vid\" — a txt2img request is re-pointed at an IMAGE ecosystem and billed", m["workflow"])
			}
			if m["ecosystem"] != eco {
				t.Errorf("ecosystem = %v, want %q", m["ecosystem"], eco)
			}
			imgs, _ := m["images"].([]any)
			if len(imgs) != 1 {
				t.Fatalf("images = %#v, want exactly one entry (the first frame)", m["images"])
			}
			first, _ := imgs[0].(map[string]any)
			if first["url"] != "https://orchestration.civitai.com/v2/consumer/blobs/STILL.png" ||
				first["width"] != float64(72) || first["height"] != float64(128) {
				t.Errorf("images[0] = %#v, want the uploaded blob at 72x128", first)
			}
			// Item 14: nothing the user did not pass may appear. (videoOpts passes
			// --aspect-ratio for Seedance only.)
			unset := []string{"duration", "quantity", "negativePrompt", "model", "resources"}
			if eco != "Seedance" {
				unset = append(unset, "aspectRatio")
			}
			for _, k := range unset {
				if _, ok := m[k]; ok {
					t.Errorf("unset %q is present on the wire as %#v — it must be absent", k, m[k])
				}
			}
		})
	}
}

// INVARIANT GUARD (not regression coverage — the pre-change code passes it
// too): "Grok" is BOTH an image and a video ecosystem, and `--ecosystem Grok
// --image x` is a working image EDIT. The video path must not capture it.
func TestGenerateVideo_GrokStaysOnTheImageEditPath(t *testing.T) {
	s := &genSeams{}
	o := imgOpts("Grok", writeFixture(t, t.TempDir(), "a.png", pngBytes(t, 40, 30)))
	o.dryRun = true
	if _, _, err := runImg(t, s, o); err != nil {
		t.Fatalf("runGenerate: %v", err)
	}
	if m := decodeGraph(t, s); m["workflow"] != "txt2img" {
		t.Errorf("workflow = %v, want txt2img — Grok image edits must keep the server-side promotion", m["workflow"])
	}
}

// 🔴 Each row is an invocation the server would NOT refuse: it would delete
// the undeclared node, fall back to its default ratio, or route the request to
// another ecosystem — and bill it. Every one must stop before the upload.
func TestGenerateVideo_RefusesWhatTheServerWouldSilentlyRewrite(t *testing.T) {
	two := func(t *testing.T) []string {
		d := t.TempDir()
		return []string{writeFixture(t, d, "a.png", pngBytes(t, 8, 8)), writeFixture(t, d, "b.png", pngBytes(t, 8, 8))}
	}
	cases := []struct {
		name string
		mod  func(t *testing.T, o *generateOpts)
		want string
	}{
		{"aspect ratio where the graph derives it from the image (Veo3)",
			func(t *testing.T, o *generateOpts) { o.aspectRatio = "9:16" },
			"--aspect-ratio is not accepted by --ecosystem Veo3 for image-to-video"},
		{"aspect ratio outside the ecosystem's set (Seedance)",
			func(t *testing.T, o *generateOpts) { o.ecosystem = "Seedance"; o.aspectRatio = "2:3" },
			`--aspect-ratio "2:3" is not one --ecosystem Seedance offers (21:9, 16:9, 4:3, 1:1, 3:4, 9:16)`},
		{"negative prompt on a graph without one (MiniMaxH3)",
			func(t *testing.T, o *generateOpts) { o.ecosystem = "MiniMaxH3"; o.negativePrompt = "blurry" },
			"--negative-prompt is not accepted by --ecosystem MiniMaxH3"},
		{"no image",
			func(t *testing.T, o *generateOpts) { o.images = nil },
			"--ecosystem Veo3 is a video ecosystem: this command does image-to-video, so pass exactly one --image"},
		{"two images",
			func(t *testing.T, o *generateOpts) { o.images = two(t) },
			"image-to-video takes exactly one --image (the clip's first frame); 2 were given"},
		{"a checkpoint (per-version options are not modelled)",
			func(t *testing.T, o *generateOpts) { o.checkpoint, o.checkpointSet = 123, true },
			"--checkpoint and --lora are not supported with a video ecosystem"},
		{"a LoRA",
			func(t *testing.T, o *generateOpts) { o.loras = []string{"250712"} },
			"--checkpoint and --lora are not supported with a video ecosystem"},
		{"a quantity (no quantity node)",
			func(t *testing.T, o *generateOpts) { o.quantity, o.quantitySet = 2, true },
			"--quantity is not supported with --ecosystem Veo3"},
		{"a video ecosystem this CLI does not drive",
			func(t *testing.T, o *generateOpts) { o.ecosystem = "WanVideo27" },
			"--ecosystem WanVideo27 is a video ecosystem this CLI does not drive yet"},
		{"a supported key in the wrong case",
			func(t *testing.T, o *generateOpts) { o.ecosystem = "veo3" },
			`ecosystem keys are case-sensitive — did you mean "Veo3"?`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &genSeams{}
			o := videoOpts(t, "Veo3")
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
// videoOpts: a valid video invocation with --yes uploads once, prices once and
// submits once. And the one ecosystem that DOES take a ratio on img2vid takes it.
func TestGenerateVideo_PositiveControl(t *testing.T) {
	s := &genSeams{}
	o := videoOpts(t, "Seedance")
	o.aspectRatio = "9:16"
	o.assumeYes = true
	if _, _, err := runImg(t, s, o); err != nil {
		t.Fatalf("positive control FAILED: a valid video run was refused: %v", err)
	}
	if s.uploadCalls != 1 || s.whatIfCalls != 1 || s.submitCalls != 1 {
		t.Fatalf("positive control FAILED: upload=%d whatIf=%d submit=%d, want 1/1/1", s.uploadCalls, s.whatIfCalls, s.submitCalls)
	}
	if m := decodeGraph(t, s); m["aspectRatio"] != "9:16" {
		t.Errorf("aspectRatio = %v, want 9:16 on Seedance, whose img2vid graph declares the node", m["aspectRatio"])
	}
}

// The spend gate is the same gate. INVARIANT GUARDS (the pre-change code
// refuses these too, on its txt2img graph): a non-interactive video run
// without --yes is refused and never submitted, and --max-cost still compares
// the ESTIMATE. Paired with the positive control above for the submit counter.
func TestGenerateVideo_SpendGatesStillApply(t *testing.T) {
	t.Run("non-TTY without --yes", func(t *testing.T) {
		withStdinTTY(t, false)
		s := &genSeams{}
		o := videoOpts(t, "Kling")
		if _, _, err := runImg(t, s, o); err == nil || !strings.Contains(err.Error(), "refusing to spend Buzz without --yes") {
			t.Fatalf("err = %v, want the non-interactive refusal", err)
		}
		if s.submitCalls != 0 {
			t.Errorf("🔴 submitted %d time(s) without --yes", s.submitCalls)
		}
	})
	t.Run("--max-cost below the estimate", func(t *testing.T) {
		s := &genSeams{}
		o := videoOpts(t, "Kling")
		o.assumeYes = true
		o.maxCost, o.maxCostSet = 11, true // okQuote prices 12
		if _, _, err := runImg(t, s, o); err == nil || !strings.Contains(err.Error(), "exceeds --max-cost 11") {
			t.Fatalf("err = %v, want the --max-cost refusal", err)
		}
		if s.submitCalls != 0 {
			t.Errorf("🔴 submitted %d time(s) above --max-cost", s.submitCalls)
		}
	})
}

// 🔴 The pre-spend screens must describe the job being bought: the workflow is
// named as sent (img2vid, with no "promotion" note — nothing is promoted), and
// the img2img caveat that the server may IGNORE the image is NOT printed,
// because it is false here: an img2vid graph REQUIRES its image.
func TestGenerateVideo_DryRunScreenNamesTheVideoJob(t *testing.T) {
	s := &genSeams{}
	o := videoOpts(t, "Veo3")
	o.dryRun = true
	out, errb, err := runImg(t, s, o)
	if err != nil {
		t.Fatalf("runGenerate: %v", err)
	}
	stdout, stderr := out.String(), errb.String()
	if !strings.Contains(stdout, "Workflow:         img2vid\n") {
		t.Errorf("the quote must name the workflow as sent:\n%s", stdout)
	}
	if strings.Contains(stdout, "txt2img") || strings.Contains(stdout, imagePromotionNote) {
		t.Errorf("the video quote names txt2img / the img2img promotion note:\n%s", stdout)
	}
	if strings.Contains(stderr, "IGNORES the images") {
		t.Errorf("the img2img caveat is false for image-to-video and must not print:\n%s", stderr)
	}
	if !strings.Contains(stderr, "  Duration:   the ecosystem's default (not sent)\n") {
		t.Errorf("the screen must say the length is the server's default when --duration is unset:\n%s", stderr)
	}
}

// --- the download half -------------------------------------------------------

// videoBlobServer serves fixed bytes for any path.
func videoBlobServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "mp4-bytes-"+filepath.Base(r.URL.Path))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// videoWorkflowPayload is a succeeded `videoGen` workflow in the orchestrator's
// own shape: the clip is the SINGULAR `output.video`, not any image container.
func videoWorkflowPayload(blobURL, blobID string) string {
	return `{"id":"wf_vid","status":"succeeded","steps":[{"$type":"videoGen","name":"0","status":"succeeded","metadata":{},
	  "output":{"video":{"id":"` + blobID + `","type":"video","available":true,"url":"` + blobURL + `","width":720,"height":1280,"duration":5},
	  "additionalVideos":null,"errors":[]}}]}`
}

// 🔴 The operator's calling contract, end to end against fakes: `--out-dir DIR
// --out-name 'clip-{n}{ext}' --yes --json` writes DIR/clip-1.mp4 and puts the
// workflow document (which carries the workflow id) on stdout.
//
// Three URL/id shapes, because the extension has three sources and each must
// land on .mp4: the URL path (what image outputs always used), the blob id
// (what the site names a download by), and the blob type's default (the site's
// `video -> mp4`). Before the change all three failed at the first step — the
// videoGen step decoded to zero outputs and the run reported a charged job with
// "no deliverable outputs".
func TestGenerateVideo_SavesTheClipAsMP4(t *testing.T) {
	//
	// The blob-id row deliberately carries .webm, NOT .mp4: with .mp4 it would
	// equal the type default, so deleting the id source would still produce the
	// expected name and the row would test nothing (measured: that mutant
	// SURVIVED until this row was made distinct).
	cases := []struct {
		name, path, id, want string
	}{
		{"extension on the URL path", "/v2/consumer/blobs/abc.mp4", "abc.mp4", "clip-1.mp4"},
		{"extension only on the blob id", "/v2/consumer/blobs/abc", "abc.webm", "clip-1.webm"},
		{"no extension anywhere: the video type's default", "/v2/consumer/blobs/abc", "abc", "clip-1.mp4"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withStdinTTY(t, false)
			srv := videoBlobServer(t)
			dir := t.TempDir()
			payload := videoWorkflowPayload(srv.URL+tc.path+"?sig=x", tc.id)

			clock := newFakeClock()
			calls := 0
			s := &genSeams{poll: clock.cfg(), downloadBlob: presignedFetcher(t, srv.URL, "")}
			s.getWorkflow = scriptedWorkflows(&calls, payload)

			o := videoOpts(t, "Kling")
			o.noWait = false
			o.assumeYes = true
			o.jsonOut = true
			o.outDir = dir
			o.outName = "clip-{n}{ext}"
			o.timeout = 0
			c, out, errb := genCmd("")
			if err := runGenerate(c, s.deps(t), o); err != nil {
				t.Fatalf("generate: %v\nstderr:\n%s", err, errb.String())
			}
			entries, _ := filepath.Glob(filepath.Join(dir, "*"))
			if len(entries) != 1 || filepath.Base(entries[0]) != tc.want {
				t.Fatalf("files written = %v, want exactly [%s]", entries, tc.want)
			}
			body, err := os.ReadFile(entries[0])
			if err != nil || !strings.HasPrefix(string(body), "mp4-bytes-") {
				t.Errorf("%s = %q, %v — want the served bytes", tc.want, body, err)
			}
			var doc map[string]any
			if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
				t.Fatalf("--json stdout is not one JSON document: %v\n%s", err, out.String())
			}
			if doc["id"] != "wf_vid" {
				t.Errorf("stdout id = %v, want wf_vid", doc["id"])
			}
			if !strings.Contains(errb.String(), tc.want) {
				t.Errorf("stderr should name the saved file under --json:\n%s", errb.String())
			}
		})
	}
}
