package lunaroute

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// These fixtures pin the provider contracts Edition relies on beyond
// LunaRoute: Ollama's error bodies, its Responses output with a reasoning
// item, and strict System One probabilities.

func countingServer(t *testing.T, status int, header map[string]string, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func TestProviderErrorsAreClassifiedAndNotRetried(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		header  map[string]string
		body    string
		want    string
		mustNot string
	}{
		{
			name:    "quota exhausted 429 is not retried and hides the account",
			status:  http.StatusTooManyRequests,
			body:    `{"error":"you (sample_account_123) have reached your weekly usage limit, upgrade for higher limits: https://ollama.com/upgrade"}`,
			want:    "usage limit reached (quota exhausted; not retried)",
			mustNot: "sample_account_123",
		},
		{
			name:   "long Retry-After fails fast",
			status: http.StatusTooManyRequests,
			header: map[string]string{"Retry-After": "3600"},
			body:   `{"error":"rate limited"}`,
			want:   "Retry-After 1h0m0s exceeds 1m0s; not retried",
		},
		{
			name:   "401 is access denied",
			status: http.StatusUnauthorized,
			body:   `{"error":"Unauthorized"}`,
			want:   "HTTP 401: access denied, check the API key and plan",
		},
		{
			name:   "403 is access denied",
			status: http.StatusForbidden,
			body:   `{"error":"forbidden"}`,
			want:   "HTTP 403: access denied",
		},
		{
			name:   "402 is a plan or payment failure",
			status: http.StatusPaymentRequired,
			body:   `{"error":"this model requires a subscription"}`,
			want:   "HTTP 402: plan or payment required",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, requests := countingServer(t, tc.status, tc.header, tc.body)
			client := NewClient(srv.URL+"/v1", "test-key", srv.Client())
			_, err := client.Decide(context.Background(), "clef", "state", map[string]string{"q": "prompt"})
			if err == nil {
				t.Fatal("Decide succeeded, want error")
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("requests = %d, want 1", got)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
			if tc.mustNot != "" && strings.Contains(err.Error(), tc.mustNot) {
				t.Fatalf("error %q leaks %q", err, tc.mustNot)
			}
		})
	}
}

func TestTransient429WithoutRetryAfterStillRetries(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"too many concurrent requests"}`)
			return
		}
		writeJSON(w, `{"answers":{"q":{"type":"noul","noul":0.25}}}`)
	}))
	defer srv.Close()

	client := NewClient(srv.URL+"/v1", "test-key", srv.Client())
	got, err := client.Decide(context.Background(), "clef", "state", map[string]string{"q": "prompt"})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if requests.Load() != 2 || got["q"] != 0.25 {
		t.Fatalf("requests = %d, scores = %v; want 2 requests and q=0.25", requests.Load(), got)
	}
}

func TestSystemOneRejectsMissingAndOutOfRangeProbabilities(t *testing.T) {
	for name, body := range map[string]string{
		"above one":     `{"answers":{"q":{"type":"noul","noul":1.5}}}`,
		"below zero":    `{"answers":{"q":{"type":"noul","noul":-0.1}}}`,
		"null":          `{"answers":{"q":{"type":"noul","noul":null}}}`,
		"wrong type":    `{"answers":{"q":{"type":"noul","noul":"high"}}}`,
		"missing key":   `{"answers":{"other":{"type":"noul","noul":0.4}}}`,
		"no answers":    `{"model":"clef"}`,
		"not json":      `<html>bad gateway</html>`,
		"choice answer": `{"answers":{"q":{"type":"choice","choice":"a"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := newJSONServer(t, nil, body)
			defer srv.Close()
			client := NewClient(srv.URL+"/v1", "test-key", srv.Client())
			if got, err := client.Decide(context.Background(), "clef", "state", map[string]string{"q": "prompt"}); err == nil {
				t.Fatalf("Decide = %v, want error", got)
			}
		})
	}
}

func TestSystemOneAcceptsBoundaryProbabilities(t *testing.T) {
	srv := newJSONServer(t, nil, `{"model":"clef","answers":{"a":{"type":"noul","noul":0},"b":{"type":"noul","noul":1}},"usage":{"input_tokens":199,"output_tokens":0}}`)
	defer srv.Close()
	client := NewClient(srv.URL+"/v1", "test-key", srv.Client())
	got, err := client.Decide(context.Background(), "clef", "state", map[string]string{"a": "x", "b": "y"})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if got["a"] != 0 || got["b"] != 1 {
		t.Fatalf("scores = %v, want a=0 b=1", got)
	}
}

func TestResponsesSkipsOllamaReasoningItems(t *testing.T) {
	srv := newJSONServer(t, nil, `{"output":[{"type":"reasoning","summary":[]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{\"topic\": \"e-bike safety\"}"}]}],"usage":{"input_tokens":43,"output_tokens":140}}`)
	defer srv.Close()
	client := NewClient(srv.URL+"/v1", "test-key", srv.Client())
	var out struct {
		Topic string `json:"topic"`
	}
	if err := client.GenerateJSON(context.Background(), "glm-5.3-flash", "Reply with JSON only.", "input", &out); err != nil {
		t.Fatalf("GenerateJSON: %v", err)
	}
	if out.Topic != "e-bike safety" {
		t.Fatalf("topic = %q, want %q", out.Topic, "e-bike safety")
	}
}

func TestResponsesRejectsReasoningOnlyOutput(t *testing.T) {
	srv := newJSONServer(t, nil, `{"output":[{"type":"reasoning","summary":[]}]}`)
	defer srv.Close()
	client := NewClient(srv.URL+"/v1", "test-key", srv.Client())
	var out map[string]any
	if err := client.GenerateJSON(context.Background(), "glm-5.3-flash", "i", "x", &out); err == nil {
		t.Fatalf("GenerateJSON = %v, want error for output without a message", out)
	}
}

func TestSetMaxConcurrent(t *testing.T) {
	client := NewClient("http://example.invalid/v1", "", nil)
	client.SetMaxConcurrent(2)
	if got := cap(client.sem); got != 2 {
		t.Fatalf("cap(sem) = %d, want 2", got)
	}
	client.SetMaxConcurrent(0)
	if got := cap(client.sem); got != 1 {
		t.Fatalf("cap(sem) after 0 = %d, want 1", got)
	}
}
