package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/obra/edition/internal/config"
	"github.com/obra/edition/internal/db"
)

// roleServer is a fake provider that records which paths, keys, and models
// reached it.
type roleServer struct {
	*httptest.Server
	mu    sync.Mutex
	calls []roleCall
}

type roleCall struct {
	Path  string
	Auth  string
	Model string
}

func newRoleServer(t *testing.T) *roleServer {
	t.Helper()
	rs := &roleServer{}
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		rs.mu.Lock()
		rs.calls = append(rs.calls, roleCall{Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Model: req.Model})
		rs.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/embeddings":
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[0.1,0.2]}]}`)
		case "/v1/systemone":
			_, _ = io.WriteString(w, `{"answers":{"q":{"type":"noul","noul":0.9}}}`)
		case "/v1/responses":
			_, _ = io.WriteString(w, `{"output":[{"type":"reasoning"},{"type":"message","content":[{"type":"output_text","text":"{\"ok\":true}"}]}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(rs.Server.Close)
	return rs
}

func (rs *roleServer) snapshot() []roleCall {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]roleCall(nil), rs.calls...)
}

func exerciseAIClients(t *testing.T, clients AIClients, embedModel, deciderModel, llmModel string) {
	t.Helper()
	ctx := context.Background()
	if _, err := clients.Embedder.Embed(ctx, embedModel, []string{"headline"}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if _, err := clients.Decider.Decide(ctx, deciderModel, "state", map[string]string{"q": "same event?"}); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	var out struct {
		OK bool `json:"ok"`
	}
	if err := clients.LLM.GenerateJSON(ctx, llmModel, "instructions", "input", &out); err != nil || !out.OK {
		t.Fatalf("GenerateJSON = %v, %+v", err, out)
	}
}

func TestNewAIClientsRoutesEachRoleToItsOwnProvider(t *testing.T) {
	embedSrv, deciderSrv, llmSrv := newRoleServer(t), newRoleServer(t), newRoleServer(t)
	cfg := config.Config{
		LunaRouteBaseURL: "http://127.0.0.1:1/v1",
		LunaRouteAPIKey:  "luna-key",
		EmbedEndpoint:    config.AIEndpoint{Provider: config.ProviderOllama, BaseURL: embedSrv.URL + "/v1"},
		DeciderEndpoint:  config.AIEndpoint{Provider: config.ProviderOllama, BaseURL: deciderSrv.URL + "/v1", APIKey: "cloud-key"},
		LLMEndpoint:      config.AIEndpoint{Provider: config.ProviderLunaRoute, BaseURL: llmSrv.URL + "/v1", APIKey: "luna-key"},
	}

	exerciseAIClients(t, NewAIClients(cfg, nil), "ollama/embeddinggemma-2:270m", "clef", "deepseek-4.1-flash-background")

	checks := []struct {
		name string
		srv  *roleServer
		want roleCall
	}{
		{"embed", embedSrv, roleCall{Path: "/v1/embeddings", Auth: "", Model: "embeddinggemma-2:270m"}},
		{"decider", deciderSrv, roleCall{Path: "/v1/systemone", Auth: "Bearer cloud-key", Model: "clef"}},
		{"llm", llmSrv, roleCall{Path: "/v1/responses", Auth: "Bearer luna-key", Model: "deepseek-4.1-flash-background"}},
	}
	for _, c := range checks {
		calls := c.srv.snapshot()
		if len(calls) != 1 || calls[0] != c.want {
			t.Errorf("%s server calls = %+v, want exactly [%+v]", c.name, calls, c.want)
		}
	}
}

func TestNewAIClientsLegacyConfigUsesOneLunaRouteEndpoint(t *testing.T) {
	srv := newRoleServer(t)
	cfg := config.Config{LunaRouteBaseURL: srv.URL + "/v1", LunaRouteAPIKey: "luna-key"}

	exerciseAIClients(t, NewAIClients(cfg, nil), "emb-qwen3", "pplx-decider-v1.3", "deepseek-4.1-flash-background")

	calls := srv.snapshot()
	if len(calls) != 3 {
		t.Fatalf("calls = %+v, want 3", calls)
	}
	for _, call := range calls {
		if call.Auth != "Bearer luna-key" {
			t.Errorf("call %+v did not use the LunaRoute key", call)
		}
	}
	if calls[0].Model != "emb-qwen3" {
		t.Errorf("embed model = %q, want the legacy name unchanged", calls[0].Model)
	}
}

func TestOllamaRoleClientsAreLowConcurrency(t *testing.T) {
	var mu sync.Mutex
	inFlight, peak := 0, 0
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		<-release
		mu.Lock()
		inFlight--
		mu.Unlock()
		_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1]}]}`)
	}))
	defer srv.Close()

	client := newRoleClient(config.AIEndpoint{Provider: config.ProviderOllama, BaseURL: srv.URL + "/v1"}, srv.Client())
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = client.Embed(context.Background(), "m", []string{"x"})
		}()
	}
	// Give every goroutine time to reach the server if the bound were absent.
	time.Sleep(200 * time.Millisecond)
	close(release)
	wg.Wait()
	if peak != ollamaMaxConcurrent {
		t.Fatalf("peak in-flight = %d, want %d", peak, ollamaMaxConcurrent)
	}
}

func TestNewStaysFeedOnlyUntilEveryRoleIsReady(t *testing.T) {
	d := db.NewTestDB(t)
	cfg := config.Config{
		Timezone:      "UTC",
		EmbedModel:    "ollama/embeddinggemma-2:270m",
		EmbedEndpoint: config.AIEndpoint{Provider: config.ProviderOllama, BaseURL: "http://127.0.0.1:1/v1"},
		AuthDisabled:  true,
	}
	application, err := New(context.Background(), cfg, WithDB(d))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if application.aiReady {
		t.Fatal("aiReady = true with no provider for decisions and generation")
	}

	cfg.LunaRouteAPIKey = "luna-key"
	application, err = New(context.Background(), cfg, WithDB(d))
	if err != nil {
		t.Fatalf("New with key: %v", err)
	}
	if !application.aiReady {
		t.Fatal("aiReady = false with Ollama embeddings and LunaRoute decisions and generation")
	}
}
