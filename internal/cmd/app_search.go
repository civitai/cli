package cmd

import (
	"context"
	"encoding/json"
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

// newAppSearchResolver and appSearchHTTPClient are seams: tests point them at
// local servers. Production uses the config dir for the cache and the default
// HTTP client.
var (
	newAppSearchResolver = func() *registry.Resolver {
		cachePath := ""
		if dir, err := config.Dir(); err == nil {
			cachePath = filepath.Join(dir, registryCacheName)
		}
		return registry.New(cachePath)
	}
	appSearchHTTPClient = func() *http.Client { return http.DefaultClient }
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
` + appSearchFallbackURL + `. --verbose prints which endpoint was used and why.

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

			res := newAppSearchResolver().Endpoint(ctx, registry.ServiceSchema, appSearchURN, appSearchFallbackURL)
			if verbose {
				line := fmt.Sprintf("app-search endpoint: %s (source: %s", safeTermSingle(res.URL), res.Source)
				if res.Reason != "" {
					line += "; " + safeTermSingle(res.Reason)
				}
				fmt.Fprintln(cmd.ErrOrStderr(), line+")")
			}

			u, err := url.Parse(res.URL)
			if err != nil {
				return fmt.Errorf("app search endpoint %q: %v", res.URL, err)
			}
			q := u.Query()
			addIfSet(q, "q", strings.TrimSpace(strings.Join(args, " ")))
			addIfSet(q, "kind", kind)
			addIfSet(q, "category", category)
			addIfPositive(q, "limit", limit)
			u.RawQuery = q.Encode()

			sctx, cancel := context.WithTimeout(ctx, appSearchTimeout)
			defer cancel()
			raw, err := appSearchGet(sctx, u.String())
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

// appSearchGet GETs the search URL without any credential: the service is
// anonymous, and the URL may have come from the registry.
func appSearchGet(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := appSearchHTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("app search: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, appSearchMaxBody))
	if err != nil {
		return nil, fmt.Errorf("app search: reading the response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("app search: HTTP %d", resp.StatusCode)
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
