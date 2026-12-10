package lunaroute

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Errors name the provider that produced them. The default label is
// "lunaroute"; an Ollama role sets "ollama" so an operator reading a job error
// is not told the wrong provider.
func TestErrorsCarryProviderLabel(t *testing.T) {
	cases := []struct {
		name   string
		status int
		label  string
		want   string
	}{
		{name: "default API error", status: http.StatusNotFound, label: "", want: "lunaroute: POST "},
		{name: "ollama API error", status: http.StatusNotFound, label: "ollama", want: "ollama: POST "},
		{name: "ollama access denied", status: http.StatusForbidden, label: "ollama", want: "ollama: POST "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":"model not found"}`))
			}))
			defer srv.Close()

			client := NewClient(srv.URL+"/v1", "", nil)
			if tc.label != "" {
				client.SetProviderLabel(tc.label)
			}
			_, err := client.Embed(context.Background(), "m", []string{"x"})
			if err == nil {
				t.Fatal("Embed returned nil error for an HTTP error status")
			}
			if !strings.HasPrefix(err.Error(), tc.want) {
				t.Fatalf("error = %q, want prefix %q", err.Error(), tc.want)
			}
		})
	}
}
