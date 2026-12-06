package cmd

// ACE custom mode: --music, --lyrics, --instrumental. These need the new
// generateOpts fields, so — unlike generate_music_test.go — they cannot be run
// against the pre-change code; their guards were mutation-tested instead (see
// the PR).

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const jazz = "light jazz, brushed drums, upright bass, mellow piano"

// customOpts is a valid custom-mode run: --music plus --instrumental, no prompt.
func customOpts() generateOpts {
	o := baseOpts()
	o.prompt = ""
	o.ecosystem = "Ace"
	o.music, o.musicSet = jazz, true
	o.instrumental = true
	return o
}

func writeLyrics(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "lyrics.txt")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// The instrumental graph: the custom arm, the description, the length — and NO
// `lyrics` and NO `prompt` key (the custom arm declares no prompt node).
func TestGenerateMusic_InstrumentalSendsNoLyrics(t *testing.T) {
	s := &genSeams{}
	o := customOpts()
	o.duration, o.durationSet = 40, true
	o.dryRun = true
	if _, _, err := runImg(t, s, o); err != nil {
		t.Fatalf("runGenerate: %v", err)
	}
	m := decodeGraph(t, s)
	want := map[string]any{
		"workflow":         "txt2music",
		"ecosystem":        "Ace",
		"aceAudioMode":     "custom",
		"musicDescription": jazz,
		"duration":         float64(40),
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %#v, want %#v", k, m[k], v)
		}
	}
	if len(m) != len(want) {
		t.Errorf("graph = %#v, want exactly the keys %v (no lyrics, no prompt)", m, want)
	}
}

// --lyrics sends the file's content verbatim (no trim: line breaks are the
// song's structure).
func TestGenerateMusic_LyricsFileIsSentVerbatim(t *testing.T) {
	const lyrics = "[Verse]\nRain on the window\n  coffee gone cold\n"
	s := &genSeams{}
	o := customOpts()
	o.instrumental = false
	o.lyricsPath = writeLyrics(t, lyrics)
	o.dryRun = true
	if _, _, err := runImg(t, s, o); err != nil {
		t.Fatalf("runGenerate: %v", err)
	}
	m := decodeGraph(t, s)
	if m["lyrics"] != lyrics {
		t.Errorf("lyrics = %#v, want the file's bytes %#v", m["lyrics"], lyrics)
	}
	if m["aceAudioMode"] != "custom" || m["musicDescription"] != jazz {
		t.Errorf("graph = %#v, want the custom arm with the description", m)
	}
}

// 🔴 Each row would be accepted by the server and billed as a DIFFERENT song
// (a dropped node, or no words where words were meant) — or is a local
// mistake. Every one must stop before any request.
func TestGenerateMusic_CustomModeRefusals(t *testing.T) {
	cases := []struct {
		name string
		mod  func(t *testing.T, o *generateOpts)
		want string
	}{
		{"--instrumental without --music (simple mode writes its own lyrics)",
			func(t *testing.T, o *generateOpts) { o.music, o.musicSet = "", false; o.prompt = "jazz" },
			"--instrumental needs --music"},
		{"--lyrics without --music",
			func(t *testing.T, o *generateOpts) {
				o.music, o.musicSet, o.instrumental = "", false, false
				o.prompt = "jazz"
				o.lyricsPath = writeLyrics(t, "la")
			},
			"--lyrics needs --music"},
		{"a prompt argument with --music (custom has no prompt node)",
			func(t *testing.T, o *generateOpts) { o.prompt = "jazz" },
			"a prompt argument cannot be combined with --music"},
		{"--music with neither --instrumental nor --lyrics",
			func(t *testing.T, o *generateOpts) { o.instrumental = false },
			"--music needs --instrumental (no vocals) or --lyrics <file>"},
		{"--instrumental and --lyrics together",
			func(t *testing.T, o *generateOpts) { o.lyricsPath = writeLyrics(t, "la") },
			"--instrumental and --lyrics contradict each other"},
		{"an empty lyrics file (would go out as an instrumental)",
			func(t *testing.T, o *generateOpts) { o.instrumental = false; o.lyricsPath = writeLyrics(t, " \n\t\n") },
			"is empty — an empty lyrics value is dropped by the server"},
		{"a missing lyrics file",
			func(t *testing.T, o *generateOpts) {
				o.instrumental = false
				o.lyricsPath = filepath.Join(t.TempDir(), "nope.txt")
			},
			"nope.txt"},
		{"an empty --music",
			func(t *testing.T, o *generateOpts) { o.music = "  " },
			"--music is empty"},
		{"--music on an image ecosystem",
			func(t *testing.T, o *generateOpts) { o.ecosystem = "Flux1" },
			"--music, --instrumental are music-only — pass --ecosystem Ace"},
		{"--music with no ecosystem",
			func(t *testing.T, o *generateOpts) { o.ecosystem = "" },
			"--music, --instrumental are music-only — pass --ecosystem Ace"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &genSeams{}
			o := customOpts()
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
			if s.whatIfCalls != 0 || s.submitCalls != 0 {
				t.Errorf("whatIf=%d submit=%d, want 0/0 — the refusal must precede every request", s.whatIfCalls, s.submitCalls)
			}
		})
	}
}

