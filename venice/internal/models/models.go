package models

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const catalogURL = "https://api.venice.ai/api/v1/models"

type Provider struct{}

type catalogResponse struct {
	Data []catalogModel `json:"data"`
}

type catalogModel struct {
	ID               string `json:"id"`
	Object           string `json:"object"`
	Created          int64  `json:"created"`
	OwnedBy          string `json:"owned_by"`
	Type             string `json:"type"`
	DisplayName      string `json:"display_name"`
	Name             string `json:"name"`
	Description      string `json:"description"`
	ContextLength    int64  `json:"context_length"`
	InputTokenLimit  int64  `json:"input_token_limit"`
	OutputTokenLimit int64  `json:"output_token_limit"`
	ModelSpec        struct {
		Name                string         `json:"name"`
		Description         string         `json:"description"`
		MaxCompletionTokens int64          `json:"maxCompletionTokens"`
		Offline             bool           `json:"offline"`
		Capabilities        map[string]any `json:"capabilities"`
	} `json:"model_spec"`
}

func NewProvider() *Provider { return &Provider{} }

func (p *Provider) StaticModels(context.Context, pluginapi.StaticModelRequest) (pluginapi.ModelResponse, error) {
	return pluginapi.ModelResponse{Provider: "venice", Models: fallbackModels()}, nil
}

func (p *Provider) ModelsForAuth(ctx context.Context, req pluginapi.AuthModelRequest) (pluginapi.ModelResponse, error) {
	if req.HTTPClient == nil {
		return pluginapi.ModelResponse{Provider: "venice", Models: fallbackModels()}, nil
	}
	refreshWebIDs(ctx, req.HTTPClient, req.StorageJSON)
	models, err := fetchCatalog(ctx, req.HTTPClient)
	if err != nil || len(models) == 0 {
		return pluginapi.ModelResponse{Provider: "venice", Models: fallbackModels()}, nil
	}
	return pluginapi.ModelResponse{Provider: "venice", Models: models}, nil
}

func fetchCatalog(ctx context.Context, client pluginapi.HostHTTPClient) ([]pluginapi.ModelInfo, error) {
	resp, err := client.Do(ctx, pluginapi.HTTPRequest{
		Method: http.MethodGet,
		URL:    catalogURL,
		Headers: http.Header{
			"Accept":     []string{"application/json"},
			"User-Agent": []string{"Mozilla/5.0"},
		},
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil
	}
	var payload catalogResponse
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		var list []catalogModel
		if errList := json.Unmarshal(resp.Body, &list); errList != nil {
			return nil, err
		}
		payload.Data = list
	}
	out := make([]pluginapi.ModelInfo, 0, len(payload.Data))
	seen := make(map[string]bool)
	for _, model := range payload.Data {
		// E2EE models need client-side encryption, which the web chat executor does not do.
		if model.ModelSpec.Offline || model.ModelSpec.Capabilities["supportsE2EE"] == true {
			continue
		}
		// The web chat answers modelNotFound for models the web app does not offer.
		if _, offered := WebID(TextKind, model.ID); !offered {
			continue
		}
		info := modelInfo(model.ID, firstNonEmpty(model.DisplayName, model.Name, model.ModelSpec.Name, model.ID), firstPositive(model.ContextLength, model.InputTokenLimit, defaultContext(model.ID)))
		info.Created = model.Created
		info.Object = firstNonEmpty(model.Object, "model")
		info.OwnedBy = firstNonEmpty(model.OwnedBy, "venice")
		info.Description = firstNonEmpty(model.Description, model.ModelSpec.Description, info.Description)
		info.OutputTokenLimit = firstPositive(model.OutputTokenLimit, model.ModelSpec.MaxCompletionTokens, 65_536)
		info.MaxCompletionTokens = info.OutputTokenLimit
		// Clients compact by this window. Claude Code took the stated 1,000,000 of
		// a limited model, never compacted, and sent 215,000 tokens a turn to a
		// model that saw 40,000.
		if webID, _ := WebID(TextKind, model.ID); LimitedContext(webID) {
			info.ContextLength = limitedContextWindow
			info.InputTokenLimit = limitedContextWindow
		}
		addModel(&out, seen, info)
	}
	// Image models serve CLIProxyAPI's /v1/images endpoints; without them the chat models still count.
	if gens, errGens := fetchImageCatalog(ctx, client, ImageKind); errGens == nil {
		// Without the edit catalog the image models still generate.
		edits, _ := fetchImageCatalog(ctx, client, EditKind)
		addImageModels(&out, seen, gens, edits)
	}
	return out, nil
}

