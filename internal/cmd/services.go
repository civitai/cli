package cmd

import (
	"path/filepath"
	"strings"
	"sync"

	"github.com/civitai/cli/internal/appapi"
	"github.com/civitai/cli/internal/auth"
	"github.com/civitai/cli/internal/config"
	"github.com/civitai/cli/internal/registry"
	"github.com/civitai/cli/pkg/civitai"
)

// registryCacheName is the resolver's on-disk cache, a sibling of config.yaml.
const registryCacheName = "registry-cache.json"

// registryCachePath is where every resolver in this process caches the
// registry's snapshot; "" (no cache) when the config dir cannot be found.
func registryCachePath() string {
	if dir, err := config.Dir(); err == nil {
		return filepath.Join(dir, registryCacheName)
	}
	return ""
}

// newServiceResolver is the registry resolver the app catalog and app-submit
// clients share. It is ONE per process, so a registry that cannot be read costs
// one bounded wait per command, not one per request, and a FailOver holds for
// every client of the run. A seam: tests point it at a local registry.
var newServiceResolver = sync.OnceValue(func() *registry.Resolver {
	return registry.New(registryCachePath())
})

// servicesFor returns the service resolver for a client whose base is baseURL,
// or nil when baseURL is not the production default. The registry advertises
// PRODUCTION's endpoints: under a CIVITAI_BASE_URL pointing at a dev,
// self-hosted or civitai.red server, a resolved endpoint would silently send
// that command to civitai.com instead, so discovery is off and every route
// stays relative to the configured base, exactly as before.
func servicesFor(baseURL string) civitai.ServiceResolver {
	if strings.TrimRight(baseURL, "/") != config.DefaultBaseURL {
		return nil
	}
	r := newServiceResolver()
	if r == nil {
		return nil
	}
	return r
}

// newAppAPIClient is appapi.NewWithSource over cfg's base and credential, with
// the app-submit service resolved through the registry when the base is
// production's (servicesFor).
func newAppAPIClient(cfg *config.Config, submitPath string) *appapi.Client {
	c := appapi.NewWithSource(cfg.BaseURL(), auth.New(cfg), submitPath)
	c.Services = servicesFor(cfg.BaseURL())
	return c
}
