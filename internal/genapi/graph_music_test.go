package genapi

import (
	"encoding/json"
	"testing"
)

// The ACE Audio nodes on the wire: present when set, ABSENT when not (item 14)
// — an absent `lyrics` is how an instrumental is sent.
func TestGraph_MusicNodesMarshalOnlyWhenSet(t *testing.T) {
	raw, err := json.Marshal(Graph{Workflow: "txt2music", Ecosystem: "Ace", AceAudioMode: "custom", MusicDescription: "jazz"})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["aceAudioMode"] != "custom" || m["musicDescription"] != "jazz" {
		t.Errorf("graph = %s, want aceAudioMode and musicDescription", raw)
	}
	for _, k := range []string{"lyrics", "duration", "prompt"} {
		if _, ok := m[k]; ok {
			t.Errorf("unset %q is on the wire: %s", k, raw)
		}
	}
}

// 🔴 The estimate must not carry the song's words, exactly as it does not
// carry the prompt: the server defaults both to "cost-estimation" on a whatIf
// (orchestration-new.service.ts:2287-2297, "the client excludes …
// musicDescription/lyrics for ACE audio"). The arm selector is NOT content and
// must survive, or the estimate prices the wrong arm. The caller's graph is
// untouched (the same Graph is submitted afterwards).
func TestWhatIfGraph_StripsMusicContentKeepsTheArm(t *testing.T) {
	in := Graph{Workflow: "txt2music", Ecosystem: "Ace", AceAudioMode: "custom",
		MusicDescription: "jazz", Lyrics: "la la", Duration: Ptr(40)}
	out := whatIfGraph(in)
	if out.MusicDescription != "" || out.Lyrics != "" {
		t.Errorf("whatIf graph carries content: description=%q lyrics=%q", out.MusicDescription, out.Lyrics)
	}
	if out.AceAudioMode != "custom" || out.Duration == nil || *out.Duration != 40 || out.Workflow != "txt2music" {
		t.Errorf("whatIf graph lost a pricing node: %+v", out)
	}
	if in.MusicDescription != "jazz" || in.Lyrics != "la la" {
		t.Errorf("whatIfGraph mutated the caller's graph: %+v", in)
	}
}
