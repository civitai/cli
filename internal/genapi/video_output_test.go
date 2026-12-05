package genapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

// videoGenWorkflow is a `getWorkflow` reply for a succeeded image-to-video run,
// in the shape the orchestrator returns it: the step is `$type: videoGen` and
// its output is a SINGULAR `video` blob plus `additionalVideos` — NOT any of the
// image containers (images / blobs / blob). Shape sources:
// civitai/civitai -> orchestration-new.service.ts `normalizeStepOutput`
// (case 'videoGen') and @civitai/orchestration-client `VideoGenOutput`.
//
// The ids and URLs are pairwise distinct so an output read from the wrong slot,
// or in the wrong order, cannot match by coincidence. `draftCache` is present
// and must NOT surface as an output: it is a re-render cache, not a clip.
const videoGenWorkflow = `{
  "id": "wf_vid",
  "status": "succeeded",
  "steps": [{
    "$type": "videoGen",
    "name": "0",
    "status": "succeeded",
    "metadata": {},
    "output": {
      "video": {"id": "PRIMARY.mp4", "type": "video", "available": true,
                "url": "https://orchestration-new.civitai.com/v2/consumer/blobs/PRIMARY.mp4?sig=a",
                "width": 720, "height": 1280, "duration": 5},
      "additionalVideos": [
        {"id": "EXTRA.mp4", "type": "video", "available": true,
         "url": "https://orchestration-new.civitai.com/v2/consumer/blobs/EXTRA.mp4?sig=b"}
      ],
      "draftCache": {"id": "DRAFT", "type": "blob", "available": true,
                     "url": "https://orchestration-new.civitai.com/v2/consumer/blobs/DRAFT"},
      "errors": []
    }
  }]
}`

// 🔴 The regression this file exists for: a succeeded videoGen workflow must
// yield its clips as DELIVERABLE outputs, primary first. Before Video /
// AdditionalVideos existed on stepOutput this returned zero kept outputs, and
// the command told the user a paid, finished job "produced no deliverable
// outputs". Driven through the real GetWorkflow over HTTP, so the envelope
// unwrap and the decode are both in the path.
func TestGetWorkflow_VideoGenStepYieldsItsClips(t *testing.T) {
	c, _ := statusServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(trpcOK(videoGenWorkflow)))
	})
	wf, _, err := c.GetWorkflow(context.Background(), "wf_vid")
	if err != nil {
		t.Fatalf("GetWorkflow: %v", err)
	}
	kept, excluded := PartitionOutputs(wf)
	if len(excluded) != 0 {
		t.Errorf("excluded = %d, want 0: %+v", len(excluded), excluded)
	}
	if len(kept) != 2 {
		t.Fatalf("kept = %d outputs, want 2 (video + 1 additionalVideos) — a videoGen step's clips were dropped", len(kept))
	}
	wantIDs := []string{"PRIMARY.mp4", "EXTRA.mp4"}
	for i, want := range wantIDs {
		if kept[i].ID != want {
			t.Errorf("kept[%d].ID = %q, want %q (primary first, then additionalVideos, in wire order)", i, kept[i].ID, want)
		}
		if kept[i].Type != "video" {
			t.Errorf("kept[%d].Type = %q, want \"video\"", i, kept[i].Type)
		}
		if kept[i].Index != i {
			t.Errorf("kept[%d].Index = %d, want %d", i, kept[i].Index, i)
		}
	}
	for _, o := range kept {
		if o.ID == "DRAFT" {
			t.Error("draftCache surfaced as an output — it is a re-render cache, not a deliverable clip")
		}
	}
}

// A videoGen step that finished with ONLY a primary clip (the single-output
// engines, which is every ecosystem the CLI drives today) yields exactly that
// one, and a null additionalVideos is not an extra empty output.
func TestGetWorkflow_VideoGenSinglePrimary(t *testing.T) {
	c, _ := statusServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(trpcOK(`{"id":"wf_v1","status":"succeeded","steps":[{"$type":"videoGen","name":"0","status":"succeeded",
			"output":{"video":{"id":"ONLY.mp4","type":"video","available":true,"url":"https://orchestration.civitai.com/v2/consumer/blobs/ONLY.mp4"},"additionalVideos":null}}]}`)))
	})
	wf, _, err := c.GetWorkflow(context.Background(), "wf_v1")
	if err != nil {
		t.Fatalf("GetWorkflow: %v", err)
	}
	kept, _ := PartitionOutputs(wf)
	if len(kept) != 1 || kept[0].ID != "ONLY.mp4" {
		t.Fatalf("kept = %+v, want exactly ONLY.mp4", kept)
	}
}

// The video containers must not displace an image step's own: an image step
// is unaffected (same outputs as before), so the new case is reached only when
// none of the image containers is populated.
//
// Decoded from JSON rather than built as a struct literal, so this file
// compiles against the pre-change stepOutput too (that is how its siblings were
// shown red there).
func TestStepBlobs_ImageContainersStillWin(t *testing.T) {
	var s Step
	if err := json.Unmarshal([]byte(`{"output":{"images":[{"id":"I.png","available":true,"url":"https://x/I.png"}],
		"video":{"id":"V.mp4","type":"video","available":true,"url":"https://x/V.mp4"}}}`), &s); err != nil {
		t.Fatal(err)
	}
	got := s.blobs()
	if len(got) != 1 || got[0].ID != "I.png" {
		t.Fatalf("blobs() = %+v, want the images container", got)
	}
}

// 🔴 A videoGen step's reason is `output.message`, not `output.errors`
// (measured: Seedance's "… may contain real person", refused by the provider).
// FailureReasons must carry it, and in wire order after any `errors` entries,
// deduped by the same rule. Decoded from JSON so this compiles against d598de2,
// where it was shown red.
func TestWorkflowFailureReasons_ReadsTheVideoStepMessage(t *testing.T) {
	var wf Workflow
	if err := json.Unmarshal([]byte(`{"id":"wf","status":"failed","steps":[
	  {"$type":"videoGen","status":"failed","output":{"externalTOSViolation":true,"message":"may contain real person"}},
	  {"$type":"imageGen","status":"failed","output":{"errors":["E1","may contain real person"],"message":"  "}}]}`), &wf); err != nil {
		t.Fatal(err)
	}
	got := wf.FailureReasons()
	if len(got) != 2 || got[0] != "may contain real person" || got[1] != "E1" {
		t.Fatalf("FailureReasons() = %q, want [\"may contain real person\" \"E1\"] (message read, blank message dropped, exact repeat deduped)", got)
	}
	var st Step
	if err := json.Unmarshal([]byte(`{"output":{"errors":["A"],"message":"B"}}`), &st); err != nil {
		t.Fatal(err)
	}
	if r := st.failureReasons(); len(r) != 2 || r[0] != "A" || r[1] != "B" {
		t.Errorf("Step.failureReasons() = %q, want [A B] — errors first, then message", r)
	}
}
