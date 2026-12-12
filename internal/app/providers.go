package app

import (
	"context"
	"net/http"
	"strings"

	"github.com/obra/edition/internal/config"
	"github.com/obra/edition/internal/lunaroute"
	"github.com/obra/edition/internal/model"
)

// ollamaMaxConcurrent bounds in-flight requests per Ollama role so a local
// server on a small host is not flooded and hosted plans stay inside their
// concurrency limits.
const ollamaMaxConcurrent = 2

// AIClients holds the client for each AI role.
type AIClients struct {
	Embedder model.Embedder
	Decider  model.Decider
	LLM      model.TextGenerator
}

// NewAIClients builds one client per AI role from cfg, so each role can use
// its own provider, endpoint, and key. A nil httpClient uses the default
// client.
func NewAIClients(cfg config.Config, httpClient *http.Client) AIClients {
	embed, decider, llm := cfg.AIEndpoints()
	var embedder model.Embedder = newRoleClient(embed, httpClient)
	if embed.Provider == config.ProviderOllama {
		embedder = ollamaEmbedder{inner: embedder}
	}
	return AIClients{
		Embedder: embedder,
		Decider:  newRoleClient(decider, httpClient),
		LLM:      newRoleClient(llm, httpClient),
	}
}

func newRoleClient(endpoint config.AIEndpoint, httpClient *http.Client) *lunaroute.Client {
	client := lunaroute.NewClient(endpoint.BaseURL, endpoint.APIKey, httpClient)
	if endpoint.Provider == config.ProviderOllama {
		client.SetMaxConcurrent(ollamaMaxConcurrent)
		client.SetProviderLabel(config.ProviderOllama)
	}
	return client
}

// ollamaEmbedder strips the storage namespace from the model name before
// calling Ollama, so vectors are stored as "ollama/<model>" while the server
// sees "<model>".
type ollamaEmbedder struct {
	inner model.Embedder
}

func (e ollamaEmbedder) Embed(ctx context.Context, modelName string, texts []string) ([][]float32, error) {
	return e.inner.Embed(ctx, strings.TrimPrefix(modelName, config.OllamaEmbedPrefix), texts)
}
