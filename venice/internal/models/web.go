package models

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	authpkg "github.com/trungking/cpa-plugin-venice/internal/auth"
)

// webIDs holds what the Venice web app's model list says. It stays nil until a
// web model list arrived and keeps the last one when a later fetch fails.
// shortcut: one index for all accounts; web lists differ per plan, so split it per auth once free and paid accounts are mixed.
var webIDs atomic.Pointer[webIndex]

type webIndex struct {
	ids       map[string]map[string]string // kind -> API model id -> web id
	reasoning map[string]ReasoningMode     // web id of a text model -> its reasoning switches
	limited   map[string]bool              // web id of a text model -> runs with a small context
	vision    map[string]bool              // web id of a text model -> takes images, when the list says
}

// ReasoningMode is how the Venice web app runs reasoning for a text model.
type ReasoningMode struct {
	Supported        bool // the model reasons
	Toggle           bool // users can switch reasoning on and off
	ForceOff         bool // reasoning is always off
	ForwardEncrypted bool // the web app sends no /think or /no_think for it
}

type webModel struct {
	ID                        string   `json:"id"`
	APIModelID                string   `json:"apiModelId"`
	AliasIDs                  []string `json:"aliasIds"`
	Active                    *bool    `json:"active"`
	SupportsReasoning         bool     `json:"supportsReasoning"`
	SupportsReasonToggle      bool     `json:"supportsReasonToggle"`
	ForceDisableReasoning     bool     `json:"forceDisableReasoning"`
	ForwardEncryptedReasoning bool     `json:"forwardEncryptedReasoning"`
	LargeContextChatEligible  bool     `json:"largeContextChatEligible"`
	SupportsMultiModal        *bool    `json:"supportsMultiModal"`
	Capabilities              struct {
		Private bool `json:"private"`
	} `json:"capabilities"`
}

type webModelGroup struct {
	Models []webModel `json:"models"`
}

// WebID returns the id the Venice web app uses for an API model id of the
// given kind, and whether the web app offers that model at all. Until a web
// model list arrived, every model passes unchanged.
func WebID(kind, apiID string) (string, bool) {
	index := webIDs.Load()
	if index == nil {
		return apiID, true
	}
	ids, known := index.ids[kind]
	if !known {
		return apiID, true
	}
	if id, ok := ids[apiID]; ok {
		return id, true
	}
	return apiID, false
}

// Reasoning returns the reasoning switches of a text model by its web id. ok is
// false until a web model list arrived or when the list lacks the model.
func Reasoning(webID string) (ReasoningMode, bool) {
	index := webIDs.Load()
	if index == nil {
		return ReasoningMode{}, false
	}
	mode, ok := index.reasoning[webID]
	return mode, ok
}

// LimitedContext reports a text model that Venice runs with a small context in
// its web chat: one it hosts privately that is not eligible for large-context
// chat. Its web list entry still states a large maxContextLength, but probed,
// deepseek-v4-1-flash-uncensored saw only the newest ~160,000 characters of a
// chat, while deepseek-v4-1-flash and qwen-3-8-27b (eligible) and
// deepseek-v4-pro (not private) saw 363,000.
func LimitedContext(webID string) bool {
	index := webIDs.Load()
	return index != nil && index.limited[webID]
}

// Vision reports whether a text model takes images, by its web id: the web
// app offers image attachments for models with supportsMultiModal. known is
// false until a web model list arrived or when it does not say.
func Vision(webID string) (supported, known bool) {
	index := webIDs.Load()
	if index == nil {
		return false, false
	}
	supported, known = index.vision[webID]
	return supported, known
}

// WebIndexLoaded reports whether a web model list arrived.
func WebIndexLoaded() bool { return webIDs.Load() != nil }

// webFetchAt is when EnsureWebIDs last tried to fetch the web model list, in
// unix seconds, so a fetch that fails is not repeated on every request.
var webFetchAt atomic.Int64

// webFetchEvery is how many seconds EnsureWebIDs waits before it tries again.
const webFetchEvery = 60

// webLog receives why EnsureWebIDs got no web model list.
var webLog io.Writer = os.Stderr

// EnsureWebIDs fetches the web model list when none arrived yet. Only the model
// listing filled it before, and on the server no request ran with it:
// LimitedContext was false for every model, so limited models got the whole
// chat and Claude Code compacted after almost every step.
func EnsureWebIDs(ctx context.Context, client pluginapi.HostHTTPClient, storage *authpkg.Storage) {
	if webIDs.Load() != nil || client == nil || storage == nil {
		return
	}
	now := time.Now().Unix()
	last := webFetchAt.Load()
	if now-last < webFetchEvery || !webFetchAt.CompareAndSwap(last, now) {
		return
	}
	body, errFetch := authpkg.FetchWebModels(ctx, client, storage)
	if errFetch != nil {
		fmt.Fprintf(webLog, "venice context: web model list failed: %v\n", errFetch)
		return
	}
	index := indexWebModels(body)
	if index == nil || len(index.ids) == 0 {
		fmt.Fprintf(webLog, "venice context: web model list held no models (%d bytes)\n", len(body))
		return
	}
	webIDs.Store(index)
}

func refreshWebIDs(ctx context.Context, client pluginapi.HostHTTPClient, storageJSON []byte) {
	storage, errParse := authpkg.ParseStorage(storageJSON)
	if errParse != nil || storage == nil {
		return
	}
	body, errFetch := authpkg.FetchWebModels(ctx, client, storage)
	if errFetch != nil {
		return
	}
	if index := indexWebModels(body); index != nil && len(index.ids) > 0 {
		webIDs.Store(index)
	}
}

func indexWebModels(body []byte) *webIndex {
	var catalog struct {
		Text    webModelGroup `json:"text"`
		Image   webModelGroup `json:"image"`
		Inpaint webModelGroup `json:"inpaint"`
	}
	if json.Unmarshal(body, &catalog) != nil {
		return nil
	}
	index := &webIndex{ids: make(map[string]map[string]string), reasoning: make(map[string]ReasoningMode), limited: make(map[string]bool), vision: make(map[string]bool)}
	for kind, group := range map[string]webModelGroup{TextKind: catalog.Text, ImageKind: catalog.Image, EditKind: catalog.Inpaint} {
		usable := make([]webModel, 0, len(group.Models))
		for _, model := range group.Models {
			if model.ID != "" && (model.Active == nil || *model.Active) {
				usable = append(usable, model)
			}
		}
		ids := make(map[string]string)
		// Later loops win: a model's own id beats another model's apiModelId, which beats an alias.
		for _, model := range usable {
			for _, alias := range model.AliasIDs {
				ids[alias] = model.ID
			}
		}
		for _, model := range usable {
			if model.APIModelID != "" {
				ids[model.APIModelID] = model.ID
			}
		}
		for _, model := range usable {
			ids[model.ID] = model.ID
			if kind == TextKind {
				index.reasoning[model.ID] = ReasoningMode{
					Supported:        model.SupportsReasoning,
					Toggle:           model.SupportsReasonToggle,
					ForceOff:         model.ForceDisableReasoning,
					ForwardEncrypted: model.ForwardEncryptedReasoning,
				}
				if model.Capabilities.Private && !model.LargeContextChatEligible {
					index.limited[model.ID] = true
				}
				if model.SupportsMultiModal != nil {
					index.vision[model.ID] = *model.SupportsMultiModal
				}
			}
		}
		// An empty kind stays unknown, so a changed web list cannot hide every model of it.
		if len(ids) > 0 {
			index.ids[kind] = ids
		}
	}
	return index
}
