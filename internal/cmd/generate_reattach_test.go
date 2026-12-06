package cmd

// The re-attach command printed after a lost submit. The --external-id dedupe
// is what makes re-running it free; should the dedupe miss, the re-run is a NEW
// submit, so the printed command must rebuild the SAME graph — ecosystem, and
// every music / video / image flag that was set — or it bills a different job.

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Exact strings: the contract a user pastes.
func TestReattachInvocation_CarriesEveryContentFlag(t *testing.T) {
	cases := []struct {
		name string
		mod  func(o *generateOpts)
		want string
	}{
		{"plain txt2img is unchanged",
			func(o *generateOpts) {},
			`"a cat wearing sunglasses"`},
		{"music, simple mode: the ecosystem and the length",
			func(o *generateOpts) {
				o.prompt, o.ecosystem = "rainy jazz", "Ace"
				o.duration, o.durationSet = 40, true
			},
			`"rainy jazz" --ecosystem "Ace" --duration 40`},
		{"music, custom instrumental: the length too",
			func(o *generateOpts) {
				o.prompt, o.ecosystem = "", "Ace"
				o.music, o.musicSet, o.instrumental = "light jazz", true, true
				o.duration, o.durationSet = 40, true
			},
			`--ecosystem "Ace" --duration 40 --music "light jazz" --instrumental`},
		{"music, custom with lyrics",
			func(o *generateOpts) {
				o.prompt, o.ecosystem = "", "Ace"
				o.music, o.musicSet, o.lyricsPath = "synth pop", true, "./my lyrics.txt"
			},
			`--ecosystem "Ace" --music "synth pop" --lyrics "./my lyrics.txt"`},
		{"image-to-video (#1008): ecosystem, the frame, length and ratio",
			func(o *generateOpts) {
				o.prompt, o.ecosystem = "she smiles", "Seedance"
				o.images = []string{"./still.png"}
				o.aspectRatio = "9:16"
				o.duration, o.durationSet = 5, true
			},
			`"she smiles" --aspect-ratio "9:16" --ecosystem "Seedance" --image "./still.png" --duration 5`},
		{"image edit with a model, LoRA, negative and quantity, paid in yellow",
			func(o *generateOpts) {
				o.ecosystem = "SDXL"
				o.images = []string{"https://example.com/a.jpg"}
				o.negativePrompt = "blurry"
				o.quantity, o.quantitySet = 2, true
				o.checkpoint, o.checkpointSet = 128713, true
				o.loras = []string{"250712:0.8"}
				o.buzzType = "yellow"
			},
			`"a cat wearing sunglasses" --negative-prompt "blurry" --quantity 2 --checkpoint 128713 --lora "250712:0.8" --ecosystem "SDXL" --image "https://example.com/a.jpg" --buzz-type yellow`},
		{"--input",
			func(o *generateOpts) { o.prompt, o.inputPath = "", "g.json" },
			`--input g.json`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := baseOpts()
			tc.mod(&o)
			if got := reattachInvocation(o); got != tc.want {
				t.Errorf("reattachInvocation =\n  %s\nwant\n  %s", got, tc.want)
			}
		})
	}
}

var reattachToken = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|\S+`)

// shellWords splits the printed command the way a shell would for the quoting
// reattachInvocation emits (Go %q double quotes, or bare words).
func shellWords(t *testing.T, s string) []string {
	t.Helper()
	var out []string
	for _, tok := range reattachToken.FindAllString(s, -1) {
		if strings.HasPrefix(tok, `"`) {
			u, err := strconv.Unquote(tok)
			if err != nil {
				t.Fatalf("unquote %s: %v", tok, err)
			}
			tok = u
		}
		out = append(out, tok)
	}
	return out
}

// 🔴 THE SEAM: drive the real lost-submit path, take the command it PRINTS,
// run it back through the real cobra command with --print-input, and require
// the graph it builds to equal the graph that was submitted. Cases with
// --image/--checkpoint are covered by the exact-string test above: they need
// an upload or a model lookup to print.
func TestReattachInvocation_RebuildsTheSameGraph(t *testing.T) {
	lyrics := filepath.Join(t.TempDir(), "lyrics.txt")
	if err := os.WriteFile(lyrics, []byte("[Verse]\nla la\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		mod  func(o *generateOpts)
	}{
		{"music simple", func(o *generateOpts) {
			o.prompt, o.ecosystem = "rainy jazz", "Ace"
			o.duration, o.durationSet = 40, true
		}},
		{"music custom instrumental", func(o *generateOpts) {
			o.prompt, o.ecosystem = "", "Ace"
			o.music, o.musicSet, o.instrumental = "light jazz", true, true
			o.duration, o.durationSet = 40, true
		}},
		{"music custom lyrics", func(o *generateOpts) {
			o.prompt, o.ecosystem = "", "Ace"
			o.music, o.musicSet, o.lyricsPath = "synth pop", true, lyrics
		}},
		{"txt2img with content flags", func(o *generateOpts) {
			o.ecosystem = "SDXL"
			o.negativePrompt = `say "no"`
			o.quantity, o.quantitySet = 2, true
			o.aspectRatio = "2:3"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withStdinTTY(t, false)
			s := &genSeams{submitErr: errors.New("connection reset by peer")}
			o := baseOpts()
			o.assumeYes = true
			tc.mod(&o)
			c, _, errb := genCmd("")
			if err := runGenerate(c, s.deps(t), o); err == nil {
				t.Fatal("a lost submit reported success")
			}
			var line string
			for _, l := range strings.Split(errb.String(), "\n") {
				if i := strings.Index(l, "civitai generate "); i >= 0 {
					line = l[i+len("civitai generate "):]
				}
			}
			cut := strings.LastIndex(line, " --external-id ")
			if cut < 0 {
				t.Fatalf("no re-attach command printed:\n%s", errb.String())
			}
			args := append([]string{"generate"}, shellWords(t, line[:cut])...)
			args = append(args, "--print-input")

			t.Setenv("CIVITAI_TOKEN", "")
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("HOME", t.TempDir())
			root := NewRootCmd()
			var out, rerr bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&rerr)
			root.SetArgs(args)
			if err := root.Execute(); err != nil {
				t.Fatalf("the printed command %q does not run: %v\n%s", args, err, rerr.String())
			}
			want, err := json.Marshal(s.lastGraph)
			if err != nil {
				t.Fatal(err)
			}
			var gotM, wantM map[string]any
			if err := json.Unmarshal(out.Bytes(), &gotM); err != nil {
				t.Fatalf("--print-input: %v\n%s", err, out.String())
			}
			_ = json.Unmarshal(want, &wantM)
			gotJ, _ := json.Marshal(gotM)
			wantJ, _ := json.Marshal(wantM)
			if !bytes.Equal(gotJ, wantJ) {
				t.Errorf("the re-attach command builds a DIFFERENT graph — a dedupe miss would bill it:\n  printed: %s\n  rebuilt: %s\n  sent:    %s", line[:cut], gotJ, wantJ)
			}
		})
	}
}
