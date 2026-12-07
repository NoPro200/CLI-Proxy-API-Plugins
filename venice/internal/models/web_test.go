package models

import (
	"bytes"
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	authpkg "github.com/trungking/cpa-plugin-venice/internal/auth"
)

func TestModelsForAuthListsOnlyModelsTheWebAppOffers(t *testing.T) {
	t.Cleanup(func() { webIDs.Store(nil) })
	storage := []byte(`{"type":"venice","cookie":"__client=x","authorization":"Bearer x","authorization_expires_at":"2099-01-01T00:00:00Z"}`)
	resp, err := NewProvider().ModelsForAuth(context.Background(), pluginapi.AuthModelRequest{StorageJSON: storage, HTTPClient: webCatalogClient{}})
	if err != nil {
		t.Fatalf("ModelsForAuth error: %v", err)
	}
	for _, id := range []string{"zai-org-glm-5-2", "zai-org-glm-5-1", "gemini-3-5-flash", "grok-imagine-image"} {
		if !hasModel(resp.Models, id) {
			t.Fatalf("offered model %s missing: %#v", id, resp.Models)
		}
	}
	for _, id := range []string{"deepseek-v4-1-flash-1017", "retired-in-web", "qwen-image"} {
		if hasModel(resp.Models, id) {
			t.Fatalf("model %s is listed although the web app does not offer it", id)
		}
	}
	for _, tc := range []struct{ kind, apiID, webID string }{
		{TextKind, "zai-org-glm-5-2", "zai-org-glm-5.2"},
		{TextKind, "zai-org-glm-5-1", "zai-org-glm-5.1"},
		{TextKind, "gemini-3-5-flash", "gemini-3-5-flash"},
		{ImageKind, "grok-imagine-image", "grok-imagine"},
	} {
		if got, ok := WebID(tc.kind, tc.apiID); !ok || got != tc.webID {
			t.Fatalf("WebID(%s, %s) = %q, %v; want %q", tc.kind, tc.apiID, got, ok, tc.webID)
		}
	}

	if mode, ok := Reasoning("zai-org-glm-5.2"); !ok || mode != (ReasoningMode{Supported: true, Toggle: true}) {
		t.Fatalf("Reasoning(zai-org-glm-5.2) = %#v, %v", mode, ok)
	}
	// Claude Code sends efforts such as xhigh; CPA rejects any level a model does not list.
	for _, model := range resp.Models {
		if model.ID == "zai-org-glm-5-2" && (model.Thinking == nil || !model.Thinking.ZeroAllowed || !slices.Contains(model.Thinking.Levels, "xhigh")) {
			t.Fatalf("thinking support = %#v", model.Thinking)
		}
	}

	// A failed web fetch keeps the last list instead of showing every API model again.
	resp, err = NewProvider().ModelsForAuth(context.Background(), pluginapi.AuthModelRequest{StorageJSON: storage, HTTPClient: webCatalogClient{webStatus: 500}})
	if err != nil || hasModel(resp.Models, "deepseek-v4-1-flash-1017") || !hasModel(resp.Models, "zai-org-glm-5-2") {
		t.Fatalf("after failed web fetch: err %v, models %#v", err, resp.Models)
	}
}

type webCatalogClient struct{ webStatus int }

