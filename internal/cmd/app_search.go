package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/civitai/cli/internal/config"
	"github.com/civitai/cli/internal/registry"
	"github.com/spf13/cobra"
)

// appSearchURN is the app-search service as the registry advertises it.
const appSearchURN = "urn:apps.civitai.com:service/app-search@1"

// appSearchFallbackURL is the endpoint used whenever registry discovery does
// not produce a valid one (disabled, unreachable, timed out, malformed, missing,
// or an endpoint off the civitai.com https allowlist).
const appSearchFallbackURL = "https://apps.civitai.com/search"

// appSearchLimitMax is the service's documented page-size cap (1 to 50).
const appSearchLimitMax = 50

// appSearchMaxBody caps what is read from the search service.
const appSearchMaxBody = 4 << 20

// appSearchTimeout bounds the search request itself (discovery has its own).
const appSearchTimeout = 30 * time.Second

// appSearchKinds are the values the service documents for `kind`.
var appSearchKinds = []string{appKindOnsite, appKindOffsite}

// registryCacheName is the resolver's on-disk cache, a sibling of config.yaml.
const registryCacheName = "registry-cache.json"

// newAppSearchResolver and appSearchTransport are seams: tests point them at
// local servers. Production uses the config dir for the cache and the default
// transport. The search client is always registry.NewHTTPClient, so its
// redirect policy (same host, no https->http) holds under test too.
var (
	newAppSearchResolver = func() *registry.Resolver {
		cachePath := ""
		if dir, err := config.Dir(); err == nil {
			cachePath = filepath.Join(dir, registryCacheName)
		}
		return registry.New(cachePath)
	}
	appSearchTransport http.RoundTripper
)

type appSearchHit struct {
	URN      string `json:"urn"`
	Slug     string `json:"slug"`
	Name     string `json:"name"`
	Tagline  string `json:"tagline"`
	Kind     string `json:"kind"`
	Category string `json:"category"`
	Rating   string `json:"rating"`
	IconURL  string `json:"iconUrl"`
	Creator  string `json:"creator"`
}

type appSearchResponse struct {
	Results []appSearchHit `json:"results"`
}

