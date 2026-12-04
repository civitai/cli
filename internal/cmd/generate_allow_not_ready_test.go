package cmd

import (
	"strings"
	"testing"
)

// --allow-not-ready: a ready:false estimate is SUBMITTED (once) instead of
// refused, and the user is told so on stderr before the submit. The default
// refusal is TestGenerate_NotReadyRefuses; this is the opt-in direction.
//
// Why the flag exists: every gpt-image-2.5 edit estimate (OpenAI + --image)
// was measured reporting ready:false while the same job runs from the site's
// generator, which never gates on the flag (ResourceAlerts.tsx shows a
// "Potentially slow generation" notice and leaves Generate enabled).
func TestGenerate_AllowNotReadySubmits(t *testing.T) {
	var s genSeams
	s.whatIf = notReadyQuoteSeam()
	o := baseOpts()
	o.assumeYes = true
	o.allowNotReady = true
	c, _, errb := genCmd("")
	if err := runGenerate(c, s.deps(t), o); err != nil {
		t.Fatalf("ready:false with --allow-not-ready: want a submit, got %v", err)
	}
	if s.submitCalls != 1 {
		t.Errorf("ready:false with --allow-not-ready: submit called %d times, want 1", s.submitCalls)
	}
	if !strings.Contains(errb.String(), allowNotReadyWarning) {
		t.Errorf("the submit must say it is proceeding past ready:false:\n%s", errb.String())
	}
}

// The flag changes nothing for a ready:true estimate: no warning, one submit.
// Guards the warning against firing on every run once the flag is in a script.
func TestGenerate_AllowNotReadySilentWhenReady(t *testing.T) {
	var s genSeams
	o := baseOpts()
	o.assumeYes = true
	o.allowNotReady = true
	c, _, errb := genCmd("")
	if err := runGenerate(c, s.deps(t), o); err != nil {
		t.Fatalf("ready:true with --allow-not-ready: %v", err)
	}
	if s.submitCalls != 1 {
		t.Errorf("submit called %d times, want 1", s.submitCalls)
	}
	if strings.Contains(errb.String(), "ready: false") {
		t.Errorf("a ready:true estimate must not print the not-ready warning:\n%s", errb.String())
	}
}

// --dry-run must not say "this CLI refuses to submit" when the flag means a
// real run would submit. It still reports the server's false and spends nothing.
func TestDryRun_AllowNotReadyStatesItWouldSubmit(t *testing.T) {
	withStdinTTY(t, false)
	var s genSeams
	s.whatIf = notReadyQuoteSeam()
	o := baseOpts()
	o.dryRun = true
	o.allowNotReady = true
	c, out, errb := genCmd("")
	if err := runGenerate(c, s.deps(t), o); err != nil {
		t.Fatalf("--dry-run --allow-not-ready: %v", err)
	}
	if s.submitCalls != 0 {
		t.Errorf("--dry-run submitted %d times, want 0", s.submitCalls)
	}
	if !strings.Contains(collapseWS(out.String()), "Resources ready: false") {
		t.Errorf("the readiness line must still report the server's false:\n%s", out.String())
	}
	if !strings.Contains(errb.String(), allowNotReadyWarning) {
		t.Errorf("--dry-run with the flag must print the proceed warning:\n%s", errb.String())
	}
	if strings.Contains(errb.String(), "refuses to submit in that state") {
		t.Errorf("--dry-run with the flag must not claim a refusal a real run would not make:\n%s", errb.String())
	}
}

// The flag is registered on the real command, off by default, so the refusal
// stays the default for every existing caller.
func TestGenerate_AllowNotReadyFlagRegisteredOffByDefault(t *testing.T) {
	f := newGenerateCmd().Flags().Lookup("allow-not-ready")
	if f == nil {
		t.Fatal("generate has no --allow-not-ready flag")
	}
	if f.DefValue != "false" {
		t.Errorf("--allow-not-ready default = %q, want false (the refusal is the default)", f.DefValue)
	}
}