func fallbackModels() []pluginapi.ModelInfo {
	ids := []string{
		"zai-org-glm-5-2",
		"zai-org-glm-5-1",
		"zai-org-glm-5",
		"z-ai-glm-5-turbo",
		"z-ai-glm-5v-turbo",
		"zai-org-glm-4.7",
		"zai-org-glm-4.7-flash",
		"zai-org-glm-4.6",
		"gemini-3-5-flash",
		"gemini-3-1-pro-preview",
		"gemini-3-flash-preview",
		"claude-sonnet-4-6",
		"claude-opus-4-8",
		"openai-gpt-55",
		"openai-gpt-54",
		"qwen3-235b-a22b-instruct-2507",
		"qwen3-235b-a22b-thinking-2507",
		"kimi-k2-6",
		"deepseek-v4-pro",
	}
	out := make([]pluginapi.ModelInfo, 0, len(ids))
	seen := make(map[string]bool)
	for _, id := range ids {
		if _, offered := WebID(TextKind, id); offered {
			addModel(&out, seen, modelInfo(id, displayName(id), defaultContext(id)))
		}
	}
	return out
}

// limitedContextWindow is the context window a limited model (see
// LimitedContext) reports. Venice shows such a model ~40,000 tokens; Claude
// Code compacts at about the window less 33,000, so 100,000 makes it compact
// near where the chat outgrows what the model sees, after its own ~30,000
// tokens of system prompt and tools.
const limitedContextWindow = 100_000

func modelInfo(id string, display string, context int64) pluginapi.ModelInfo {
	return pluginapi.ModelInfo{
		ID:                         id,
		Object:                     "model",
		OwnedBy:                    "venice",
		Type:                       "chat",
		DisplayName:                display,
		Name:                       id,
		Description:                display + " via Venice web chat",
		InputTokenLimit:            context,
		OutputTokenLimit:           65_536,
		ContextLength:              context,
		MaxCompletionTokens:        65_536,
		SupportedGenerationMethods: []string{"chat.completions"},
		SupportedInputModalities:   []string{"text"},
		SupportedOutputModalities:  []string{"text"},
		SupportedParameters:        []string{"temperature", "top_p", "stream", "response_format"},
		// CPA rejects levels a model does not list, and Venice's web chat only switches
		// reasoning on or off: every level must pass, and none must reach the executor.
		Thinking: &pluginapi.ThinkingSupport{
			ZeroAllowed:    true,
			DynamicAllowed: true,
			Levels:         []string{"minimal", "low", "medium", "high", "xhigh", "max"},
		},
	}
}

func addModel(out *[]pluginapi.ModelInfo, seen map[string]bool, model pluginapi.ModelInfo) {
	model.ID = strings.TrimSpace(model.ID)
	if model.ID == "" || seen[model.ID] {
		return
	}
	seen[model.ID] = true
	*out = append(*out, model)
}

func displayName(id string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(id, "-", " "), ".", "."))
}

func defaultContext(id string) int64 {
	if strings.Contains(id, "glm-5") || strings.Contains(id, "gemini") || strings.Contains(id, "claude") {
		return 1_000_000
	}
	return 200_000
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func firstPositive(values ...int64) int64 {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}