// newAppSearchCmd is `civitai app search [query...]` — free-text app search
// through the apps platform's app-search service, whose endpoint is read from
// the public registry.
func newAppSearchCmd() *cobra.Command {
	var kind, category string
	var limit int
	var verbose bool

	cmd := &cobra.Command{
		Use:   "search [query...]",
		Short: "Search published Apps by name, slug, tagline or creator",
		Long: `Search published Civitai Apps by name, slug, tagline or creator. Every word
of the query must be the start of a word of one of those fields; with no query,
every app is listed by name. SFW apps only. No login is needed and no credential
is sent.

The search service's endpoint is DISCOVERED from the public Civitai registry
(registry.civitai.com, service ` + appSearchURN + `) and cached
for 24h. Discovery is bounded (3s) and never fails the command: on any failure,
or when the advertised endpoint is not an https civitai.com URL, it uses
` + appSearchFallbackURL + `. If the discovered endpoint gives no HTTP answer or
a 5xx, the search is retried once there. --verbose prints which endpoint was
used and why.

Environment: CIVITAI_REGISTRY_URL points discovery at another registry;
CIVITAI_NO_REGISTRY=1 turns discovery off.`,
		Example: `  civitai app search panorama
  civitai app search gen --kind onsite --limit 5
  civitai app search --category generation --json
  civitai app search zacx --verbose`,
		Args: cobra.ArbitraryArgs,
		PreRunE: func(c *cobra.Command, args []string) error {
			if f := c.Flags().Lookup("limit"); f != nil && f.Changed && limit < 1 {
				return asUsageError(fmt.Errorf(
					"--limit must be a positive integer (got %d); omit --limit to use the server default", limit))
			}
			return validateEnumFlag("kind", kind, appSearchKinds)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkLimit(limit, appSearchLimitMax); err != nil {
				return err
			}
			jsonOut, _ := cmd.Flags().GetBool("json")
			ctx := context.Background()

			resolver := newAppSearchResolver()
			res := resolver.Endpoint(ctx, registry.ServiceSchema, appSearchURN, appSearchFallbackURL)
			if verbose {
				line := fmt.Sprintf("app-search endpoint: %s (source: %s", safeTermSingle(res.URL), res.Source)
				if res.Reason != "" {
					line += "; " + safeTermSingle(res.Reason)
				}
				fmt.Fprintln(cmd.ErrOrStderr(), line+")")
			}

			search := func(endpoint string) ([]byte, error) {
				u, err := url.Parse(endpoint)
				if err != nil {
					return nil, fmt.Errorf("app search endpoint %q: %v", endpoint, err)
				}
				q := u.Query()
				addIfSet(q, "q", strings.TrimSpace(strings.Join(args, " ")))
				addIfSet(q, "kind", kind)
				addIfSet(q, "category", category)
				addIfPositive(q, "limit", limit)
				u.RawQuery = q.Encode()
				sctx, cancel := context.WithTimeout(ctx, appSearchTimeout)
				defer cancel()
				return appSearchGet(sctx, u.String())
			}

			raw, err := search(res.URL)
			// A discovered (or cached) endpoint that is down — no HTTP answer,
			// or a 5xx — is not trusted again: its cache entry is dropped and
			// the request is retried ONCE at the fallback. A 4xx is the
			// service's real answer and is returned as is.
			if err != nil && res.URL != appSearchFallbackURL && appSearchEndpointDown(err) {
				resolver.Forget(appSearchURN)
				if verbose {
					fmt.Fprintf(cmd.ErrOrStderr(), "app-search endpoint %s failed (%s); retrying at %s\n",
						safeTermSingle(res.URL), safeTermSingle(err.Error()), appSearchFallbackURL)
				}
				raw, err = search(appSearchFallbackURL)
			}
			if err != nil {
				return err
			}
			if jsonOut {
				return emitJSON(cmd, raw)
			}
			var parsed appSearchResponse
			if err := json.Unmarshal(raw, &parsed); err != nil {
				return fmt.Errorf("app search: unexpected response: %v", err)
			}
			printAppSearch(cmd, parsed.Results)
			return nil
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "", "only apps of this kind ("+strings.Join(appSearchKinds, ", ")+"); both unless given")
	cmd.Flags().StringVar(&category, "category", "", "only apps of this marketplace category ("+appCategoriesHint+")")
	cmd.Flags().IntVar(&limit, "limit", 0, fmt.Sprintf("results at most (1-%d); 20 unless given", appSearchLimitMax))
	cmd.Flags().BoolVar(&verbose, "verbose", false, "print the endpoint used, and whether it came from the registry, the cache or the fallback, to stderr")
	cmd.Flags().Bool("json", false, "print the raw service JSON response (for scripting)")
	return cmd
}

// appSearchStatusError is a non-200 answer from the search service.
type appSearchStatusError struct{ status int }

func (e *appSearchStatusError) Error() string { return fmt.Sprintf("app search: HTTP %d", e.status) }

// appSearchTransportError is a search request that got no HTTP answer
// (connection, TLS, timeout, refused redirect).
type appSearchTransportError struct{ err error }

func (e *appSearchTransportError) Error() string { return fmt.Sprintf("app search: %v", e.err) }
func (e *appSearchTransportError) Unwrap() error { return e.err }

// appSearchEndpointDown reports whether err says the endpoint itself is
// failing (no HTTP answer, or a 5xx), as opposed to answering the request.
func appSearchEndpointDown(err error) bool {
	var te *appSearchTransportError
	if errors.As(err, &te) {
		return true
	}
	var se *appSearchStatusError
	return errors.As(err, &se) && se.status >= 500
}

// appSearchGet GETs the search URL without any credential: the service is
// anonymous, and the URL may have come from the registry.
func appSearchGet(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := registry.NewHTTPClient(appSearchTransport).Do(req)
	if err != nil {
		return nil, &appSearchTransportError{err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, appSearchMaxBody))
	if err != nil {
		return nil, &appSearchTransportError{err: fmt.Errorf("reading the response: %v", err)}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &appSearchStatusError{status: resp.StatusCode}
	}
	return body, nil
}

func printAppSearch(cmd *cobra.Command, hits []appSearchHit) {
	out := cmd.OutOrStdout()
	if len(hits) == 0 {
		fmt.Fprintln(out, "No apps match.")
		return
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSLUG\tKIND\tCATEGORY\tCREATOR")
	for i := range hits {
		h := &hits[i]
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
			safeTermSingle(h.Name),
			dashIfEmpty(safeTermSingle(h.Slug)),
			dashIfEmpty(safeTermSingle(h.Kind)),
			dashIfEmpty(safeTermSingle(h.Category)),
			dashIfEmpty(safeTermSingle(h.Creator)),
		)
	}
	_ = tw.Flush()
}