func (c webCatalogClient) Do(_ context.Context, req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	switch {
	case strings.HasPrefix(req.URL, "https://outerface.venice.ai/api/app/models"):
		if c.webStatus != 0 {
			return pluginapi.HTTPResponse{StatusCode: c.webStatus}, nil
		}
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{
			"text":{"models":[
				{"id":"zai-org-glm-5.2","apiModelId":"zai-org-glm-5-2","active":true,"supportsReasoning":true,"supportsReasonToggle":true},
				{"id":"zai-org-glm-5.1","aliasIds":["zai-org-glm-5-1"],"active":true},
				{"id":"gemini-3-5-flash","active":true},
				{"id":"retired-in-web","active":false}]},
			"image":{"models":[{"id":"grok-imagine","apiModelId":"grok-imagine-image","active":true}]},
			"inpaint":{"models":[{"id":"grok-imagine-edit","apiModelId":"grok-imagine-edit","active":true}]},
			"video":{"models":[]}}`)}, nil
	case strings.Contains(req.URL, "type=inpaint"):
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"data":[{"id":"grok-imagine-edit","type":"inpaint","model_spec":{"name":"Grok Imagine"}}]}`)}, nil
	case strings.Contains(req.URL, "type=image"):
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"data":[{"id":"grok-imagine-image","model_spec":{"name":"Grok Imagine"}},{"id":"qwen-image","model_spec":{"name":"Qwen Image"}}]}`)}, nil
	default:
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"data":[{"id":"zai-org-glm-5-2"},{"id":"zai-org-glm-5-1"},{"id":"gemini-3-5-flash"},{"id":"retired-in-web"},{"id":"deepseek-v4-1-flash-1017"}]}`)}, nil
	}
}

func (webCatalogClient) DoStream(context.Context, pluginapi.HTTPRequest) (pluginapi.HTTPStreamResponse, error) {
	return pluginapi.HTTPStreamResponse{}, nil
}

// Venice runs a private model that is not eligible for large-context chat with
// a small context; probed, deepseek-v4-1-flash-uncensored saw only the newest
// ~160,000 characters, the other three kinds the whole chat.
func TestLimitedContextMarksPrivateModelsWithoutLargeContext(t *testing.T) {
	t.Cleanup(func() { webIDs.Store(nil) })
	if LimitedContext("deepseek-v4-1-flash-uncensored") {
		t.Fatal("no model is limited before a web model list arrived")
	}
	index := indexWebModels([]byte(`{"text":{"models":[
		{"id":"deepseek-v4-1-flash-uncensored","capabilities":{"private":true}},
		{"id":"deepseek-v4-1-flash","capabilities":{"private":true},"largeContextChatEligible":true},
		{"id":"deepseek-v4-pro","capabilities":{"private":false}},
		{"id":"plain"}]}}`))
	webIDs.Store(index)
	for id, want := range map[string]bool{"deepseek-v4-1-flash-uncensored": true, "deepseek-v4-1-flash": false, "deepseek-v4-pro": false, "plain": false, "unknown": false} {
		if got := LimitedContext(id); got != want {
			t.Errorf("LimitedContext(%s) = %v, want %v", id, got, want)
		}
	}
}

// limitedCatalogClient serves a web list with a limited and a full model, and
// an API catalog that states 1,000,000 tokens for both.
type limitedCatalogClient struct{}

func (limitedCatalogClient) Do(_ context.Context, req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	if strings.HasPrefix(req.URL, "https://outerface.venice.ai/api/app/models") {
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"text":{"models":[
			{"id":"deepseek-v4-1-flash-uncensored","active":true,"capabilities":{"private":true}},
			{"id":"deepseek-v4-pro","active":true,"capabilities":{"private":false}}]}}`)}, nil
	}
	return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"data":[
		{"id":"deepseek-v4-1-flash-uncensored","context_length":1000000},
		{"id":"deepseek-v4-pro","context_length":1000000}]}`)}, nil
}

func (limitedCatalogClient) DoStream(context.Context, pluginapi.HTTPRequest) (pluginapi.HTTPStreamResponse, error) {
	return pluginapi.HTTPStreamResponse{}, nil
}

