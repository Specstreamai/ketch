package search

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/1broseidon/ketch/health"
	"github.com/1broseidon/ketch/httpx"
	config "github.com/1broseidon/ketch/internal/configbase"
)

// specstreamEndpoint is the SpecStream Search API. The key travels as a Bearer
// token, never a query param, so a logged URL or a transport error cannot leak it.
const specstreamEndpoint = "https://api.specstream.ai/v1/web-search"

// specstreamMaxNum caps one call. The API serves more, but each started block
// of ten results past the first is billed, so ketch asks for what it shows.
const specstreamMaxNum = 20

// SpecStream searches the live web through the SpecStream Search API. The
// ranked pages are data.sources; data.answer and data.rows are an answer view
// of the same search that ketch does not need.
type SpecStream struct {
	keys   keyPool
	client *http.Client
}

// NewSpecStream creates a new SpecStream search backend.
func NewSpecStream(apiKey string) *SpecStream {
	return newSpecStreamWithKeys([]string{apiKey})
}

func newSpecStreamWithKeys(keys []string) *SpecStream {
	return &SpecStream{keys: newKeyPool(keys), client: httpx.Default()}
}

type specstreamResponse struct {
	Data struct {
		Sources []specstreamSource `json:"sources"`
	} `json:"data"`
}

type specstreamSource struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

// Search queries SpecStream and returns up to limit results.
func (s *SpecStream) Search(ctx context.Context, query string, limit int) ([]Result, error) {
	if limit <= 0 {
		return []Result{}, nil
	}

	params := url.Values{"q": {query}, "num": {strconv.Itoa(min(limit, specstreamMaxNum))}}
	u := specstreamEndpoint + "?" + params.Encode()
	key := s.keys.pick()
	resp, err := s.request(ctx, u, key)
	if err != nil {
		return nil, err
	}
	if specstreamRetryable(resp.StatusCode) && s.keys.size() > 1 {
		closeSearchResponse(resp)
		key = s.keys.pickDifferent(key)
		resp, err = s.request(ctx, u, key)
		if err != nil {
			return nil, err
		}
	}
	defer resp.Body.Close()

	if err := specstreamStatusError(resp, s.keys.keyLabel(key)); err != nil {
		return nil, err
	}

	var sr specstreamResponse
	if err := json.NewDecoder(resp.Body).Decode(&sr); err != nil {
		return nil, fmt.Errorf("failed to decode specstream response: %w", err)
	}

	results := make([]Result, 0, min(limit, len(sr.Data.Sources)))
	for _, r := range sr.Data.Sources {
		if len(results) >= limit {
			break
		}
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		results = append(results, Result{
			Title:       r.Title,
			URL:         r.URL,
			Description: r.Snippet,
		})
	}

	return results, nil
}

func (s *SpecStream) request(ctx context.Context, endpoint, key string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("specstream request failed: %w", err)
	}
	return resp, nil
}

// specstreamRetryable reports whether another key might succeed. An empty
// balance (402) is per account, so another key can answer it too.
func specstreamRetryable(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusPaymentRequired || status == http.StatusTooManyRequests
}

// specstreamStatusError maps a response to an actionable error, or nil on
// success. SpecStream reports failures as {"error": {"code", "message"}}, so
// the message is quoted for statuses that have no friendlier mapping.
func specstreamStatusError(resp *http.Response, keyLabel string) error {
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("specstream: invalid API key (%s; set via: ketch config set specstream_api_key <key>)", keyLabel)
	case http.StatusPaymentRequired:
		return fmt.Errorf("specstream: balance empty, top up at https://specstream.ai/workspace (%s)", keyLabel)
	case http.StatusTooManyRequests:
		return fmt.Errorf("specstream: rate limited (%s)", keyLabel)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
		return fmt.Errorf("specstream returned status %d: %s", resp.StatusCode, e.Error.Message)
	}
	return fmt.Errorf("specstream returned status %d", resp.StatusCode)
}

// ProbeSpecStream checks the key without spending a search: a request with no
// query is refused before any search runs, with 400 for an accepted key and
// 401 for a rejected one.
func ProbeSpecStream(ctx context.Context, client *http.Client, endpoint, apiKey string) (health.Status, string) {
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return health.StatusNoKey, "API key not set (create one at https://specstream.ai/workspace then: ketch config set specstream_api_key <key>)"
	}
	resp, err := health.Get(ctx, client, endpoint, map[string]string{
		"Accept":        "application/json",
		"Authorization": "Bearer " + key,
	})
	if err != nil {
		return health.StatusUnreachable, health.ErrorDetail(err)
	}
	defer health.Drain(resp)

	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusOK:
		return health.StatusOK, ""
	case http.StatusUnauthorized, http.StatusForbidden:
		return health.StatusMisconfigured, "API key rejected (ketch config set specstream_api_key <key>)"
	case http.StatusPaymentRequired:
		return health.StatusOK, "reachable, key accepted (balance empty)"
	case http.StatusTooManyRequests:
		return health.StatusOK, "reachable, key accepted (rate limited)"
	default:
		return health.StatusUnreachable, fmt.Sprintf("returned status %d", resp.StatusCode)
	}
}

func specstreamProvider() Provider {
	keys := config.KeyPool("specstream_api_key", "specstream_api_keys")
	return Provider{
		// A search reads the live web and SpecStream's own index at once and
		// answers in about 2 to 4 seconds; the probe itself is answered before
		// any search runs, but keep room for a slow link.
		MinProbeTimeout: 10 * time.Second,
		Settings:        []config.Setting{keys},
		AutoRank:        65,
		ID:              "specstream",
		Setup:           "specstream: API key not set (create one at https://specstream.ai/workspace then: ketch config set specstream_api_key <key>)",
		Name:            "SpecStream",
		Usable:          func(c *config.Config) bool { return len(keys.Keys(c)) > 0 },
		New:             func(c *config.Config) (Searcher, error) { return newSpecStreamWithKeys(keys.Keys(c)), nil },
		Probe: func(ctx context.Context, client *http.Client, c *config.Config) (health.Status, string) {
			return health.ProbeKeyPool(keys.Keys(c), func(key string) (health.Status, string) {
				return ProbeSpecStream(ctx, client, specstreamEndpoint, key)
			})
		},
	}
}
