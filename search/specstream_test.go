package search

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/1broseidon/ketch/health"
)

func specstreamBackend(target string, keys ...string) *SpecStream {
	if len(keys) == 0 {
		keys = []string{"specstream-test"}
	}
	return &SpecStream{keys: deterministicPool(keys...), client: rewrittenClient(target)}
}

func TestSpecStreamHappyPath(t *testing.T) {
	t.Parallel()
	var got url.Values
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %q, want GET", r.Method)
		}
		if auth := r.Header.Get("Authorization"); auth != "Bearer specstream-test" {
			t.Errorf("Authorization = %q, want Bearer specstream-test", auth)
		}
		path = r.URL.Path
		got = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		// rows and answer are an answer view of the same search; only sources are read.
		_, _ = io.WriteString(w, `{"data":{"answer":null,"rows":[{"name":"Rob Pike","page":"https://example.com/people"}],"sources":[
			{"title":"Go 1.26 Release Notes","url":"https://go.dev/doc/go1.26","site":"go.dev","snippet":"The latest Go release, version 1.26","published":"2026-02-10"},
			{"title":"Go Blog","url":"https://go.dev/blog/","site":"go.dev","snippet":"The Go Blog"}
		]}}`)
	}))
	t.Cleanup(server.Close)

	results, err := specstreamBackend(server.URL).Search(context.Background(), "go 1.26 release notes", 5)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if path != "/v1/web-search" {
		t.Errorf("path = %q, want /v1/web-search", path)
	}
	if got.Get("q") != "go 1.26 release notes" || got.Get("num") != "5" {
		t.Errorf("query params = %v, want q=go 1.26 release notes and num=5", got)
	}
	if got.Has("api_key") || got.Has("key") {
		t.Error("request URL must not carry the API key; auth is header-only")
	}
	if len(results) != 2 {
		t.Fatalf("len = %d, want 2", len(results))
	}
	want := Result{Title: "Go 1.26 Release Notes", URL: "https://go.dev/doc/go1.26", Description: "The latest Go release, version 1.26"}
	if !reflect.DeepEqual(results[0], want) {
		t.Errorf("first result = %+v, want %+v", results[0], want)
	}
}

func TestSpecStreamHonorsLimit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		limit    int
		wantNum  string
		wantLen  int
		requests int
	}{
		{name: "below the cap", limit: 2, wantNum: "2", wantLen: 2, requests: 1},
		{name: "above the cap", limit: 50, wantNum: "20", wantLen: 3, requests: 1},
		{name: "zero", limit: 0, wantLen: 0},
		{name: "negative", limit: -1, wantLen: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var nums []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nums = append(nums, r.URL.Query().Get("num"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":{"sources":[
					{"title":"A","url":"https://a.example","snippet":"a"},
					{"title":"B","url":"https://b.example","snippet":"b"},
					{"title":"C","url":"https://c.example","snippet":"c"}
				]}}`)
			}))
			t.Cleanup(server.Close)

			results, err := specstreamBackend(server.URL).Search(context.Background(), "q", tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(results) != tc.wantLen {
				t.Fatalf("len = %d, want %d", len(results), tc.wantLen)
			}
			if len(nums) != tc.requests {
				t.Fatalf("requests = %d, want %d", len(nums), tc.requests)
			}
			if tc.requests == 1 && nums[0] != tc.wantNum {
				t.Errorf("num = %q, want %q", nums[0], tc.wantNum)
			}
		})
	}
}

func TestSpecStreamSkipsSourcesWithoutAURL(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"sources":[
			{"title":"No url","url":"  ","snippet":"skipped"},
			{"title":"Kept","url":"https://kept.example","snippet":"kept"}
		]}}`)
	}))
	t.Cleanup(server.Close)

	results, err := specstreamBackend(server.URL).Search(context.Background(), "q", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].URL != "https://kept.example" {
		t.Fatalf("results = %+v, want only the row with a URL", results)
	}
}

func TestSpecStreamStatusErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		status     int
		body       string
		wantErrSub string
	}{
		{name: "401", status: http.StatusUnauthorized, body: `{"error":{"code":"invalid_token","message":"key refused"}}`, wantErrSub: "specstream_api_key"},
		{name: "403", status: http.StatusForbidden, body: `{"error":{"code":"forbidden","message":"no"}}`, wantErrSub: "specstream_api_key"},
		{name: "402", status: http.StatusPaymentRequired, body: `{"error":{"code":"payment_required","message":"empty"}}`, wantErrSub: "balance empty"},
		{name: "429", status: http.StatusTooManyRequests, wantErrSub: "rate limited"},
		{name: "400 quotes the API message", status: http.StatusBadRequest, body: `{"error":{"code":"unsupported_query","message":"q: Field required"}}`, wantErrSub: "status 400: q: Field required"},
		{name: "500 without a JSON body", status: http.StatusInternalServerError, body: `boom`, wantErrSub: "status 500"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(server.Close)

			_, err := specstreamBackend(server.URL).Search(context.Background(), "q", 1)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("error %q should contain %q", err.Error(), tc.wantErrSub)
			}
			if strings.Contains(err.Error(), "specstream-test") {
				t.Fatalf("error leaked key: %s", err.Error())
			}
		})
	}
}

func TestSpecStreamMalformedJSON(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{not-json`)
	}))
	t.Cleanup(server.Close)

	_, err := specstreamBackend(server.URL).Search(context.Background(), "q", 1)
	if err == nil || !strings.Contains(err.Error(), "failed to decode specstream response") {
		t.Fatalf("error = %v, want decode failure", err)
	}
}

func TestSpecStreamRotatesKeyOnRetryableStatus(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			var got []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = append(got, r.Header.Get("Authorization"))
				if len(got) == 1 {
					w.WriteHeader(status)
					return
				}
				_, _ = io.WriteString(w, `{"data":{"sources":[]}}`)
			}))
			t.Cleanup(server.Close)

			backend := specstreamBackend(server.URL, "first-secret", "second-secret")
			if _, err := backend.Search(context.Background(), "q", 1); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, []string{"Bearer first-secret", "Bearer second-secret"}) {
				t.Fatalf("keys used = %v, want first then a different key", got)
			}
		})
	}
}

func TestSpecStreamSingleKeyDoesNotRetry(t *testing.T) {
	t.Parallel()
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)

	if _, err := specstreamBackend(server.URL).Search(context.Background(), "q", 1); err == nil {
		t.Fatal("expected a rate-limit error")
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}

func TestSpecStreamHonorsCancellation(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("cancelled request must not reach the server")
	}))
	t.Cleanup(server.Close)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := specstreamBackend(server.URL).Search(ctx, "q", 1); err == nil {
		t.Fatal("expected a cancellation error")
	}
}

func TestProbeSpecStream(t *testing.T) {
	t.Parallel()
	// A blank key must be reported without contacting the service at all.
	if status, detail := ProbeSpecStream(context.Background(), nil, specstreamEndpoint, "  "); status != health.StatusNoKey || !strings.Contains(detail, "specstream_api_key") {
		t.Fatalf("blank key probe = %v / %q", status, detail)
	}
	tests := []struct {
		name   string
		status int
		want   health.Status
	}{
		{name: "400 is an accepted key", status: http.StatusBadRequest, want: health.StatusOK},
		{name: "200", status: http.StatusOK, want: health.StatusOK},
		{name: "401", status: http.StatusUnauthorized, want: health.StatusMisconfigured},
		{name: "403", status: http.StatusForbidden, want: health.StatusMisconfigured},
		{name: "402", status: http.StatusPaymentRequired, want: health.StatusOK},
		{name: "429", status: http.StatusTooManyRequests, want: health.StatusOK},
		{name: "500", status: http.StatusInternalServerError, want: health.StatusUnreachable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer specstream-test" {
					t.Errorf("probe did not send the key header")
				}
				if r.URL.RawQuery != "" {
					t.Errorf("probe sent a query %q; it must not run a billed search", r.URL.RawQuery)
				}
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(server.Close)

			status, _ := ProbeSpecStream(context.Background(), server.Client(), server.URL, "specstream-test")
			if status != tc.want {
				t.Fatalf("status = %q, want %q", status, tc.want)
			}
		})
	}
}
