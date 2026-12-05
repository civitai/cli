package cmd

import (
	"testing"

	"github.com/civitai/cli/internal/config"
)

// TestServicesForOnlyOnTheProductionBase: registry discovery replaces a
// route's base, so it is on only for the production default. Any
// CIVITAI_BASE_URL elsewhere (dev, self-hosted, civitai.red) keeps every route
// on that base.
func TestServicesForOnlyOnTheProductionBase(t *testing.T) {
	for base, want := range map[string]bool{
		"https://civitai.com":        true,
		"https://civitai.com/":       true,
		"https://civitai.red":        false,
		"http://127.0.0.1:3000":      false,
		"https://civitai.com.evil.x": false,
		"https://dev.civitai.com":    false,
		"":                           false,
	} {
		if got := servicesFor(base) != nil; got != want {
			t.Errorf("servicesFor(%q) set = %v, want %v", base, got, want)
		}
	}
}

// TestClientsCarryServicesOnlyOnTheProductionBase: the catalog reader and the
// App Blocks client get the resolver on the default base and not under a
// CIVITAI_BASE_URL override — the seam the two helpers above are wired through.
func TestClientsCarryServicesOnlyOnTheProductionBase(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CIVITAI_TOKEN", "tok")
	for base, want := range map[string]bool{"": true, "http://127.0.0.1:3000": false, "https://civitai.red": false} {
		t.Setenv("CIVITAI_BASE_URL", base)
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		if base == "" && cfg.BaseURL() != "https://civitai.com" {
			t.Fatalf("CONTROL: default base is %q", cfg.BaseURL())
		}
		if got := newAppAPIClient(cfg, "").Services != nil; got != want {
			t.Errorf("base %q: appapi Services set = %v, want %v", base, got, want)
		}
		reader, err := newLoginGatedReader()
		if err != nil {
			t.Fatal(err)
		}
		if got := reader.Services != nil; got != want {
			t.Errorf("base %q: catalog Services set = %v, want %v", base, got, want)
		}
	}
}