// Claude Code compacts by the window a model reports. It took the stated
// 1,000,000 of a limited model and never compacted; such a model reports
// limitedContextWindow, a full one keeps its window.
func TestLimitedModelsReportTheirRealWindow(t *testing.T) {
	t.Cleanup(func() { webIDs.Store(nil) })
	storage := []byte(`{"type":"venice","cookie":"__client=x","authorization":"Bearer x","authorization_expires_at":"2099-01-01T00:00:00Z"}`)
	resp, err := NewProvider().ModelsForAuth(context.Background(), pluginapi.AuthModelRequest{StorageJSON: storage, HTTPClient: limitedCatalogClient{}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"deepseek-v4-1-flash-uncensored": limitedContextWindow, "deepseek-v4-pro": 1_000_000}
	for _, model := range resp.Models {
		if window, listed := want[model.ID]; listed && (model.ContextLength != window || model.InputTokenLimit != window) {
			t.Errorf("%s: context %d, input limit %d; want %d", model.ID, model.ContextLength, model.InputTokenLimit, window)
		}
	}
}

// countingClient counts the requests that reach the client it wraps.
type countingClient struct {
	pluginapi.HostHTTPClient
	calls *int
}

func (c countingClient) Do(ctx context.Context, req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	*c.calls++
	return c.HostHTTPClient.Do(ctx, req)
}

// On the server no chat request had a web model list, because only the model
// listing fetched it, so no model counted as limited. EnsureWebIDs fetches it
// before a chat request, logs why a fetch failed and waits before it tries
// again.
func TestEnsureWebIDsFetchesTheWebList(t *testing.T) {
	var logged bytes.Buffer
	t.Cleanup(func() {
		webIDs.Store(nil)
		webFetchAt.Store(0)
		webLog = os.Stderr
	})
	webIDs.Store(nil)
	webFetchAt.Store(0)
	webLog = &logged
	storage, err := authpkg.ParseStorage([]byte(`{"type":"venice","cookie":"__client=x","authorization":"Bearer x","authorization_expires_at":"2099-01-01T00:00:00Z"}`))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	EnsureWebIDs(ctx, nil, storage)
	if WebIndexLoaded() || webFetchAt.Load() != 0 {
		t.Fatal("EnsureWebIDs without a client tried a fetch")
	}

	var calls int
	failing := countingClient{webCatalogClient{webStatus: 500}, &calls}
	EnsureWebIDs(ctx, failing, storage)
	EnsureWebIDs(ctx, failing, storage)
	if WebIndexLoaded() {
		t.Fatal("a failed fetch loaded a web model list")
	}
	if calls != 1 {
		t.Fatalf("a failed fetch was repeated at once: %d requests", calls)
	}
	if !strings.Contains(logged.String(), "web model list failed") {
		t.Fatalf("the failed fetch was not logged: %q", logged.String())
	}

	webFetchAt.Store(0)
	calls = 0
	working := countingClient{webCatalogClient{}, &calls}
	EnsureWebIDs(ctx, working, storage)
	if !WebIndexLoaded() {
		t.Fatal("no web model list after a working fetch")
	}
	if got, ok := WebID(TextKind, "zai-org-glm-5-2"); !ok || got != "zai-org-glm-5.2" {
		t.Fatalf("WebID(text, zai-org-glm-5-2) = %q, %v; want zai-org-glm-5.2", got, ok)
	}
	webFetchAt.Store(0)
	EnsureWebIDs(ctx, working, storage)
	if calls != 1 {
		t.Fatalf("a loaded web model list was fetched again: %d requests", calls)
	}
}

func TestVisionFollowsSupportsMultiModal(t *testing.T) {
	t.Cleanup(func() { webIDs.Store(nil) })
	if _, known := Vision("deepseek-v4-1-flash-uncensored"); known {
		t.Fatal("vision is unknown before a web model list arrived")
	}
	webIDs.Store(indexWebModels([]byte(`{"text":{"models":[
		{"id":"seeing","supportsMultiModal":true},
		{"id":"blind","supportsMultiModal":false},
		{"id":"silent"}]}}`)))
	for id, want := range map[string][2]bool{"seeing": {true, true}, "blind": {false, true}, "silent": {false, false}, "unknown": {false, false}} {
		if supported, known := Vision(id); supported != want[0] || known != want[1] {
			t.Errorf("Vision(%s) = %v, %v; want %v, %v", id, supported, known, want[0], want[1])
		}
	}
}