// POSITIVE CONTROL for the zeros above: the same customOpts, unmodified,
// prices and submits; so does the --lyrics variant.
func TestGenerateMusic_CustomPositiveControl(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(t *testing.T, o *generateOpts)
	}{
		{"instrumental", func(*testing.T, *generateOpts) {}},
		{"lyrics", func(t *testing.T, o *generateOpts) { o.instrumental = false; o.lyricsPath = writeLyrics(t, "la la") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &genSeams{}
			o := customOpts()
			o.assumeYes = true
			tc.mod(t, &o)
			if _, _, err := runImg(t, s, o); err != nil {
				t.Fatalf("positive control FAILED: %v", err)
			}
			if s.whatIfCalls != 1 || s.submitCalls != 1 {
				t.Fatalf("positive control FAILED: whatIf=%d submit=%d, want 1/1", s.whatIfCalls, s.submitCalls)
			}
		})
	}
}

// The screens: the approval names the description it is about to send, and
// the --dry-run quote labels the content it did NOT send.
func TestGenerateMusic_CustomScreens(t *testing.T) {
	t.Run("dry-run labels the description as not checked", func(t *testing.T) {
		s := &genSeams{}
		o := customOpts()
		o.dryRun = true
		out, errb, err := runImg(t, s, o)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "Music:            "+promptNotChecked+"\n") {
			t.Errorf("quote must label the description as not checked:\n%s", out.String())
		}
		if strings.Contains(out.String(), jazz) {
			t.Errorf("quote echoes a description the estimate never saw:\n%s", out.String())
		}
		if !strings.Contains(errb.String(), "  Mode:       custom, instrumental") {
			t.Errorf("mode line missing:\n%s", errb.String())
		}
	})
	t.Run("interactive approval echoes the description", func(t *testing.T) {
		withStdinTTY(t, true)
		s := &genSeams{}
		o := customOpts()
		c, _, errb := genCmd("n\n")
		err := runGenerate(c, s.deps(t), o)
		if err == nil || !strings.Contains(err.Error(), "generation cancelled") {
			t.Fatalf("err = %v, want the declined prompt", err)
		}
		if !strings.Contains(errb.String(), "  Music:      "+jazz+"\n") {
			t.Errorf("approval screen must show the description being bought:\n%s", errb.String())
		}
		if !strings.Contains(errb.String(), "About to generate with txt2music at") {
			t.Errorf("approval screen must name the workflow:\n%s", errb.String())
		}
		if s.submitCalls != 0 {
			t.Errorf("🔴 declined, but submitted %d time(s)", s.submitCalls)
		}
	})
}

// The re-attach hint for a custom-mode run must be a command that re-runs the
// SAME job, not `civitai generate ""`.
func TestGenerateMusic_ReattachInvocation(t *testing.T) {
	o := customOpts()
	if got, want := reattachInvocation(o), `--ecosystem "Ace" --music "`+jazz+`" --instrumental`; got != want {
		t.Errorf("reattachInvocation = %q, want %q", got, want)
	}
	o.instrumental, o.lyricsPath = false, "/tmp/l.txt"
	if got, want := reattachInvocation(o), `--ecosystem "Ace" --music "`+jazz+`" --lyrics "/tmp/l.txt"`; got != want {
		t.Errorf("reattachInvocation = %q, want %q", got, want)
	}
}

// 🔴 THE FLAG WIRING, through the real cobra command: --music must set musicSet
// (it selects the arm), and --print-input must print the custom graph with no
// credential. Every test above sets the fields directly, so without this one a
// broken Changed("music") would ship green.
func TestGenerateMusic_FlagsWireThroughCobra(t *testing.T) {
	t.Setenv("CIVITAI_TOKEN", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	root := NewRootCmd()
	var out, errb bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errb)
	root.SetArgs([]string{"generate", "--ecosystem", "Ace", "--music", jazz, "--instrumental", "--duration", "40", "--print-input"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute: %v\nstderr: %s", err, errb.String())
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatalf("--print-input is not JSON: %v\n%s", err, out.String())
	}
	if m["aceAudioMode"] != "custom" || m["musicDescription"] != jazz || m["duration"] != float64(40) || m["workflow"] != "txt2music" {
		t.Errorf("graph = %#v, want the custom instrumental graph", m)
	}
	if _, ok := m["lyrics"]; ok {
		t.Errorf("lyrics present on an --instrumental graph: %#v", m["lyrics"])
	}
}
