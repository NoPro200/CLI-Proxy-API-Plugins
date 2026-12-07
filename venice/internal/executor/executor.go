package executor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	authpkg "github.com/trungking/cpa-plugin-venice/internal/auth"
	"github.com/trungking/cpa-plugin-venice/internal/models"
	"github.com/trungking/cpa-plugin-venice/internal/monitor"
)

const chatURL = "https://outerface.venice.ai/api/inference/chat"

type Executor struct{}

type openAIRequest struct {
	Model             string            `json:"model"`
	Messages          []openAIMessage   `json:"messages"`
	Stream            bool              `json:"stream"`
	Temperature       any               `json:"temperature,omitempty"`
	TopP              any               `json:"top_p,omitempty"`
	ReasoningEffort   string            `json:"reasoning_effort,omitempty"`
	ServiceTier       string            `json:"service_tier,omitempty"`
	Tools             []json.RawMessage `json:"tools,omitempty"`
	ToolChoice        any               `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool             `json:"parallel_tool_calls,omitempty"`

	// turnRetry counts retries after "userPromptTooLong"; each halves the parts
	// long messages are cut into.
	turnRetry int
	// limitedContext marks a model whose context Venice cuts (see
	// models.LimitedContext); its tool list is sent in a compact form.
	limitedContext bool
	// images are the chat images, read once instead of on every rebuild.
	images *chatImages
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    any              `json:"content"`
	Name       string           `json:"name,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAIToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function openAIFunctionCall `json:"function"`
}

type openAIFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type veniceLine struct {
	Kind             string          `json:"kind"`
	Content          string          `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	CompletionID     string          `json:"completion_id"`
	Error            json.RawMessage `json:"error"`
	Message          string          `json:"message"`
}

// upstreamError returns the message of an error event, which carries no
// assistant text and would otherwise vanish.
func (line veniceLine) upstreamError() string {
	isError := strings.Contains(strings.ToLower(line.Kind), "error")
	if !isError && (len(line.Error) == 0 || string(line.Error) == "null" || string(line.Error) == "false") {
		return ""
	}
	raw, _ := json.Marshal(line)
	if message := upstreamErrorMessage(raw); message != "" && !strings.HasPrefix(message, "{") {
		return message
	}
	return firstNonEmpty(line.Message, line.Content, "error event without a message")
}

// emptyAnswerError replaces a reply without content or tool call. Sent as a
// success it would end the client's turn silently; as an error the client
// reports it and can retry.
func emptyAnswerError(reason error, upstream string) error {
	message := errEmptyAnswer.Error()
	if reason != nil {
		message = reason.Error()
	}
	if upstream != "" {
		message += ": " + upstream
	}
	raw, _ := json.Marshal(map[string]any{"error": map[string]string{"message": message}})
	return statusError{statusCode: http.StatusBadGateway, body: raw}
}

func NewExecutor() *Executor { return &Executor{} }

func (e *Executor) Identifier() string { return authpkg.ProviderKey }

func (e *Executor) Execute(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	if req.SourceFormat == models.ImageModelType {
		return e.executeImage(ctx, req)
	}
	storage, errStorage := refreshedStorage(ctx, req)
	if errStorage != nil {
		return pluginapi.ExecutorResponse{}, errStorage
	}
	ensureWebIDs(ctx, req.HTTPClient, storage)
	openReq, veniceBody, model, errBuild := buildVeniceRequest(req)
	if errBuild != nil {
		return pluginapi.ExecutorResponse{}, errBuild
	}
	span := monitor.Start(monitor.RequestInfo{
		Source:      firstNonEmpty(storage.Email, storage.UserID, req.AuthID),
		ClientKey:   clientKeyLabel(req),
		ClientHash:  clientKeyHash(req),
		Model:       model,
		Effort:      firstNonEmpty(metadataString(req.Metadata, "reasoning_effort"), openReq.ReasoningEffort),
		Tier:        firstNonEmpty(metadataString(req.Metadata, "service_tier"), openReq.ServiceTier),
		InputTokens: int64(estimateRequestTokens(openReq)),
	})
	var resp pluginapi.HTTPResponse
	for {
		var errDo error
		resp, errDo = requireClient(req.HTTPClient).Do(ctx, pluginapi.HTTPRequest{
			Method:  http.MethodPost,
			URL:     chatURL,
			Headers: veniceHeaders(*storage, false),
			Body:    veniceBody,
		})
		if errDo != nil {
			span.Finish(monitor.Result{Success: false, Error: errDo.Error()})
			return pluginapi.ExecutorResponse{}, errDo
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			break
		}
		// Too long a turn goes again with the last message cut into smaller parts.
		if promptTooLong(resp.Body) && smallerTurn(&openReq) {
			if rebuilt, errRebuild := buildVeniceBody(openReq, model); errRebuild == nil {
				veniceBody = rebuilt
				continue
			}
		}
		errStatus := chatFailure(ctx, req.HTTPClient, "venice chat failed", model, resp.StatusCode, resp.Body)
		span.Finish(monitor.Result{Success: false, Error: errStatus.Error()})
		return pluginapi.ExecutorResponse{}, errStatus
	}
	content, reasoning, upstreamID, upstreamErr := collectVeniceText(resp.Body)
	content, errAnswer := repairAnswer(ctx, openReq, content, reasoning, func(ctx context.Context, partial, prompt string) (string, bool) {
		return askAgain(ctx, req.HTTPClient, storage, model, openReq, partial, prompt)
	})
	if errAnswer != nil {
		errAnswer = emptyAnswerError(errAnswer, upstreamErr)
		span.Finish(monitor.Result{Success: false, Error: errAnswer.Error()})
		return pluginapi.ExecutorResponse{}, errAnswer
	}
	payload := openAICompletion(content, reasoning, upstreamID, model, openReq)
	usage := usageFromOpenAIResponse(payload)
	span.Finish(monitor.Result{Success: true, OutputTokens: usage.OutputTokens, TotalTokens: usage.TotalTokens})
	return pluginapi.ExecutorResponse{
		Payload: payload,
		Headers: http.Header{"Content-Type": []string{"application/json"}},
	}, nil
}

func (e *Executor) ExecuteStream(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
	if req.SourceFormat == models.ImageModelType {
		return pluginapi.ExecutorStreamResponse{}, badRequest("venice images do not stream; send stream=false")
	}
	storage, errStorage := refreshedStorage(ctx, req)
	if errStorage != nil {
		return pluginapi.ExecutorStreamResponse{}, errStorage
	}
	ensureWebIDs(ctx, req.HTTPClient, storage)
	openReq, veniceBody, model, errBuild := buildVeniceRequest(req)
	if errBuild != nil {
		return pluginapi.ExecutorStreamResponse{}, errBuild
	}
	span := monitor.Start(monitor.RequestInfo{
		Source:      firstNonEmpty(storage.Email, storage.UserID, req.AuthID),
		ClientKey:   clientKeyLabel(req),
		ClientHash:  clientKeyHash(req),
		Model:       model,
		Effort:      firstNonEmpty(metadataString(req.Metadata, "reasoning_effort"), openReq.ReasoningEffort),
		Tier:        firstNonEmpty(metadataString(req.Metadata, "service_tier"), openReq.ServiceTier),
		InputTokens: int64(estimateRequestTokens(openReq)),
	})
	var resp pluginapi.HTTPStreamResponse
	for {
		var errDo error
		resp, errDo = requireClient(req.HTTPClient).DoStream(ctx, pluginapi.HTTPRequest{
			Method:  http.MethodPost,
			URL:     chatURL,
			Headers: veniceHeaders(*storage, true),
			Body:    veniceBody,
		})
		if errDo != nil {
			span.Finish(monitor.Result{Success: false, Error: errDo.Error()})
			return pluginapi.ExecutorStreamResponse{}, errDo
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			break
		}
		errBody := readStreamErrorBody(ctx, resp.Chunks)
		// Too long a turn goes again with the last message cut into smaller parts.
		if promptTooLong(errBody) && smallerTurn(&openReq) {
			if rebuilt, errRebuild := buildVeniceBody(openReq, model); errRebuild == nil {
				veniceBody = rebuilt
				continue
			}
		}
		errStatus := chatFailure(ctx, req.HTTPClient, "venice chat stream failed", model, resp.StatusCode, errBody)
		span.Finish(monitor.Result{Success: false, Error: errStatus.Error()})
		return pluginapi.ExecutorStreamResponse{}, errStatus
	}
	ask := func(ctx context.Context, partial, prompt string) (string, bool) {
		return askAgain(ctx, req.HTTPClient, storage, model, openReq, partial, prompt)
	}
	return pluginapi.ExecutorStreamResponse{
		Headers: http.Header{"Content-Type": []string{"text/event-stream"}},
		Chunks:  openAIStreamChunksWithMonitor(ctx, resp.Chunks, model, openReq, span, ask),
	}, nil
}

func (e *Executor) CountTokens(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{
		Payload: []byte(`{"total_tokens":0}`),
		Headers: http.Header{"Content-Type": []string{"application/json"}},
	}, nil
}

func (e *Executor) HttpRequest(ctx context.Context, req pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error) {
	storage, errParse := authpkg.ParseStorage(req.StorageJSON)
	if errParse != nil {
		return pluginapi.ExecutorHTTPResponse{}, errParse
	}
	if storage == nil {
		return pluginapi.ExecutorHTTPResponse{}, fmt.Errorf("venice auth storage is missing")
	}
	if errRefresh := authpkg.RefreshStorage(ctx, requireClient(req.HTTPClient), storage); errRefresh != nil {
		return pluginapi.ExecutorHTTPResponse{}, errRefresh
	}
	headers := req.Headers.Clone()
	headers.Set("Authorization", storage.Authorization)
	resp, errDo := requireClient(req.HTTPClient).Do(ctx, pluginapi.HTTPRequest{
		Method:  firstNonEmpty(req.Method, http.MethodPost),
		URL:     req.URL,
		Headers: headers,
		Body:    req.Body,
	})
	if errDo != nil {
		return pluginapi.ExecutorHTTPResponse{}, errDo
	}
	return pluginapi.ExecutorHTTPResponse{StatusCode: resp.StatusCode, Headers: resp.Headers, Body: resp.Body}, nil
}

// ensureWebIDs loads the web model list before a chat request, so the request
// knows whether its model runs with a small context. Tests swap it out to keep
// their fake clients free of the extra request.
var ensureWebIDs = models.EnsureWebIDs

func refreshedStorage(ctx context.Context, req pluginapi.ExecutorRequest) (*authpkg.Storage, error) {
	storage, errParse := authpkg.ParseStorage(req.StorageJSON)
	if errParse != nil {
		return nil, errParse
	}
	if storage == nil {
		return nil, fmt.Errorf("venice auth storage is missing")
	}
	if authpkg.ShouldRefreshStorage(*storage, time.Now()) {
		if errRefresh := authpkg.RefreshStorage(ctx, requireClient(req.HTTPClient), storage); errRefresh != nil {
			return nil, errRefresh
		}
	}
	return storage, nil
}

func buildVeniceRequest(req pluginapi.ExecutorRequest) (openAIRequest, []byte, string, error) {
	body := req.Payload
	if len(body) == 0 {
		body = req.OriginalRequest
	}
	var openReq openAIRequest
	if errDecode := json.Unmarshal(body, &openReq); errDecode != nil {
		return openAIRequest{}, nil, "", badRequest("decode OpenAI request: %v", errDecode)
	}
	if len(openReq.Messages) == 0 {
		return openAIRequest{}, nil, "", badRequest("messages must be a non-empty array")
	}
	model := firstNonEmpty(req.Model, openReq.Model, "zai-org-glm-5.2")
	veniceModel := toVeniceWebModelID(model)
	openReq.images = collectChatImages(openReq.Messages)
	raw, errMarshal := buildVeniceBody(openReq, veniceModel)
	return openReq, raw, veniceModel, errMarshal
}

// buildVeniceBody turns an OpenAI chat request into a Venice web chat payload.
func buildVeniceBody(openReq openAIRequest, veniceModel string) ([]byte, error) {
	openReq.limitedContext = models.LimitedContext(veniceModel)
	systemPrompt, prompt := splitMessages(openReq)
	before := len(prompt)
	if openReq.limitedContext {
		prompt = fitLimitedContext(systemPrompt, prompt, limitedContextBudget)
	}
	logContext(veniceModel, openReq.limitedContext, systemPrompt, prompt, before)
	mode, known := models.Reasoning(veniceModel)
	reasoning, prefix := reasoningFor(openReq, mode, known)
	prompt = prefixLastUserMessage(prompt, prefix)
	images := openReq.images
	if images == nil {
		images = collectChatImages(openReq.Messages)
	}
	temperature := openReq.Temperature
	if temperature == nil {
		temperature = 0.6
	}
	topP := openReq.TopP
	if topP == nil {
		topP = 0.95
	}
	payload := map[string]any{
		"clientProcessingTime":         1,
		"conversationType":             "text",
		"enableLargeContextChat":       true,
		"enableStructuredSystemPrompt": true,
		"includeVeniceSystemPrompt":    false,
		"isCharacter":                  false,
		"modelId":                      veniceModel,
		"prompt":                       venicePrompt(prompt, images, veniceModel),
		"reasoning":                    reasoning,
		"requestId":                    randomID(),
		"simpleMode":                   false,
		"systemPrompt":                 systemPrompt,
		"temperature":                  temperature,
		"topP":                         topP,
		// Clients with tools search themselves; Venice's own search would fill the
		// context with results and put citation marks into the tool calls.
		"webEnabled":       !toolsEnabled(openReq),
		"webScrapeEnabled": false,
		"xSearchEnabled":   false,
	}
	return json.Marshal(payload)
}

func splitMessages(req openAIRequest) (string, []map[string]string) {
	systemParts := make([]string, 0)
	prompt := make([]map[string]string, 0, len(req.Messages))
	calls := toolCallsByID(req.Messages)
	imageEntry := -1
	for _, message := range req.Messages {
		content := normalizeContent(message.Content)
		if message.Role == "system" {
			if content != "" {
				systemParts = append(systemParts, content)
			}
			continue
		}
		if message.Role == "tool" {
			content = formatToolResultMessage(message, calls)
		}
		if len(message.ToolCalls) > 0 {
			content = strings.TrimSpace(content + "\n\n" + formatAssistantToolCalls(message.ToolCalls))
		}
		hasImages := len(imageRefs(message.Content)) > 0
		if content == "" && !hasImages {
			continue
		}
		role := message.Role
		if role == "tool" {
			role = "user"
		}
		// Venice keeps only the last of several messages in a row from one role:
		// asked for three code words in three user messages, DeepSeek and Qwen
		// saw only the third. Parallel tool results then lost all but one, and a
		// system reminder after the user's request dropped the request. So
		// messages in a row are sent as one.
		if last := len(prompt) - 1; last >= 0 && prompt[last]["role"] == role {
			if content != "" {
				prompt[last]["content"] += "\n\n" + content
			}
			if hasImages {
				imageEntry = last
			}
			continue
		}
		prompt = append(prompt, map[string]string{"role": role, "content": content})
		if hasImages {
			imageEntry = len(prompt) - 1
		}
	}
	// The newest message with images carries them, as in the web app.
	if imageEntry >= 0 {
		prompt[imageEntry][imagePathKey] = ""
	}
	if instructions := toolInstructions(req); instructions != "" {
		systemParts = append(systemParts, instructions)
	}
	tail := ""
	if toolsEnabled(req) && len(prompt) > 0 && prompt[len(prompt)-1]["role"] == "user" {
		if note := currentRequestNote(req); note != "" {
			tail += "\n\n" + note
		}
		tail += "\n\n" + toolReminderFor(req)
	}
	system := strings.Join(systemParts, "\n\n")
	prompt = spreadLongMessages(prompt, turnPartLimit(req, system, tail))
	if tail != "" {
		prompt[len(prompt)-1]["content"] += tail
	}
	return system, prompt
}

// veniceTurnBudget caps the system prompt plus the last message. Venice refuses
// a turn above its limit with "userPromptTooLong"; earlier messages do not
// count toward it. Probed: deepseek-v4-1-flash-uncensored took 158,600
// characters and refused 177,000, while 596,000 spread over earlier messages
// went through (that model's context then silently loses the oldest part).
// Claude Code's system prompt with its tools alone is about 100,000.
const veniceTurnBudget = 150000

// minTurnPart is the smallest part a long message is cut into at first; the
// retries after "userPromptTooLong" halve the parts down to 1,000 bytes.
const (
	minTurnPart   = 8000
	maxTurnRetry  = 3
	turnPartFloor = 1000
)

// turnPartSpacer stands between the parts of a long message. Venice keeps only
// the last of several messages in a row from one role, so parts alternate.
const turnPartSpacer = "(Received; the message continues in the next part.)"

func turnPartLimit(req openAIRequest, system, tail string) int {
	limit := max(minTurnPart, veniceTurnBudget-len(system)-len(tail)-1000)
	return max(turnPartFloor, limit>>req.turnRetry)
}

// spreadLongMessages moves all but the end of a long last user message into a
// message before it, between which the assistant only acknowledges. Only the
// last message counts toward Venice's turn limit, so its end is kept within
// limit and the rest goes before it whole.
func spreadLongMessages(prompt []map[string]string, limit int) []map[string]string {
	last := len(prompt) - 1
	if last < 0 || prompt[last]["role"] != "user" || len(prompt[last]["content"]) <= limit {
		return prompt
	}
	head, tail := cutTail(prompt[last]["content"], limit)
	if head == "" {
		return prompt
	}
	return append(prompt[:last],
		map[string]string{"role": "user", "content": head},
		map[string]string{"role": "assistant", "content": turnPartSpacer},
		map[string]string{"role": "user", "content": "(Continued from the previous part.)\n" + tail},
	)
}

// cutTail splits text so the tail holds at most limit bytes, cut at a blank
// line where one is near, else at a line break, else on a rune boundary.
func cutTail(text string, limit int) (string, string) {
	start := len(text) - limit
	cut := -1
	for _, sep := range []string{"\n\n", "\n"} {
		if i := strings.Index(text[start:], sep); i >= 0 && i <= limit/2 {
			cut = start + i
			break
		}
	}
	if cut < 0 {
		cut = start
		for cut < len(text) && !utf8.RuneStart(text[cut]) {
			cut++
		}
	}
	return strings.TrimRight(text[:cut], "\n"), strings.TrimLeft(text[cut:], "\n")
}

// limitedContextBudget is what a model with a limited context (see
// models.LimitedContext) is sent in all. Venice keeps only the newest ~160,000
// characters of such a chat and drops the oldest unseen: the user's task and
// the compaction summary went first, and the model, no longer seeing what it
// had read, read it again in a loop.
const limitedContextBudget = 140000

// toolResultHeader opens each tool result formatToolResultMessage writes.
var toolResultHeader = regexp.MustCompile(`(?m)^Tool result[^\n]*:\n`)

// fitLimitedContext brings a chat within budget itself, so the model keeps its
// task and knows what it has done, instead of Venice cutting the oldest part.
// The current turn stays whole. Older messages give way in this order: old
// tool results down to their heads, the system reminders in the first message
// (the files Claude Code restored after compacting) down to their starts, the
// oldest messages after the first, the recent turns, and last the first
// message, the task or summary, down to its start.
func fitLimitedContext(system string, prompt []map[string]string, budget int) []map[string]string {
	size := func() int {
		n := len(system)
		for _, message := range prompt {
			n += len(message["content"])
		}
		return n
	}
	if size() <= budget || len(prompt) < 2 {
		return prompt
	}
	// The current turn: the last message, with the parts spreadLongMessages cut.
	keep := len(prompt) - 1
	if keep >= 2 && prompt[keep-1]["content"] == turnPartSpacer {
		keep -= 2
	}
	// Messages give way oldest first, each one fully; the newest turns before
	// the current one only when the older ones were not enough. Shortening every
	// tool result first, the previous turn's too, left the model seeing only its
	// latest result: needing a file and its test together, it read the two by
	// turns, 110 times.
	recent := max(0, keep-recentContextMessages)
	for i := 1; i < recent && size() > budget; i++ {
		prompt[i]["content"] = shrinkMessage(prompt[i]["role"], prompt[i]["content"], false)
	}
	// The first message holds Claude Code's compaction summary and the files and
	// skills it restored after it, as system reminders. Dropping those whole
	// made the model read the files again, which filled the context, which made
	// Claude Code compact again: a loop of re-reading instead of working. So the
	// reminders shrink step by step to their starts, and the summary stays.
	original := prompt[0]["content"]
	trimFirst := func(limits ...int) {
		for _, limit := range limits {
			if keep == 0 || size() <= budget {
				return
			}
			prompt[0]["content"] = trimReminders(original, limit)
		}
	}
	trimFirst(16000)
	// Then the oldest messages after the first go, before the recent turns
	// shrink: in a long chat even shortened, hundreds of old messages filled
	// the budget. Dropping a pair keeps the roles alternating.
	dropped := 0
	for recent >= 3 && size() > budget {
		prompt = append(prompt[:1], prompt[3:]...)
		recent -= 2
		keep -= 2
		dropped += 2
	}
	trimFirst(8000, 4000, 2000)
	for i := 1; i < keep && size() > budget; i++ {
		prompt[i]["content"] = shrinkMessage(prompt[i]["role"], prompt[i]["content"], false)
	}
	if keep > 0 && size() > budget {
		prompt[0]["content"] = shrinkMessage(prompt[0]["role"], prompt[0]["content"], true)
	}
	for keep >= 3 && size() > budget {
		prompt = append(prompt[:1], prompt[3:]...)
		keep -= 2
		dropped += 2
	}
	if dropped > 0 {
		prompt[0]["content"] += fmt.Sprintf("\n\n(%d earlier messages were left out here to fit this model's context.)", dropped)
	}
	return prompt
}

// recentContextMessages are the newest messages before the current turn (three
// turns of call and result) that fitLimitedContext shortens last.
const recentContextMessages = 6

// trimReminders cuts each of Claude Code's system reminders in content that is
// longer than limit down to its start, with a note, and keeps the rest as is.
func trimReminders(content string, limit int) string {
	return systemReminderBlock.ReplaceAllStringFunc(content, func(block string) string {
		if len(block) <= limit {
			return block
		}
		body := strings.TrimSuffix(block, "</system-reminder>")
		return cutBytes(body, limit) + fmt.Sprintf("\n[… %d more characters left out to fit this model's context; read the file again only if you need them.]\n</system-reminder>", len(body)-len(cutBytes(body, limit)))
	})
}

// logContext logs the model, whether it counts as limited and the size of what
// it is sent, so a loop of compactions and re-reads shows in the log, and so
// does a request that ran without the web model list (index=false).
func logContext(model string, limited bool, system string, prompt []map[string]string, before int) {
	if repairLog == nil {
		return
	}
	total, first := len(system), 0
	for i, message := range prompt {
		total += len(message["content"])
		if i == 0 {
			first = len(message["content"])
		}
	}
	fmt.Fprintf(repairLog, "venice context: model=%s limited=%t index=%t system=%d first=%d total=%d messages=%d->%d\n", model, limited, models.WebIndexLoaded(), len(system), first, total, before, len(prompt))
}

// shrinkMessage shortens one older message: Claude Code's system reminders go,
// tool results keep their heads, the arguments of earlier calls their starts
// (as valid JSON, so the model does not learn broken calls from the history),
// and other text its start. The first message, the task or summary, keeps more,
// and its reminders, the files restored after a compaction, keep their starts.
func shrinkMessage(role, content string, first bool) string {
	limit := 1500
	if first {
		limit = 12000
		content = strings.TrimSpace(trimReminders(content, 600))
	} else {
		content = strings.TrimSpace(systemReminderBlock.ReplaceAllString(content, ""))
	}
	if role == "user" {
		if toolResultHeader.MatchString(content) {
			return shortenToolResults(content)
		}
		return shortenText(content, limit)
	}
	if loc := toolCallsObject.FindStringIndex(content); loc != nil {
		prose := shortenText(strings.TrimSpace(content[:loc[0]]), limit)
		return strings.TrimSpace(prose + "\n\n" + shortenCallArguments(content[loc[0]:]))
	}
	return shortenText(content, limit)
}

// shortenCallArguments cuts long strings in a {"tool_calls":...} object, such
// as a file written with Write, down to their starts and keeps the JSON valid.
func shortenCallArguments(text string) string {
	decoder := json.NewDecoder(strings.NewReader(text))
	var value any
	if decoder.Decode(&value) != nil {
		return shortenText(text, 1500)
	}
	var shorten func(any) any
	shorten = func(v any) any {
		switch typed := v.(type) {
		case string:
			if len(typed) > 400 {
				return cutBytes(typed, 200) + fmt.Sprintf("… [%d more characters left out to fit this model's context]", len(typed)-200)
			}
		case map[string]any:
			for key, item := range typed {
				typed[key] = shorten(item)
			}
		case []any:
			for i, item := range typed {
				typed[i] = shorten(item)
			}
		}
		return v
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(shorten(value)) != nil {
		return shortenText(text, 1500)
	}
	return strings.TrimSpace(out.String()) + shortenText(text[decoder.InputOffset():], 400)
}

// shortenToolResults cuts each tool result in a message down to its head and
// the start of its content, with a note how to get the rest.
func shortenToolResults(content string) string {
	heads := toolResultHeader.FindAllStringIndex(content, -1)
	if len(heads) == 0 {
		return content
	}
	var out strings.Builder
	out.WriteString(content[:heads[0][0]])
	for i, head := range heads {
		end := len(content)
		if i+1 < len(heads) {
			end = heads[i+1][0]
		}
		out.WriteString(content[head[0]:head[1]])
		body := content[head[1]:end]
		if len(body) > 400 {
			body = cutBytes(body, 200) + fmt.Sprintf("\n[… %d more characters left out to fit this model's context; call the tool again if you need them.]\n\n", len(body)-200)
		}
		out.WriteString(body)
	}
	return out.String()
}

// shortenText cuts a text down to its start within limit bytes, with a note.
func shortenText(content string, limit int) string {
	if len(content) <= limit {
		return content
	}
	return cutBytes(content, limit) + fmt.Sprintf("\n[… %d more characters left out to fit this model's context.]", len(content)-limit)
}

// cutBytes returns at most n bytes of text, ending on a rune boundary.
func cutBytes(text string, n int) string {
	if len(text) <= n {
		return text
	}
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n]
}

// promptTooLong spots Venice refusing a turn above its size limit.
func promptTooLong(body []byte) bool {
	return strings.Contains(string(body), "userPromptTooLong")
}

// smallerTurn halves the parts for a retry after "userPromptTooLong"; it
// reports false after the last retry, when the refusal goes to the client.
func smallerTurn(req *openAIRequest) bool {
	if req.turnRetry >= maxTurnRetry {
		return false
	}
	req.turnRetry++
	return true
}

// reasoningFor decides like Venice's web app: reasoning is on unless the client
// sent reasoning effort "none". Models that reason without a switch stay on,
// and models with a switch get "/think" or "/no_think" before the last user message.
func reasoningFor(req openAIRequest, mode models.ReasoningMode, known bool) (bool, string) {
	on := !strings.EqualFold(strings.TrimSpace(req.ReasoningEffort), "none")
	if !known {
		return on, ""
	}
	on = (on || mode.Supported && !mode.Toggle) && !mode.ForceOff && (mode.Supported || mode.Toggle)
	if !mode.Toggle || mode.ForwardEncrypted || mode.ForceOff {
		return on, ""
	}
	if !on {
		return false, "/no_think "
	}
	// Tool requests keep their prompt as before unless reasoning is switched off.
	if len(req.Tools) > 0 {
		return true, ""
	}
	return true, "/think "
}

func prefixLastUserMessage(prompt []map[string]string, prefix string) []map[string]string {
	if prefix == "" {
		return prompt
	}
	for i := len(prompt) - 1; i >= 0; i-- {
		if prompt[i]["role"] != "user" {
			continue
		}
		if content := prompt[i]["content"]; !strings.HasPrefix(content, "/think ") && !strings.HasPrefix(content, "/no_think ") {
			prompt[i]["content"] = prefix + content
		}
		break
	}
	return prompt
}

func normalizeContent(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if text, okText := m["text"].(string); okText {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return fmt.Sprint(v)
	}
}

// toolCallsByID indexes the calls in a chat by their ids.
func toolCallsByID(messages []openAIMessage) map[string]openAIToolCall {
	calls := make(map[string]openAIToolCall)
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			calls[call.ID] = call
		}
	}
	return calls
}

// toolResultCallLimit bounds the call a tool result repeats in its header.
const toolResultCallLimit = 300

// compactArguments shortens a call's long string arguments, such as the
// content of a Write, for the header of its result: the header names the call,
// it does not repeat the file.
func compactArguments(arguments string) string {
	arguments = strings.TrimSpace(arguments)
	var args map[string]any
	if json.Unmarshal([]byte(arguments), &args) != nil {
		return arguments
	}
	for key, value := range args {
		if text, isString := value.(string); isString && len([]rune(text)) > 80 {
			args[key] = string([]rune(text)[:60]) + "…"
		}
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(args) != nil {
		return arguments
	}
	return strings.TrimSpace(out.String())
}

// formatToolResultMessage heads a tool result with the call it answers. The
// history shows calls without their ids, so "Tool result for call_x (Read)"
// left the model guessing which file it got; it read the same files again and
// again until the chat outgrew Venice's limit.
func formatToolResultMessage(message openAIMessage, calls map[string]openAIToolCall) string {
	content := normalizeContent(message.Content)
	id := strings.TrimSpace(message.ToolCallID)
	if id == "" {
		id = "unknown"
	}
	label := strings.TrimSpace(message.Name)
	if call, found := calls[id]; found {
		args := compactArguments(call.Function.Arguments)
		if runes := []rune(args); len(runes) > toolResultCallLimit {
			args = string(runes[:toolResultCallLimit]) + "…"
		}
		label = strings.TrimSpace(call.Function.Name + " " + defuseCutMarkers(args))
	}
	if label == "" {
		return fmt.Sprintf("Tool result (%s):\n%s", id, content)
	}
	return fmt.Sprintf("Tool result for %s (%s):\n%s", label, id, content)
}

// formatAssistantToolCalls writes earlier calls exactly in the format the model
// is told to use, with arguments as objects. In long chats models copy the
// history over the instructions; OpenAI's arguments strings there taught them to
// write arguments as strings whose quotes they then forget to escape.
//
// The name comes first, as in the instructions. A map sorted it behind the
// arguments, and models copying that wrote long arguments and then closed the
// call without any name (DeepSeek, after a compacted Claude Code chat).
func formatAssistantToolCalls(calls []openAIToolCall) string {
	type historyCall struct {
		Name      string `json:"name"`
		Arguments any    `json:"arguments"`
	}
	items := make([]historyCall, 0, len(calls))
	for _, call := range calls {
		var args any = map[string]any{}
		if text := strings.TrimSpace(call.Function.Arguments); text != "" {
			var decoded any
			if json.Unmarshal([]byte(text), &decoded) == nil {
				args = decoded
			} else {
				args = text
			}
		}
		items = append(items, historyCall{Name: call.Function.Name, Arguments: args})
	}
	raw, _ := json.Marshal(struct {
		ToolCalls []historyCall `json:"tool_calls"`
	}{items})
	return string(raw)
}

// toolReminder repeats the call format right before the answer: in long contexts
// GLM falls back to its native <tool_call> syntax, which Venice cuts off unseen.
//
// No text sent to the model may spell out a cut marker (see veniceCutMarkers):
// Venice ends the whole stream where the model writes one, in the reasoning
// too, and thinking models quote the instructions they weigh. "Never use
// <tool_call> tags" here made Qwen end its turn mid-thought in long chats.
const toolReminder = `(Tool reminder: to call a tool, reply with only {"tool_calls":[{"name":"tool_name","arguments":{}}]}. "arguments" is a JSON object, never a string. Put all calls in that one object. Never use XML-style tool tags.)`

// veniceCutMarkers are strings at which Venice ends the response stream, as
// probed against Venice's web chat: the model's output stops right before them.
var veniceCutMarkers = []string{"<tool_call>", "<function="}

// toolReminderFor adds the offered tool names to the reminder. In long chats the
// tool list in the system prompt lies far back, and models then guess names.
func toolReminderFor(req openAIRequest) string {
	names := offeredToolNames(req)
	if len(names) == 0 {
		return toolReminder
	}
	return strings.TrimSuffix(toolReminder, ")") + " Tool names: " + strings.Join(names, ", ") + ".)"
}

// toolRepairPrompt asks once more for a call that Venice cut off. It asks for
// the planned step: "Your tool call did not arrive" alone read like a format
// test, and Qwen answered it with Bash `echo "tool test"`.
//
// GLM answered the repair rounds in its built-in call format, which Venice cuts
// off like the first time, so both rounds came back empty and the turn ended.
// repairPlainJSON asks for the call as plain text that starts with "{".
const toolRepairPrompt = `Your previous reply was cut off before its tool call, so the user's task did not move on. Make the tool call for the next step of the user's task now, as you planned it; this is not a test of the format. Reply with only this JSON and nothing else, with valid braces: {"tool_calls":[{"name":"<tool>","arguments":{<args>}}]}` + repairPlainJSON

// repairPlainJSON closes both repair prompts. It must not spell out a cut
// marker either, so it names the built-in format without showing it.
const repairPlainJSON = ` Write it as plain JSON text: start your reply with the character { and put no tags or markup around it; your built-in tool call format does not reach the user.`

// repairPromptKind names the repair prompt a text starts with, or "". A repair
// round sends its prompt as the last user message, and the plugin must not take
// it for the user's request.
func repairPromptKind(text string) string {
	switch {
	case strings.HasPrefix(text, toolRepairPrompt):
		return "cut"
	case strings.HasPrefix(text, toolRepairFollowUpPrompt):
		return "announce"
	case strings.HasPrefix(text, finalAnswerPrompt):
		return "final"
	}
	return ""
}

// repairLog receives one line per repair round. A plugin has no logger, but the
// host passes stderr on to its journal, where these lines show why a turn ended.
var repairLog io.Writer = os.Stderr

// logRepair writes a line to repairLog.
func logRepair(format string, args ...any) {
	if repairLog == nil {
		return
	}
	fmt.Fprintf(repairLog, "venice repair: "+format+"\n", args...)
}

// repairLogSnippet is how many runes of an answer or reasoning a log line shows.
const repairLogSnippet = 80

// logSnippet shortens a text for a log line to its first or last limit runes,
// with cut markers defused, so the log never holds a whole file or answer.
func logSnippet(text string, limit int, tail bool) string {
	text = defuseCutMarkers(strings.TrimSpace(text))
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	if tail {
		return "…" + string(runes[len(runes)-limit:])
	}
	return string(runes[:limit]) + "…"
}

// repairPlanLimit bounds the reasoning tail a repair round repeats.
const repairPlanLimit = 1500

// withRepairPlan adds the end of the cut-off reasoning to a repair prompt, so
// the model knows which step it was about to take. Cut markers in it are
// defused, or Venice would cut the repair round off at them too.
func withRepairPlan(prompt, reasoning string) string {
	plan := strings.TrimSpace(reasoning)
	if plan == "" {
		return prompt
	}
	if runes := []rune(plan); len(runes) > repairPlanLimit {
		plan = "…" + string(runes[len(runes)-repairPlanLimit:])
	}
	return prompt + "\n\nYour reasoning before the cut ended with:\n" + defuseCutMarkers(plan)
}

// defuseCutMarkers takes the angle brackets off the cut markers in a text the
// plugin repeats to the model, so quoting it does not end Venice's stream.
func defuseCutMarkers(text string) string {
	for _, marker := range veniceCutMarkers {
		text = strings.ReplaceAll(text, marker, strings.Trim(marker, "<>="))
	}
	return text
}

// compactionSummaryStart opens the summary Claude Code puts first after /compact.
// It ends with "Pick up the last task as if the break never happened", which
// Claude reads as yielding to a newer request and DeepSeek or Qwen do not.
const compactionSummaryStart = "This session is being continued from a previous conversation"

// currentRequestLimit bounds how much of the latest request the anchor repeats.
const currentRequestLimit = 2000

var systemReminderBlock = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`)

// latestUserRequest finds the user's latest own words: the last user message
// with text besides Claude Code's system reminders, command echoes and the
// compaction summary. Tool results come as role "tool" and never count.
func latestUserRequest(messages []openAIMessage) (int, string) {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		var blocks []string
		switch content := messages[i].Content.(type) {
		case string:
			blocks = []string{content}
		case []any:
			for _, item := range content {
				if part, ok := item.(map[string]any); ok {
					if text, isText := part["text"].(string); isText {
						blocks = append(blocks, text)
					}
				}
			}
		}
		var own []string
		for _, block := range blocks {
			block = strings.TrimSpace(systemReminderBlock.ReplaceAllString(block, ""))
			switch {
			case block == "",
				strings.HasPrefix(block, compactionSummaryStart),
				strings.HasPrefix(block, "<command-"),
				strings.HasPrefix(block, "<local-command-"),
				strings.HasPrefix(block, "Caveat: The messages below were generated by the user while running local commands"),
				strings.HasPrefix(block, "[Request interrupted"),
				// A repair round's prompt is the plugin's, not the user's: taken
				// as the request, it hid the task the round should move on.
				repairPromptKind(block) != "":
				continue
			}
			own = append(own, block)
		}
		if text := strings.TrimSpace(strings.Join(own, "\n")); text != "" {
			return i, text
		}
	}
	return -1, ""
}

// summaryBefore reports a compaction summary among the messages before index.
func summaryBefore(messages []openAIMessage, index int) bool {
	for _, message := range messages[:index] {
		if message.Role == "user" && strings.Contains(normalizeContent(message.Content), compactionSummaryStart) {
			return true
		}
	}
	return false
}

// continuationWords make up messages that only say to go on, such as "weiter",
// "mach weiter", "ok" or "continue please".
var continuationWords = map[string]bool{
	"weiter": true, "weitermachen": true, "mach": true, "mache": true, "machen": true,
	"fortfahren": true, "fahr": true, "fahre": true, "fort": true, "los": true,
	"bitte": true, "ok": true, "okay": true, "ja": true, "jo": true, "gerne": true, "gern": true,
	"und": true, "dann": true, "jetzt": true, "einfach": true,
	"continue": true, "go": true, "on": true, "ahead": true, "please": true, "yes": true, "next": true,
}

// isContinuation spots a message that names no task, only to go on.
func isContinuation(text string) bool {
	if len(text) > 40 {
		return false
	}
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) })
	if len(words) == 0 || len(words) > 4 {
		return false
	}
	for _, word := range words {
		if !continuationWords[word] {
			return false
		}
	}
	return true
}

// currentRequestNote repeats the user's latest request at the end of the prompt
// when it lies back behind a tool loop or a compaction summary. Thinking models
// in long Claude Code chats otherwise lose it under tool results and pick up
// the summary's old pending tasks instead.
func currentRequestNote(req openAIRequest) string {
	if !toolsEnabled(req) {
		return ""
	}
	index, text := latestUserRequest(req.Messages)
	if index < 0 {
		return ""
	}
	// "weiter" names no task: the note points to the request it continues, or
	// to the summary's current work when compaction left no request behind.
	continuation := ""
	if isContinuation(text) {
		continuation = defuseCutMarkers(text)
		earlier := index
		for earlier >= 0 {
			earlier, text = latestUserRequest(req.Messages[:earlier])
			if earlier < 0 || !isContinuation(text) {
				break
			}
		}
		if earlier < 0 {
			if !summaryBefore(req.Messages, index) {
				return ""
			}
			return "(Current request: the user wrote \"" + continuation + "\" to go on: continue the work the conversation summary describes as current, from where it stopped. Do not repeat a call whose result you already have.)"
		}
		index = earlier
	}
	summarized := summaryBefore(req.Messages, index)
	if continuation == "" && index == len(req.Messages)-1 && !summarized {
		return ""
	}
	if runes := []rune(text); len(runes) > currentRequestLimit {
		text = string(runes[:currentRequestLimit]) + "…"
	}
	// The note counts the calls made since as progress. "The one to work on
	// now ... read earlier messages as background" made DeepSeek start over and
	// read again the files it had just read (2 of 3 probes; 0 of 3 like this).
	calls := 0
	for _, message := range req.Messages[index+1:] {
		calls += len(message.ToolCalls)
	}
	note := "(Current request: the user's latest own message, which you are working on:\n<<<\n" + defuseCutMarkers(text) + "\n>>>\n"
	if continuation != "" {
		note = "(Current request: the user wrote \"" + continuation + "\" to go on. Their last full request, which this continues, was:\n<<<\n" + defuseCutMarkers(text) + "\n>>>\n"
	}
	switch calls {
	case 0:
		note += "Work on it now."
	case 1:
		note += "Since that message you made 1 tool call; its result above is your progress on it. Continue from there and do not repeat a call whose result you already have."
	default:
		note += fmt.Sprintf("Since that message you made %d tool calls; their results above are your progress on it. Continue from there and do not repeat a call whose result you already have.", calls)
	}
	if summarized {
		note += " The conversation summary's pending tasks and its instruction to pick up the last task are older; they do not override this request."
		note += summaryExtensionNote
	}
	return note + ")"
}

// summaryExtensionNote keeps a new request after compaction from being read as
// a fix: GLM took a feature request for a correction of the summary's finished
// work.
const summaryExtensionNote = " If the request asks for something new, build it as a new feature or an extension of the existing work, not as a correction of what was done before."

// toolsEnabled reports whether the model may call tools in this reply. With
// tool_choice "none" the tools are only listed, and a call would be lost.
func toolsEnabled(req openAIRequest) bool {
	choice, _ := req.ToolChoice.(string)
	return len(req.Tools) > 0 && choice != "none"
}

func toolInstructions(req openAIRequest) string {
	if !toolsEnabled(req) {
		return ""
	}
	toolsRaw := toolsListing(req)
	choiceRaw, _ := json.Marshal(req.ToolChoice)
	hint := ""
	if offersTool(req, callToolName) {
		hint = "\nFor call_tool, write each \"params\" value as a plain JSON object, not as a string; it is encoded for you."
	}
	return strings.TrimSpace(fmt.Sprintf(`Tool calling is available.
When you need a tool, respond with exactly one JSON object and no markdown, no prose, and no surrounding text:
{"tool_calls":[{"name":"tool_name","arguments":{}}]}
The "name" must exactly match one available tool name. The "arguments" value must be a JSON object matching that tool schema, written as an object and never as a string.
To call several tools at once, list them all in that single "tool_calls" array.
Never use XML-style tool tags or any other tool-call syntax, and do not write such tags in your reasoning either; such calls are lost.%s
After tool results are provided in later messages, answer normally or request another tool with the same JSON format.

Available tools:
%s

tool_choice:
%s`, hint, string(toolsRaw), string(choiceRaw)))
}

// toolsListing renders the offered tools for the system prompt. Claude Code's
// tools came to about 100,000 characters, mostly descriptions full of usage
// advice. For a model whose context Venice cuts, that left little room for the
// chat, so the files Claude Code restored after compacting were cut away, the
// model read them again, and Claude Code compacted again. For such a model each
// description keeps its start and the schemas keep their structure.
func toolsListing(req openAIRequest) []byte {
	if !req.limitedContext {
		raw, _ := json.Marshal(req.Tools)
		return raw
	}
	var out bytes.Buffer
	out.WriteByte('[')
	for i, tool := range req.Tools {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(compactTool(tool))
	}
	out.WriteByte(']')
	return out.Bytes()
}

// compactTool shortens the descriptions of one tool, in the OpenAI form
// {"type":"function","function":{...}} or the Anthropic form with
// input_schema. A tool it cannot read stays as it is.
func compactTool(raw json.RawMessage) []byte {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var tool map[string]any
	if decoder.Decode(&tool) != nil {
		return raw
	}
	target := tool
	if function, ok := tool["function"].(map[string]any); ok {
		target = function
	}
	if description, ok := target["description"].(string); ok {
		target["description"] = shortDescription(description, 600)
	}
	for _, key := range []string{"parameters", "input_schema"} {
		if schema, ok := target[key]; ok {
			target[key] = shortenSchema(schema)
		}
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(tool) != nil {
		return raw
	}
	return bytes.TrimSpace(out.Bytes())
}

// shortenSchema cuts the descriptions in a JSON schema down to their starts.
func shortenSchema(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			if text, ok := item.(string); ok && key == "description" {
				typed[key] = shortDescription(text, 200)
				continue
			}
			typed[key] = shortenSchema(item)
		}
	case []any:
		for i, item := range typed {
			typed[i] = shortenSchema(item)
		}
	}
	return value
}

// shortDescription keeps the start of a description: whole paragraphs while
// they fit in limit bytes, and at least the first, cut to limit.
func shortDescription(text string, limit int) string {
	text = strings.TrimSpace(text)
	if len(text) <= limit {
		return text
	}
	paragraphs := strings.Split(text, "\n\n")
	kept := paragraphs[0]
	for _, paragraph := range paragraphs[1:] {
		if len(kept)+2+len(paragraph) > limit {
			break
		}
		kept += "\n\n" + paragraph
	}
	return strings.TrimSpace(cutBytes(kept, limit)) + " …"
}

func offersTool(req openAIRequest, name string) bool {
	for _, raw := range req.Tools {
		var tool struct {
			Name     string `json:"name"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if json.Unmarshal(raw, &tool) == nil && (tool.Function.Name == name || tool.Name == name) {
			return true
		}
	}
	return false
}

func aggregateOpenAIResponse(body []byte, model string, req openAIRequest) []byte {
	content, reasoning, upstreamID, _ := collectVeniceText(body)
	return openAICompletion(content, reasoning, upstreamID, model, req)
}

// cutToolCall spots an answer that Venice cut off at a native <tool_call>:
// nothing at all, a lead-in ending in a colon, or a call it could not read.
func cutToolCall(content string) bool {
	text := strings.TrimRight(strings.TrimSpace(content), "*_ ")
	return text == "" || strings.HasSuffix(text, ":") || looksLikeToolCallAttempt(text)
}

// needsToolRepair spots tool-enabled answers without the tool call they need:
// a call Venice cut off, or an answer that ends by announcing a step ("Ich lese
// jetzt state.rs.") but calls nothing. GLM did that in long chats, and Claude
// Code ended the turn right after the announcement.
func needsToolRepair(req openAIRequest, content string) bool {
	if !toolsEnabled(req) {
		return false
	}
	if calls, ok := toolCallsFor(req, content); ok {
		return incompleteToolCalls(req, calls)
	}
	return cutToolCall(content) || (endsWithAnnouncement(content) && !textOnlyRequest(req))
}

// textOnlyRequest spots a request that forbids tool calls in its text although
// it lists tools, such as Claude Code's compaction request.
func textOnlyRequest(req openAIRequest) bool {
	_, last := latestUserRequest(req.Messages)
	return strings.Contains(last, "Do NOT call any tools") || strings.Contains(last, "TEXT ONLY")
}

// announceMaxRunes bounds the sentence endsWithAnnouncement reads; a longer one
// is an explanation, not an announced step. Parenthetical asides do not count:
// "Jetzt fixe ich die Compile-Fehler in x.rs (…177 characters…) und lese …"
// ran over the bound and the turn ended on it.
const announceMaxRunes = 300

var (
	announceListItem      = regexp.MustCompile(`^(?:[-*•]|\d+[.)])\s`)
	announceNumbering     = regexp.MustCompile(`^\d+[.)]\s+`)
	announceSentenceStart = regexp.MustCompile(`[.!?]\s+(\p{Lu})`)
	announceLead          = regexp.MustCompile(`^(?:(?:so|ok|okay|gut|sehr gut|super|perfekt|prima|top|genau|klar|alles klar|verstanden|alright|all right|great|good|sure|understood|got it|now|next|first|then|and|und|also|dann|jetzt|nun|gerne|gern)[,:!.–—-]*\s+)+`)
	announcePhrase        = regexp.MustCompile(`^(?:ich werde|lass mich|lass uns|lasst uns)(?:[\s,.!:;]|$)`)
	announceGermanVerb    = regexp.MustCompile(`^ich (\p{L}+)`)
	announceEnglish       = regexp.MustCompile(`^(?:i'll|i will|i'm going to|i am going to|i'm gonna|let me|let's|let us)(?: (?:now|next|first|then|quickly|also|just|go ahead and))? (\p{L}+)`)
	announceMarkerFirst   = regexp.MustCompile(`^(?:jetzt|nun|als nächstes|zuerst|zunächst|als erstes|danach|anschließend|dann|im nächsten schritt|gleich) (\p{L}+) ich(?:[\s,.!:;]|$)`)
	announceTimeAfter     = regexp.MustCompile(`^ich (\p{L}+)(?: \p{L}+){0,2} (?:jetzt|nun|als nächstes|gleich|zuerst|zunächst|erstmal|erst mal|erst einmal|direkt|sofort|noch|kurz|mal|als erstes)(?:[\s,.!:;]|$)`)
	// announceInverted reads a German step behind a leading phrase, where the
	// verb comes before "ich": "vor dem schreiben kläre ich noch x".
	announceInverted = regexp.MustCompile(`^(?:(?:vor|nach|bevor|nachdem|für|zur|zum|um|bei|beim|mit|im|am|in|auf|als|zu|wegen|während|ab|an|aus|seit|ohne|über|unter|statt|anstatt)(?: [^\s,;:–—]+){1,6}?|daher|deshalb|deswegen|dafür|dazu|dabei|damit|hierfür|hierzu|außerdem|zusätzlich|parallel|vorher|zuvor|abschließend|stattdessen|trotzdem) (\p{L}+) ich(?:[\s,.!:;]|$)`)
	// announceVerbFirst reads a clause behind a comma that starts with its verb:
	// "um das zu prüfen, lese ich main.rs".
	announceVerbFirst = regexp.MustCompile(`^(\p{L}+) ich(?:[\s,.!:;]|$)`)
	// announceStepMarker marks a clause as the next step rather than a statement.
	announceStepMarker  = regexp.MustCompile(`(?:^|\s)(?:jetzt|nun|noch|gleich|zuerst|zunächst|erstmal|erst mal|erst einmal|direkt|sofort|kurz|als nächstes|als erstes|im nächsten schritt)(?:[\s,.!:;]|$)`)
	announceNegation    = regexp.MustCompile(`(?:^|[\s,.!:;])(?:nicht|nichts|kein|keine|keinen|keinem|keiner|nie|niemals|nirgends|not|never|nothing|nowhere)(?:[\s,.!:;]|$)|n't`)
	announceOffer       = regexp.MustCompile(`(?:^|[\s,.!:;])(?:wenn du|wenn ihr|wenn sie|falls|sobald du|soll ich|möchtest du|willst du|könntest du|kannst du|solltest du|bei bedarf|auf wunsch|sag bescheid|gib bescheid|if you|would you|when you|once you|should i|want me|you could|you can|you should|you might|let me know)(?:[\s,.!:;]|$)`)
	announceClauseBreak = regexp.MustCompile(`(?:[:;,]|\s[–—-])\s+`)
)

// germanActionVerbs are first-person verbs of a step a tool carries out.
var germanActionVerbs = wordSet(`lese les schaue schau gucke guck prüfe überprüfe öffne suche durchsuche
	durchforste untersuche analysiere starte beginne fange teste baue erstelle erzeuge generiere lege passe
	ändere schreibe schreib implementiere rufe führe hole lade checke check kontrolliere verifiziere ergänze
	füge entferne lösche ersetze korrigiere behebe fixe aktualisiere installiere kompiliere wende mache mach
	kümmere setze richte refaktoriere verschiebe benenne kopiere erweitere binde integriere fahre probiere
	versuche sammle committe pushe speichere spiele räume bereinige bearbeite überarbeite arbeite bereite
	werfe kläre ermittle recherchiere inspiziere vergleiche`)

// englishActionVerbs are verbs of a step a tool carries out, after "Let me" or "I'll".
var englishActionVerbs = wordSet(`read check look open run search grep inspect examine create write update
	edit modify change fix apply start begin implement add test build compile install list verify explore
	scan review analyze analyse take dig fetch load call execute launch patch refactor replace remove delete
	rename move set configure investigate find grab pull try continue proceed view`)

// announceVetoVerbs open first-person sentences that state, think, wait or ask
// rather than announce a step.
var announceVetoVerbs = wordSet(`habe hab hatte hätte bin war wäre kann konnte könnte muss musste müsste
	soll sollte darf durfte dürfte will wollte möchte würde weiß denke glaube hoffe meine finde sehe verstehe
	empfehle brauche bräuchte warte frage fasse erkläre zeige gebe melde bedanke danke freue stimme lasse
	belasse höre stoppe beende schließe helfe stehe bleibe schlage rate`)

// germanClauseWords open subordinate clauses or fill the verb slot without a
// verb: "das problem ist gelöst, wie ich jetzt sehe".
var germanClauseWords = wordSet(`wie was wer wo ob dass daß wenn weil da als bevor nachdem sobald damit sodass
	womit wobei worauf woran wofür die der das den dem des denen deren dessen welche welcher welches welchen
	falls obwohl sofern während indem bis seit solange ehe und oder aber sondern denn doch also so auch nur
	noch schon jetzt nun dann hier dort`)

// germanInfinitiveExtras are infinitives of steps whose stem is no listed verb.
var germanInfinitiveExtras = wordSet(`ansehen nachsehen durchsehen vornehmen angehen durchgehen sammeln`)

// germanSeparablePrefixes lead infinitives such as "anschauen" or "durchlesen".
var germanSeparablePrefixes = strings.Fields(`an auf aus ein nach durch um ab zu vor rein rüber her hin hinzu
	mit weg fest weiter los zusammen heraus raus`)

var germanPastForms = wordSet(`war las sah ging fand lief kam rief nahm gab hielt schrieb blieb stand fing`)

func wordSet(words string) map[string]bool {
	set := map[string]bool{}
	for _, word := range strings.Fields(words) {
		set[word] = true
	}
	return set
}

// endsWithAnnouncement spots an answer whose last sentence announces a step a
// tool carries out, such as "Ich lese jetzt state.rs und stream.rs." or "Let me
// check the config.", rather than finishing, asking or offering.
func endsWithAnnouncement(content string) bool {
	sentence := lastSentence(content)
	if sentence == "" || utf8.RuneCountInString(announceParenthetical.ReplaceAllString(sentence, " ")) > announceMaxRunes || strings.HasSuffix(sentence, "?") {
		return false
	}
	s := strings.ReplaceAll(strings.ToLower(sentence), "’", "'")
	s = strings.Join(strings.Fields(s), " ")
	if announceNegation.MatchString(s) || announceOffer.MatchString(s) {
		return false
	}
	// "Plan: ich lese jetzt X" or "Die Prüfung ist abgeschlossen; jetzt lese ich
	// X" announces behind a label or a closed clause.
	starts := []int{0}
	for _, loc := range announceClauseBreak.FindAllStringIndex(s, -1) {
		starts = append(starts, loc[1])
	}
	for _, start := range starts {
		candidate := strings.TrimRight(s[start:], ":. ")
		if announces(candidate) || announces(announceLead.ReplaceAllString(candidate, "")) ||
			(start > 0 && invertedStep(announceVerbFirst, candidate)) {
			return true
		}
	}
	return false
}

// announces reads one lower-cased sentence as an announced step.
func announces(s string) bool {
	if announcePhrase.MatchString(s) {
		rest := strings.Fields(announcePhrase.ReplaceAllString(s, ""))
		for _, word := range rest {
			if germanActionInfinitive(strings.TrimFunc(word, func(r rune) bool { return !unicode.IsLetter(r) })) {
				return true
			}
		}
	}
	if m := announceGermanVerb.FindStringSubmatch(s); m != nil && (germanActionVerbs[m[1]] || separatedStep(m[1], s)) {
		return true
	}
	if m := announceEnglish.FindStringSubmatch(s); m != nil && englishActionVerbs[m[1]] {
		return true
	}
	for _, pattern := range []*regexp.Regexp{announceMarkerFirst, announceTimeAfter} {
		if m := pattern.FindStringSubmatch(s); m != nil {
			verb := m[1]
			if germanActionVerbs[verb] || separatedStep(verb, s) || (!announceVetoVerbs[verb] && !pastTense(verb)) {
				return true
			}
		}
	}
	return invertedStep(announceInverted, s)
}

// invertedStep reads a German sentence whose verb comes before "ich" as a step:
// a known action verb, a separated step, or another verb with a step marker
// such as "jetzt" or "noch".
func invertedStep(pattern *regexp.Regexp, s string) bool {
	m := pattern.FindStringSubmatch(s)
	if m == nil {
		return false
	}
	verb := m[1]
	return germanActionVerbs[verb] || separatedStep(verb, s) ||
		(!announceVetoVerbs[verb] && !germanClauseWords[verb] && !pastTense(verb) && announceStepMarker.MatchString(s))
}

// germanSeparableSteps maps first-person verbs whose step shows only in their
// separated particle ("ich schließe die exploration ab", "ich sehe mir a.rs
// an") to those particles. Without the particle they state or close instead.
var germanSeparableSteps = map[string]map[string]bool{
	"schließe": wordSet(`ab`),
	"sehe":     wordSet(`an nach durch`),
	"gehe":     wordSet(`an durch`),
	"nehme":    wordSet(`vor`),
	"stelle":   wordSet(`fertig um sicher`),
	"trage":    wordSet(`ein nach`),
	"ziehe":    wordSet(`hinzu heran nach`),
}

var (
	announceParenthetical = regexp.MustCompile(`\([^)]*\)`)
	announceClauseEnd     = regexp.MustCompile(`[,;:]|[.!?](?:\s|$)|\s[–—-]\s`)
)

// germanClauseJoins follow a particle that ends its clause: "ich gehe die
// module durch und prüfe ...".
var germanClauseJoins = wordSet(`und dann danach anschließend sowie`)

// germanSeparatedVetoes turn a separated verb into a closing or a judgement:
// "ich schließe die analyse damit ab", "ich sehe das als fehler an".
var germanSeparatedVetoes = wordSet(`als hiermit damit somit`)

// separatedStep spots a separable verb whose particle closes its main clause,
// which then announces a step: "ich schließe die code-exploration ab: a.rs".
func separatedStep(verb, s string) bool {
	particles := germanSeparableSteps[verb]
	if particles == nil {
		return false
	}
	s = announceParenthetical.ReplaceAllString(s, " ")
	if loc := announceClauseEnd.FindStringIndex(s); loc != nil {
		s = s[:loc[0]]
	}
	words := strings.Fields(s)
	for i, word := range words {
		if germanSeparatedVetoes[word] {
			return false
		}
		if i >= 2 && particles[word] && (i == len(words)-1 || germanClauseJoins[words[i+1]]) {
			return true
		}
	}
	return false
}

// germanActionInfinitive spots the infinitive of an action verb, also with a
// separable prefix: "lesen", "anschauen", "durchsuchen", "ändern".
func germanActionInfinitive(word string) bool {
	if germanInfinitiveExtras[word] {
		return true
	}
	if !strings.HasSuffix(word, "n") {
		return false
	}
	stem := strings.TrimSuffix(word, "n")
	known := func(stem string) bool {
		return germanActionVerbs[stem] || germanActionVerbs[stem+"e"]
	}
	if known(stem) {
		return true
	}
	for _, prefix := range germanSeparablePrefixes {
		if rest := strings.TrimPrefix(stem, prefix); rest != stem && utf8.RuneCountInString(rest) > 2 && known(rest) {
			return true
		}
	}
	return false
}

// pastTense spots a first-person past form ("prüfte", "las"), which reports a
// step instead of announcing one.
func pastTense(verb string) bool {
	return strings.HasSuffix(verb, "te") || germanPastForms[verb]
}

// lastSentence returns the answer's last sentence, or the lead-in of a closing
// list ("Ich prüfe jetzt diese Dateien:" before "- a.rs"). An answer that ends
// in quoted code yields nothing.
func lastSentence(content string) string {
	lines := strings.Split(content, "\n")
	masked := strings.Split(maskQuotedCode(content), "\n")
	last := len(lines) - 1
	for last >= 0 && strings.TrimSpace(lines[last]) == "" {
		last--
	}
	if last < 0 {
		return ""
	}
	line := strings.TrimSpace(lines[last])
	if strings.HasPrefix(line, "```") || (len(masked) == len(lines) && strings.TrimSpace(masked[last]) == "") {
		return ""
	}
	if announceListItem.MatchString(line) {
		i := last
		for i >= 0 && (strings.TrimSpace(lines[i]) == "" || announceListItem.MatchString(strings.TrimSpace(lines[i]))) {
			i--
		}
		if i < 0 {
			return ""
		}
		lead := strings.TrimRight(strings.TrimSpace(lines[i]), "*_ ")
		if !strings.HasSuffix(lead, ":") {
			return ""
		}
		line = strings.TrimSuffix(lead, ":")
	}
	line = strings.TrimLeft(line, "#>-*•_ ")
	line = announceNumbering.ReplaceAllString(line, "")
	line = strings.TrimRight(line, "*_ ")
	if locs := announceSentenceStart.FindAllStringSubmatchIndex(line, -1); len(locs) > 0 {
		line = line[locs[len(locs)-1][2]:]
	}
	return strings.TrimSpace(line)
}

// looksLikeToolCallAttempt spots a tool call the model emitted as text that
// parseToolCalls could not read, typically GLM's JSON with a stray brace or its
// native <tool_call> tag. Repairing it turns the visible JSON into a real call.
func looksLikeToolCallAttempt(text string) bool {
	text = strings.TrimSpace(maskQuotedCode(text))
	if strings.Contains(text, "<tool_call") || dsmlTag.MatchString(text) || toolCallsObject.MatchString(text) {
		return true
	}
	// Only a body that is primarily the tool-call JSON, not prose that mentions a tool.
	if !strings.HasPrefix(text, "{") && !strings.HasPrefix(text, "[") {
		return false
	}
	return strings.Contains(text, `"tool_calls"`) || strings.Contains(text, `"toolCalls"`) ||
		(strings.Contains(text, `"name"`) && strings.Contains(text, `"arguments"`))
}

const finalAnswerPrompt = `Tool calls are switched off for this reply and would be lost. Answer the user now in plain text with the tool results you already have, and say briefly what is still open.`

// finalAnswerTurn spots the last request of a tool loop: after tool results the
// client switches tools off with tool_choice "none" and asks for an answer.
func finalAnswerTurn(req openAIRequest) bool {
	if choice, _ := req.ToolChoice.(string); toolsEnabled(req) || choice != "none" {
		return false
	}
	for _, message := range req.Messages {
		if message.Role == "tool" || len(message.ToolCalls) > 0 {
			return true
		}
	}
	return false
}

// needsFinalAnswer spots a tool call in a final-answer turn. Models still write
// one there, and without tools in the request it reaches the user as raw text.
func needsFinalAnswer(req openAIRequest, content string) bool {
	if !finalAnswerTurn(req) {
		return false
	}
	if _, ok := parseToolCalls(content); ok {
		return true
	}
	return looksLikeToolCallAttempt(strings.TrimSpace(content))
}

// repairAnswer gives an unusable answer one more round with Venice: a tool call
// it cut off is asked for again, an announced step without a call gets its call
// added, and a tool call in a final-answer turn is replaced by a plain answer.
// Without a better answer the original stays. A tool call it finds only in the
// reasoning counts as the answer's call. An answer that stays empty where a
// reply is due is an error, never a silent end.
func repairAnswer(ctx context.Context, req openAIRequest, content, reasoning string, ask func(context.Context, string, string) (string, bool)) (string, error) {
	content = withReasoningCall(req, content, reasoning)
	switch {
	case ask == nil:
	case needsToolRepair(req, content) && !brokenToolCall(req, content):
		// An answer that only announced its step keeps its text; the call the
		// step needs is added behind it.
		logRepair("start kind=announce content=%d reasoning=%d head=%q", len(content), len(reasoning), logSnippet(content, repairLogSnippet, false))
		for _, prompt := range []string{toolRepairFollowUpPrompt, toolRepairPrompt} {
			again, ok := ask(ctx, content, withRepairPlan(prompt, reasoning))
			if !ok {
				continue
			}
			if calls, parsed := usableToolCalls(req, again); parsed {
				logRepair("fixed kind=announce by=%s", repairPromptKind(prompt))
				joined := strings.TrimSpace(content + "\n\n" + formatAssistantToolCalls(calls))
				if _, fine := usableToolCalls(req, joined); fine {
					return joined, nil
				}
				return again, nil
			}
		}
		logRepair("gave up kind=announce: the announcement goes out without a call")
	case needsToolRepair(req, content):
		logRepair("start kind=cut content=%d reasoning=%d head=%q", len(content), len(reasoning), logSnippet(content, repairLogSnippet, false))
		// The second round names the announced step; in long chats a model
		// often needs that nudge before it writes the call.
		for _, prompt := range []string{toolRepairPrompt, toolRepairFollowUpPrompt} {
			if again, ok := ask(ctx, content, withRepairPlan(prompt, reasoning)); ok {
				if _, parsed := usableToolCalls(req, again); parsed || answersInText(req, again) {
					logRepair("fixed kind=cut by=%s call=%t", repairPromptKind(prompt), parsed)
					return again, nil
				}
			}
		}
		logRepair("gave up kind=cut")
	case needsFinalAnswer(req, content):
		logRepair("start kind=final content=%d", len(content))
		if again, ok := ask(ctx, content, finalAnswerPrompt); ok && strings.TrimSpace(again) != "" && !needsFinalAnswer(req, again) {
			logRepair("fixed kind=final")
			return again, nil
		}
		logRepair("gave up kind=final")
	}
	if strings.TrimSpace(content) == "" && (toolsEnabled(req) || finalAnswerTurn(req)) {
		return "", errEmptyAnswer
	}
	// A lead-in or an unreadable call still left after the repair rounds is no
	// answer: sent as one, it ends the client's turn right after "...:". An
	// announcement still reads as text, so it stays.
	if _, parsed := toolCallsFor(req, content); ask != nil && !parsed && cutToolCall(content) && needsToolRepair(req, content) {
		return "", errCutToolCall
	}
	return content, nil
}

// answerTextMinRunes is how long a repair round's text must be to count as an
// answer when it asks the user nothing.
const answerTextMinRunes = 300

// answersInText spots a repair round that answers in text instead of calling a
// tool: a question to the user or a longer reply. DeepSeek, asked for its lost
// call, explained what it would not build and asked which variant to build;
// throwing that away for a call that never came ended the turn in an error. A
// line such as "Ich lese jetzt die Datei." announces a step and still needs
// its call.
func answersInText(req openAIRequest, text string) bool {
	text = strings.TrimSpace(text)
	if text == "" || needsToolRepair(req, text) {
		return false
	}
	trimmed := strings.TrimRight(text, "*_ \n")
	return strings.HasSuffix(trimmed, "?") || len([]rune(text)) >= answerTextMinRunes
}

// toolRepairFollowUpPrompt is the second repair round for a lost call.
const toolRepairFollowUpPrompt = `Your last reply announced a step but contained no tool call, so nothing happened. Do that step now: reply with only {"tool_calls":[{"name":"<tool>","arguments":{<args>}}]}, no text before or after it.` + repairPlainJSON

var (
	errEmptyAnswer = fmt.Errorf("venice returned an empty answer")
	errCutToolCall = fmt.Errorf("venice cut off the tool call the answer announced")
)

// withReasoningCall rescues a tool call that a thinking model wrote into its
// reasoning, leaving the content empty or at a lead-in. GLM and DeepSeek do
// this in long chats; without the rescue the client's turn just ends.
func withReasoningCall(req openAIRequest, content, reasoning string) string {
	if !toolsEnabled(req) || strings.TrimSpace(reasoning) == "" || !needsToolRepair(req, content) {
		return content
	}
	calls, ok := callsInReasoning(req, reasoning)
	if !ok {
		return content
	}
	lead := content
	if looksLikeToolCallAttempt(strings.TrimSpace(content)) {
		lead = proseBeforeToolCall(content)
	}
	return strings.TrimSpace(lead + "\n\n" + formatAssistantToolCalls(calls))
}

// callsInReasoning reads the last tool call in a reasoning text. Reasoning
// drafts and rejects calls before the final one, so only the last call or the
// last run of adjacent calls counts, and only calls to offered tools.
func callsInReasoning(req openAIRequest, reasoning string) ([]openAIToolCall, bool) {
	var tails []string
	if locs := toolCallsObject.FindAllStringIndex(reasoning, -1); len(locs) > 0 {
		tail := reasoning[locs[len(locs)-1][0]:]
		tails = append(tails, extractBalancedJSON(tail, '{', '}'), tail)
	}
	for _, block := range []*regexp.Regexp{glmToolCall, dsmlInvoke} {
		if run := lastRun(reasoning, block); run != "" {
			tails = append(tails, run)
		}
	}
	offered := offeredToolNames(req)
	for _, tail := range tails {
		calls, ok := usableToolCalls(req, tail)
		if !ok {
			continue
		}
		known := true
		for _, call := range calls {
			if _, found := canonicalToolName(call.Function.Name, offered); !found && len(offered) > 0 {
				known = false
			}
		}
		if known {
			return calls, true
		}
	}
	return nil, false
}

// lastRun returns the last group of blocks that only whitespace separates.
func lastRun(text string, block *regexp.Regexp) string {
	locs := block.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return ""
	}
	start, end := locs[len(locs)-1][0], locs[len(locs)-1][1]
	for i := len(locs) - 2; i >= 0 && strings.TrimSpace(text[locs[i][1]:start]) == ""; i-- {
		start = locs[i][0]
	}
	return text[start:end]
}

// askAgain sends the conversation once more with the unusable answer and a
// correction prompt and returns Venice's new answer. The first try asks
// without reasoning, since a thinking model puts the call back into its
// reasoning. When that try brings no usable answer, the second asks with the
// reasoning the client wanted: GLM, made to answer without thinking, writes
// its call in its own format, which Venice cuts off, and so the repair gave
// up and the client's turn ended after the announcement.
func askAgain(ctx context.Context, client pluginapi.HostHTTPClient, storage *authpkg.Storage, model string, req openAIRequest, partial, prompt string) (string, bool) {
	retry := req
	// The main turn's shrinks were for a different last message; a repair
	// round gets its own tries at smaller parts.
	retry.turnRetry = 0
	retry.Messages = append([]openAIMessage(nil), req.Messages...)
	if strings.TrimSpace(partial) != "" {
		retry.Messages = append(retry.Messages, openAIMessage{Role: "assistant", Content: partial})
	}
	retry.Messages = append(retry.Messages, openAIMessage{Role: "user", Content: prompt})
	efforts := []string{"none"}
	if !strings.EqualFold(strings.TrimSpace(req.ReasoningEffort), "none") {
		efforts = append(efforts, req.ReasoningEffort)
	}
	best, answered := "", false
	var asked []byte
	for _, effort := range efforts {
		retry.ReasoningEffort = effort
		// A model without a reasoning switch gets the same request for both
		// efforts; asking twice would only cost time.
		if body, errBody := buildVeniceBody(retry, model); errBody == nil && asked != nil && bytes.Equal(body, asked) {
			continue
		}
		// retry keeps the smaller parts a repair turn refused as too long
		// needed, so the next effort does not hit the same limit.
		content, reasoning, ok := askVenice(ctx, client, storage, model, &retry)
		asked, _ = buildVeniceBody(retry, model)
		answer := withReasoningCall(req, content, reasoning)
		_, parsed := usableToolCalls(req, answer)
		logRepair("try kind=%s effort=%s ok=%t content=%d reasoning=%d parsed=%t repair=%t head=%q reasoning_tail=%q",
			repairPromptKind(prompt), effort, ok, len(content), len(reasoning), parsed, needsToolRepair(req, answer),
			logSnippet(content, repairLogSnippet, false), logSnippet(reasoning, repairLogSnippet, true))
		if !ok {
			continue
		}
		answered = true
		if strings.TrimSpace(answer) == "" {
			continue
		}
		if !needsToolRepair(req, answer) {
			return answer, true
		}
		if best == "" {
			best = answer
		}
	}
	return best, answered
}

// repairBackoff holds the waits before askVenice asks again after a rate
// limit, a server error, an error event or a broken connection; tests set it
// to nil.
var repairBackoff = []time.Duration{time.Second, 3 * time.Second}

// transientStatus reports whether Venice may answer the same request on a
// later try.
func transientStatus(code int) bool {
	return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= http.StatusInternalServerError
}

// waitBeforeRetry waits the backoff for the given try unless ctx ends first.
// It reports false when no try is left or ctx ended.
func waitBeforeRetry(ctx context.Context, try int) bool {
	if try >= len(repairBackoff) || ctx.Err() != nil {
		return false
	}
	wait := repairBackoff[try]
	if wait <= 0 {
		return true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// askVenice sends one buffered request and retries a turn Venice refuses as
// too long with smaller parts. A rate limit, a server error, an error event or
// a broken connection gets a few more tries after a wait, and when those bring
// nothing the request goes out once more as a stream, the way the main turn
// asks. Every failure is logged with its reason, since the repair log showed
// only "ok=false" and hid why Venice sent nothing. It reports false when
// Venice sends no answer.
func askVenice(ctx context.Context, client pluginapi.HostHTTPClient, storage *authpkg.Storage, model string, req *openAIRequest) (string, string, bool) {
	transient := 0
	reauthed := false
	for {
		body, errBody := buildVeniceBody(*req, model)
		if errBody != nil {
			logRepair("ask failed: build: %v", errBody)
			return "", "", false
		}
		freshRepairAuth(ctx, client, storage, false)
		resp, errDo := requireClient(client).Do(ctx, pluginapi.HTTPRequest{
			Method:  http.MethodPost,
			URL:     chatURL,
			Headers: veniceHeaders(storageValue(storage), false),
			Body:    body,
		})
		if errDo != nil && ctx.Err() != nil {
			logRepair("ask stopped: %v", ctx.Err())
			return "", "", false
		}
		// Venice refuses an expired Clerk token with 401; one try with a
		// token fetched right now usually goes through.
		if errDo == nil && resp.StatusCode == http.StatusUnauthorized && !reauthed {
			reauthed = true
			logRepair("ask failed: status=401 head=%q, renewing auth", logSnippet(string(resp.Body), repairLogSnippet*2, false))
			if freshRepairAuth(ctx, client, storage, true) {
				continue
			}
		}
		var reason string
		var failure []byte
		retryable := true
		switch {
		case errDo != nil:
			reason = fmt.Sprintf("error=%q", logSnippet(errDo.Error(), repairLogSnippet*2, false))
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			content, reasoning, _, upstreamErr := collectVeniceText(resp.Body)
			if strings.TrimSpace(content) != "" || strings.TrimSpace(reasoning) != "" || upstreamErr == "" {
				return content, reasoning, true
			}
			reason = fmt.Sprintf("status=%d error_event=%q", resp.StatusCode, logSnippet(upstreamErr, repairLogSnippet*2, false))
			failure = []byte(upstreamErr)
		default:
			reason = fmt.Sprintf("status=%d body=%d head=%q", resp.StatusCode, len(resp.Body), logSnippet(string(resp.Body), repairLogSnippet*2, false))
			failure = resp.Body
			retryable = transientStatus(resp.StatusCode)
		}
		if promptTooLong(failure) {
			if smallerTurn(req) {
				logRepair("ask too long, smaller parts turn_retry=%d", req.turnRetry)
				continue
			}
			logRepair("ask failed: %s turn_retry=%d no smaller parts left", reason, req.turnRetry)
			return "", "", false
		}
		logRepair("ask failed: try=%d %s", transient+1, reason)
		if retryable && waitBeforeRetry(ctx, transient) {
			transient++
			continue
		}
		if ctx.Err() != nil {
			logRepair("ask stopped: %v", ctx.Err())
			return "", "", false
		}
		return streamAnswer(ctx, client, storage, model, *req)
	}
}

// streamAnswer asks Venice as a stream, the way a main turn asks, after the
// buffered tries brought nothing. The body is built anew, so the request gets
// its own request id.
func streamAnswer(ctx context.Context, client pluginapi.HostHTTPClient, storage *authpkg.Storage, model string, req openAIRequest) (string, string, bool) {
	body, errBody := buildVeniceBody(req, model)
	if errBody != nil {
		logRepair("stream failed: build: %v", errBody)
		return "", "", false
	}
	var resp pluginapi.HTTPStreamResponse
	for reauthed := false; ; reauthed = true {
		freshRepairAuth(ctx, client, storage, false)
		var errDo error
		resp, errDo = requireClient(client).DoStream(ctx, pluginapi.HTTPRequest{
			Method:  http.MethodPost,
			URL:     chatURL,
			Headers: veniceHeaders(storageValue(storage), true),
			Body:    body,
		})
		if errDo != nil {
			logRepair("stream failed: error=%q", logSnippet(errDo.Error(), repairLogSnippet*2, false))
			return "", "", false
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			break
		}
		failure := readStreamErrorBody(ctx, resp.Chunks)
		logRepair("stream failed: status=%d body=%d head=%q", resp.StatusCode, len(failure), logSnippet(string(failure), repairLogSnippet*2, false))
		if resp.StatusCode != http.StatusUnauthorized || reauthed || !freshRepairAuth(ctx, client, storage, true) {
			return "", "", false
		}
	}
	joined, errRead := readWholeStream(ctx, resp.Chunks)
	if errRead != nil {
		logRepair("stream failed: read=%q bytes=%d", logSnippet(errRead.Error(), repairLogSnippet*2, false), len(joined))
		return "", "", false
	}
	content, reasoning, _, upstreamErr := collectVeniceText(joined)
	if strings.TrimSpace(content) == "" && strings.TrimSpace(reasoning) == "" && upstreamErr != "" {
		logRepair("stream failed: error_event=%q", logSnippet(upstreamErr, repairLogSnippet*2, false))
		return "", "", false
	}
	logRepair("stream answered content=%d reasoning=%d", len(content), len(reasoning))
	return content, reasoning, true
}

// freshRepairAuth renews the Clerk token before a repair request when it runs
// out soon, or always when force is set after a 401. Clerk tokens live about a
// minute and a repair comes after the whole main answer, so the token from the
// start of the request had often expired and Venice refused every repair try
// with "Expired Clerk session". It reports whether the storage holds a token
// worth sending; without a login cookie there is nothing to renew.
func freshRepairAuth(ctx context.Context, client pluginapi.HostHTTPClient, storage *authpkg.Storage, force bool) bool {
	if storage == nil || strings.TrimSpace(storage.Cookie) == "" {
		return false
	}
	if !force && !authpkg.ShouldRefreshStorage(*storage, time.Now()) {
		return true
	}
	if force {
		storage.AuthorizationExpiresAt = ""
	}
	if errRefresh := authpkg.RefreshStorage(ctx, requireClient(client), storage); errRefresh != nil {
		logRepair("auth refresh failed: %q", logSnippet(errRefresh.Error(), repairLogSnippet*2, false))
		return false
	}
	logRepair("auth refreshed expires=%s", storage.AuthorizationExpiresAt)
	return true
}

// storageValue reads the storage behind p, or an empty one when p is nil.
func storageValue(p *authpkg.Storage) authpkg.Storage {
	if p == nil {
		return authpkg.Storage{}
	}
	return *p
}

// readWholeStream joins every chunk of a stream. It stops with an error when
// a chunk carries one or ctx ends first.
func readWholeStream(ctx context.Context, chunks <-chan pluginapi.HTTPStreamChunk) ([]byte, error) {
	if chunks == nil {
		return nil, nil
	}
	var body []byte
	for {
		select {
		case <-ctx.Done():
			return body, ctx.Err()
		case chunk, open := <-chunks:
			if !open {
				return body, nil
			}
			body = append(body, chunk.Payload...)
			if chunk.Err != nil {
				return body, chunk.Err
			}
		}
	}
}

// collectVeniceText joins the assistant text of a buffered Venice response and
// returns the message of the last error event in it.
func collectVeniceText(body []byte) (string, string, string, string) {
	content := strings.Builder{}
	reasoning := strings.Builder{}
	upstreamID := "chatcmpl-" + randomID()
	upstreamErr := ""
	scanner := bufio.NewScanner(bytes.NewReader(body))
	// Long answers arrive as long lines; the default 64 KB limit would end the
	// scan there and silently cut the answer.
	scanner.Buffer(make([]byte, 0, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		event, ok := parseVeniceLine(line)
		if !ok {
			continue
		}
		if event.CompletionID != "" {
			upstreamID = event.CompletionID
		}
		if message := event.upstreamError(); message != "" {
			upstreamErr = message
			continue
		}
		if !event.hasAssistantText() {
			continue
		}
		if event.isInitialProcessingStatus(content.Len() == 0 && reasoning.Len() == 0) {
			continue
		}
		content.WriteString(event.Content)
		reasoning.WriteString(event.ReasoningContent)
	}
	return content.String(), reasoning.String(), upstreamID, upstreamErr
}

func openAICompletion(content, reasoning, upstreamID, model string, req openAIRequest) []byte {
	message := map[string]any{"role": "assistant", "content": content}
	finishReason := "stop"
	if toolCalls, ok := toolCallsFor(req, content); ok {
		message["content"] = nil
		if prose := proseBeforeToolCall(content); prose != "" {
			message["content"] = prose
		}
		message["tool_calls"] = toolCalls
		finishReason = "tool_calls"
	}
	if reasoning != "" {
		message["reasoning_content"] = reasoning
	}
	promptTokens := estimateRequestTokens(req)
	completionTokens := estimateTokens(content) + estimateTokens(reasoning)
	out := map[string]any{
		"id":      upstreamID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason,
		}},
		"usage": openAIUsage(promptTokens, completionTokens),
	}
	raw, _ := json.Marshal(out)
	return raw
}

// sseData frames a stream chunk as one complete SSE event. The host's translator
// to Claude's format (openai/claude, ConvertOpenAIResponseToClaude) drops every
// chunk without the "data:" prefix, so Claude Code got a stream of nothing but
// message_delta and message_stop and fell back to a request without streaming.
// OpenAI clients go through the host's SSE deframer, which releases an event
// only at its blank line: without it the whole answer arrived as one glued
// chunk and CPA reported "upstream stream closed before any chunk carried
// finish_reason". The translators trim the prefix and the blank line.
func sseData(raw []byte) []byte {
	return append(append([]byte("data: "), raw...), "\n\n"...)
}

func openAIStreamChunks(ctx context.Context, in <-chan pluginapi.HTTPStreamChunk, model string, req openAIRequest) <-chan pluginapi.ExecutorStreamChunk {
	return openAIStreamChunksWithMonitor(ctx, in, model, req, nil, nil)
}

// ask, when set, asks Venice once more for an unusable answer (see repairAnswer).
// Answers that may need it are buffered: those with tools and final-answer turns.
func openAIStreamChunksWithMonitor(ctx context.Context, in <-chan pluginapi.HTTPStreamChunk, model string, req openAIRequest, span *monitor.Span, ask func(context.Context, string, string) (string, bool)) <-chan pluginapi.ExecutorStreamChunk {
	out := make(chan pluginapi.ExecutorStreamChunk)
	go func() {
		defer close(out)
		streamID := "chatcmpl-" + randomID()
		created := time.Now().Unix()
		content := strings.Builder{}
		reasoning := strings.Builder{}
		buffered := toolsEnabled(req) || finalAnswerTurn(req)
		emit := func(payload map[string]any) bool {
			raw, _ := json.Marshal(payload)
			select {
			case out <- pluginapi.ExecutorStreamChunk{Payload: sseData(raw)}:
				return true
			case <-ctx.Done():
				return false
			}
		}
		if !emit(openAIStreamPayload(streamID, created, model, map[string]any{"role": "assistant"}, nil)) {
			return
		}
		upstreamErr := ""
		fail := func(err error) {
			if span != nil {
				span.Finish(monitor.Result{Success: false, Error: err.Error()})
			}
			// An error ends the stream; no stop or usage chunk follows it.
			select {
			case out <- pluginapi.ExecutorStreamChunk{Err: err}:
			case <-ctx.Done():
			}
		}
		// handleLine processes one Venice event line and reports whether the
		// stream can go on.
		handleLine := func(line string) bool {
			event, ok := parseVeniceLine(line)
			if !ok {
				return true
			}
			if event.CompletionID != "" {
				streamID = event.CompletionID
			}
			if message := event.upstreamError(); message != "" {
				upstreamErr = message
				return true
			}
			if !event.hasAssistantText() {
				return true
			}
			if event.isInitialProcessingStatus(content.Len() == 0 && reasoning.Len() == 0) {
				return true
			}
			if span != nil {
				span.MarkTTFT()
			}
			content.WriteString(event.Content)
			reasoning.WriteString(event.ReasoningContent)
			delta := make(map[string]any)
			// With a possible tool call only the content waits for the end.
			// Reasoning streams live: the client shows thinking, and the
			// connection does not sit silent through a long answer.
			if event.Content != "" && !buffered {
				delta["content"] = event.Content
			}
			if event.ReasoningContent != "" {
				delta["reasoning_content"] = event.ReasoningContent
			}
			return len(delta) == 0 || emit(openAIStreamPayload(streamID, created, model, delta, nil))
		}
		// The host passes raw network reads, which split lines anywhere. The
		// unfinished last line waits for the next read instead of being lost.
		pending := ""
		for {
			select {
			case <-ctx.Done():
				// The reader is gone; a send here would block forever.
				if span != nil {
					span.Finish(monitor.Result{Success: false, Error: ctx.Err().Error()})
				}
				return
			case chunk, ok := <-in:
				if !ok {
					if pending != "" && !handleLine(pending) {
						return
					}
					final := content.String()
					if buffered {
						repaired, errAnswer := repairAnswer(ctx, req, final, reasoning.String(), ask)
						if errAnswer != nil {
							fail(emptyAnswerError(errAnswer, upstreamErr))
							return
						}
						final = repaired
					}
					promptTokens := estimateRequestTokens(req)
					completionTokens := estimateTokens(final) + estimateTokens(reasoning.String())
					// Reasoning went out live, so only the content follows here.
					if buffered && !emitBufferedToolAwareStream(emit, streamID, created, model, req, final, "") {
						return
					}
					if !buffered && !emit(openAIStreamPayload(streamID, created, model, map[string]any{}, "stop")) {
						return
					}
					if !emit(openAIStreamUsagePayload(streamID, created, model, openAIUsage(promptTokens, completionTokens))) {
						return
					}
					if span != nil {
						span.Finish(monitor.Result{Success: true, OutputTokens: int64(completionTokens), TotalTokens: int64(promptTokens + completionTokens)})
					}
					return
				}
				if chunk.Err != nil {
					fail(chunk.Err)
					return
				}
				pending += string(chunk.Payload)
				cut := strings.LastIndexByte(pending, '\n')
				if cut < 0 {
					continue
				}
				lines := pending[:cut]
				pending = pending[cut+1:]
				for _, line := range strings.Split(lines, "\n") {
					if !handleLine(line) {
						return
					}
				}
			}
		}
	}()
	return out
}

func emitBufferedToolAwareStream(emit func(map[string]any) bool, streamID string, created int64, model string, req openAIRequest, content, reasoning string) bool {
	if toolCalls, ok := toolCallsFor(req, content); ok {
		lead := make(map[string]any)
		if prose := proseBeforeToolCall(content); prose != "" {
			lead["content"] = prose
		}
		if reasoning != "" {
			lead["reasoning_content"] = reasoning
		}
		if len(lead) > 0 && !emit(openAIStreamPayload(streamID, created, model, lead, nil)) {
			return false
		}
		for i, call := range toolCalls {
			delta := map[string]any{
				"tool_calls": []map[string]any{{
					"index": i,
					"id":    call.ID,
					"type":  firstNonEmpty(call.Type, "function"),
					"function": map[string]any{
						"name":      call.Function.Name,
						"arguments": call.Function.Arguments,
					},
				}},
			}
			if !emit(openAIStreamPayload(streamID, created, model, delta, nil)) {
				return false
			}
		}
		return emit(openAIStreamPayload(streamID, created, model, map[string]any{}, "tool_calls"))
	}
	delta := make(map[string]any)
	if content != "" {
		delta["content"] = content
	}
	if reasoning != "" {
		delta["reasoning_content"] = reasoning
	}
	if len(delta) > 0 {
		if !emit(openAIStreamPayload(streamID, created, model, delta, nil)) {
			return false
		}
	}
	return emit(openAIStreamPayload(streamID, created, model, map[string]any{}, "stop"))
}

func usageFromOpenAIResponse(payload []byte) monitor.Usage {
	var body struct {
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return monitor.Usage{}
	}
	return monitor.Usage{
		InputTokens:  body.Usage.PromptTokens,
		OutputTokens: body.Usage.CompletionTokens,
		TotalTokens:  body.Usage.TotalTokens,
	}
}

func metadataString(metadata map[string]any, key string) string {
	if len(metadata) == 0 {
		return ""
	}
	value, ok := metadata[key]
	if !ok {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case fmt.Stringer:
		return strings.TrimSpace(typed.String())
	default:
		return strings.TrimSpace(fmt.Sprint(typed))
	}
}

func clientKeyLabel(req pluginapi.ExecutorRequest) string {
	for _, key := range []string{
		"alias", "key_alias", "keyAlias", "api_key_alias", "apiKeyAlias",
		"api-key-alias", "key-alias", "cpamp_key_alias", "cpampKeyAlias",
		"api_key_name", "apiKeyName", "key_name", "keyName",
		"api_key_label", "apiKeyLabel", "key_label", "keyLabel",
		"api_key_id", "apiKeyID", "key_id", "keyID",
		"client_key", "clientKey", "consumer", "consumer_name", "user",
	} {
		if value := metadataString(req.Metadata, key); value != "" {
			return value
		}
	}
	for _, key := range []string{
		"alias", "key_alias", "keyAlias", "api_key_alias", "apiKeyAlias",
		"api-key-alias", "key-alias", "cpamp_key_alias", "cpampKeyAlias",
		"api_key_name", "apiKeyName", "key_name", "keyName",
		"api_key_label", "apiKeyLabel", "key_label", "keyLabel",
		"api_key_id", "apiKeyID", "key_id", "keyID",
		"client_key", "clientKey", "consumer", "consumer_name", "user",
	} {
		if value := metadataString(req.AuthMetadata, key); value != "" {
			return value
		}
	}
	for _, key := range []string{"alias", "key_alias", "keyAlias", "api_key_alias", "apiKeyAlias", "api-key-alias", "key-alias", "api_key_name", "apiKeyName", "key_name", "keyName", "api_key_id", "key_id", "name"} {
		if value := strings.TrimSpace(req.AuthAttributes[key]); value != "" {
			return value
		}
	}
	for _, header := range []string{"X-API-Key-Alias", "X-Api-Key-Alias", "X-Key-Alias", "X-CPAMP-Key-Alias", "X-API-Key-Name", "X-Api-Key-Name", "X-API-Key-ID", "X-Api-Key-Id", "X-Consumer-Name", "X-Request-Key"} {
		if value := strings.TrimSpace(req.Headers.Get(header)); value != "" {
			return value
		}
	}
	if auth := strings.TrimSpace(req.Headers.Get("Authorization")); auth != "" {
		return auth
	}
	if key := strings.TrimSpace(req.Headers.Get("X-API-Key")); key != "" {
		return key
	}
	return ""
}

func clientKeyHash(req pluginapi.ExecutorRequest) string {
	for _, key := range []string{
		"apiKeyHash", "api_key_hash", "api-key-hash", "keyHash", "key_hash", "key-hash",
		"clientKeyHash", "client_key_hash", "cpampApiKeyHash", "cpamp_api_key_hash",
	} {
		if value := metadataString(req.Metadata, key); isSHA256Hex(value) {
			return strings.ToLower(value)
		}
	}
	for _, key := range []string{
		"apiKeyHash", "api_key_hash", "api-key-hash", "keyHash", "key_hash", "key-hash",
		"clientKeyHash", "client_key_hash", "cpampApiKeyHash", "cpamp_api_key_hash",
	} {
		if value := metadataString(req.AuthMetadata, key); isSHA256Hex(value) {
			return strings.ToLower(value)
		}
	}
	for _, key := range []string{"apiKeyHash", "api_key_hash", "api-key-hash", "keyHash", "key_hash", "key-hash"} {
		if value := strings.TrimSpace(req.AuthAttributes[key]); isSHA256Hex(value) {
			return strings.ToLower(value)
		}
	}
	for _, header := range []string{"X-API-Key-Hash", "X-Api-Key-Hash", "X-Key-Hash", "X-CPAMP-Key-Hash"} {
		if value := strings.TrimSpace(req.Headers.Get(header)); isSHA256Hex(value) {
			return strings.ToLower(value)
		}
	}
	if key := bearerToken(req.Headers.Get("Authorization")); key != "" {
		return sha256Hex(key)
	}
	if key := strings.TrimSpace(req.Headers.Get("X-API-Key")); key != "" {
		return sha256Hex(key)
	}
	return ""
}

func bearerToken(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(value), "bearer ") {
		return strings.TrimSpace(value[7:])
	}
	return ""
}

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(value)))
	return hex.EncodeToString(sum[:])
}

func isSHA256Hex(value string) bool {
	value = strings.TrimSpace(value)
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func openAIStreamUsagePayload(id string, created int64, model string, usage map[string]int) map[string]any {
	return map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]any{},
		"usage":   usage,
	}
}

func openAIStreamPayload(id string, created int64, model string, delta map[string]any, finishReason any) map[string]any {
	return map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         delta,
			"finish_reason": finishReason,
		}},
	}
}

// toolCallsFor reads the tool calls of an answer to a request that allows them
// and gives each the exact name of the offered tool it means: models write
// "functions.Read", "web_search" for WebSearch, or other case and separators.
// An answer whose names match no offered tool is only a call when it uses the
// {"tool_calls":...} wrapper; otherwise it is data, such as a JSON list of
// records with a "name" field, and stays the answer.
func toolCallsFor(req openAIRequest, content string) ([]openAIToolCall, bool) {
	if !toolsEnabled(req) {
		return nil, false
	}
	calls, ok := parseToolCalls(content)
	if !ok {
		return nil, false
	}
	for i := range calls {
		if calls[i].Function.Name == "" {
			name, found := inferToolName(req, calls[i].Function.Arguments)
			if !found {
				return nil, false
			}
			calls[i].Function.Name = name
		}
		calls[i].Function.Arguments = unwrapNestedArguments(req, calls[i].Function.Name, calls[i].Function.Arguments)
		calls[i].Function.Arguments = unpackSmuggledArguments(req, calls[i].Function.Name, calls[i].Function.Arguments)
	}
	offered := offeredToolNames(req)
	if len(offered) == 0 {
		return calls, true
	}
	known := 0
	for i := range calls {
		if name, found := canonicalToolName(calls[i].Function.Name, offered); found {
			calls[i].Function.Name = name
			known++
		}
	}
	if known == 0 && !explicitCallSyntax(content) {
		return nil, false
	}
	return calls, true
}

// explicitCallSyntax reports a tool-call wrapper that only a call uses. An
// unknown tool in it still goes to the client, whose error tells the model.
func explicitCallSyntax(content string) bool {
	return toolCallsObject.MatchString(content) || dsmlTag.MatchString(content)
}

// toolSchema is what inferToolName needs of an offered tool.
type toolSchema struct {
	name       string
	properties map[string]bool
	required   []string
}

func offeredToolSchemas(req openAIRequest) []toolSchema {
	type parameters struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	schemas := make([]toolSchema, 0, len(req.Tools))
	for _, raw := range req.Tools {
		var tool struct {
			Name        string     `json:"name"`
			Parameters  parameters `json:"parameters"`
			InputSchema parameters `json:"input_schema"`
			Function    struct {
				Name       string     `json:"name"`
				Parameters parameters `json:"parameters"`
			} `json:"function"`
		}
		if json.Unmarshal(raw, &tool) != nil {
			continue
		}
		params := tool.Function.Parameters
		if len(params.Properties) == 0 {
			params = tool.Parameters
		}
		if len(params.Properties) == 0 {
			params = tool.InputSchema
		}
		schema := toolSchema{name: firstNonEmpty(tool.Function.Name, tool.Name), properties: make(map[string]bool), required: params.Required}
		for key := range params.Properties {
			schema.properties[key] = true
		}
		if schema.name != "" && len(schema.properties) > 0 {
			schemas = append(schemas, schema)
		}
	}
	return schemas
}

// incompleteToolCalls spots calls the client cannot run: arguments that are no
// JSON object, or a call to an offered tool without an argument its schema
// requires. After long chats Venice sends Read {}; Claude Code fails it and
// the model often stops after the error.
func incompleteToolCalls(req openAIRequest, calls []openAIToolCall) bool {
	schemas := offeredToolSchemas(req)
	for _, call := range calls {
		args := map[string]any{}
		if raw := strings.TrimSpace(call.Function.Arguments); raw != "" && json.Unmarshal([]byte(raw), &args) != nil {
			return true
		}
		for _, schema := range schemas {
			if schema.name != call.Function.Name {
				continue
			}
			for _, key := range schema.required {
				if _, given := args[key]; !given {
					return true
				}
			}
		}
	}
	return false
}

// usableToolCalls reads the answer's tool calls when the client can run them all.
func usableToolCalls(req openAIRequest, content string) ([]openAIToolCall, bool) {
	calls, ok := toolCallsFor(req, content)
	if !ok || incompleteToolCalls(req, calls) {
		return nil, false
	}
	return calls, true
}

// brokenToolCall spots an answer whose tool call is cut off or incomplete.
func brokenToolCall(req openAIRequest, content string) bool {
	if calls, ok := toolCallsFor(req, content); ok {
		return incompleteToolCalls(req, calls)
	}
	return cutToolCall(content)
}

// inferToolName names a call the model wrote without its name: the offered tool
// whose schema takes every argument and gets all it requires. Where several fit,
// as Bash and PowerShell both take command and description, the one the chat
// called last wins; with none of them called yet the call stays unnamed.
func inferToolName(req openAIRequest, arguments string) (string, bool) {
	var args map[string]any
	if json.Unmarshal([]byte(arguments), &args) != nil || len(args) == 0 {
		return "", false
	}
	var fits []string
	for _, schema := range offeredToolSchemas(req) {
		fit := true
		for key := range args {
			fit = fit && schema.properties[key]
		}
		for _, key := range schema.required {
			_, given := args[key]
			fit = fit && given
		}
		if fit {
			fits = append(fits, schema.name)
		}
	}
	if len(fits) == 1 {
		return fits[0], true
	}
	for i := len(req.Messages) - 1; i >= 0 && len(fits) > 1; i-- {
		calls := req.Messages[i].ToolCalls
		for j := len(calls) - 1; j >= 0; j-- {
			for _, name := range fits {
				if calls[j].Function.Name == name {
					return name, true
				}
			}
		}
	}
	return "", false
}

// nestedArgumentKeys are the wrappers models put around a call's arguments.
var nestedArgumentKeys = []string{"arguments", "input", "parameters", "args"}

// unwrapNestedArguments takes a call's arguments out of a wrapper the model put
// around them once more, as in Bash {"arguments":{"command":"go vet ./..."}}:
// Claude Code then found no command and refused the call. The wrapper goes only
// when it is all there is (beside the tool's own name) and the tool's schema
// has no argument of that name.
func unwrapNestedArguments(req openAIRequest, toolName, arguments string) string {
	var args map[string]any
	if json.Unmarshal([]byte(arguments), &args) != nil {
		return arguments
	}
	var schema *toolSchema
	for _, candidate := range offeredToolSchemas(req) {
		if candidate.name == toolName {
			schema = &candidate
			break
		}
	}
	for _, key := range nestedArgumentKeys {
		inner, isMap := args[key].(map[string]any)
		// The wrapper may hold the arguments as a JSON string, even one with a
		// stray brace behind it: {"arguments":"{\"command\":\"ls\"}}"}.
		if text, isString := args[key].(string); isString {
			inner, isMap = decodeLeadingObject(strings.TrimSpace(text))
		}
		if !isMap || (schema != nil && schema.properties[key]) {
			continue
		}
		rest := len(args) - 1
		if name, hasName := args["name"].(string); hasName && strings.EqualFold(strings.TrimSpace(name), toolName) {
			rest--
		}
		if rest != 0 {
			continue
		}
		raw, _ := json.Marshal(inner)
		return string(raw)
	}
	return arguments
}

// unpackSmuggledArguments takes back out the arguments a model wrote into the
// end of a string argument, escaped as if the whole object were a string:
// {"command":"cat a.rs\", \"description\": \"Read a\"}"}. The JSON is valid, so
// Bash got `cat a.rs", "description": "Read a"}` and failed. A string value is
// unpacked only when it reads as the rest of an object whose keys the tool's
// schema all takes; anything else stays as written.
func unpackSmuggledArguments(req openAIRequest, toolName, arguments string) string {
	var args map[string]any
	if json.Unmarshal([]byte(arguments), &args) != nil {
		return arguments
	}
	var schema *toolSchema
	for _, candidate := range offeredToolSchemas(req) {
		if candidate.name == toolName {
			schema = &candidate
			break
		}
	}
	if schema == nil {
		return arguments
	}
	changed := false
	for key, value := range args {
		text, isString := value.(string)
		if !isString || !strings.Contains(text, `"`) {
			continue
		}
		keyJSON, _ := json.Marshal(key)
		for _, tail := range []string{"", "}"} {
			var unpacked map[string]any
			if json.Unmarshal([]byte("{"+string(keyJSON)+`:"`+text+tail), &unpacked) != nil || len(unpacked) < 2 {
				continue
			}
			fits := true
			for extra, extraValue := range unpacked {
				if !schema.properties[extra] {
					fits = false
				}
				if existing, taken := args[extra]; taken && extra != key && fmt.Sprint(existing) != fmt.Sprint(extraValue) {
					fits = false
				}
			}
			if !fits {
				continue
			}
			for extra, extraValue := range unpacked {
				args[extra] = extraValue
			}
			changed = true
			break
		}
	}
	if !changed {
		return arguments
	}
	raw, _ := json.Marshal(args)
	return string(raw)
}

func offeredToolNames(req openAIRequest) []string {
	names := make([]string, 0, len(req.Tools))
	for _, raw := range req.Tools {
		var tool struct {
			Name     string `json:"name"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if json.Unmarshal(raw, &tool) != nil {
			continue
		}
		if name := firstNonEmpty(tool.Function.Name, tool.Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// canonicalToolName finds the offered tool a written name means: the exact
// name first, then the same letters and digits in any case, also behind a
// namespace such as "functions." or "default_api:".
func canonicalToolName(name string, offered []string) (string, bool) {
	for _, candidate := range offered {
		if candidate == name {
			return candidate, true
		}
	}
	forms := []string{name}
	if i := strings.LastIndexAny(name, ".:/"); i >= 0 && i+1 < len(name) {
		forms = append(forms, name[i+1:])
	}
	for _, form := range forms {
		key := toolNameKey(form)
		for _, candidate := range offered {
			if key != "" && toolNameKey(candidate) == key {
				return candidate, true
			}
		}
	}
	return name, false
}

func toolNameKey(name string) string {
	var out strings.Builder
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			out.WriteRune(r)
		}
	}
	return out.String()
}

// proseBeforeToolCall returns the text a model wrote before its tool call, so
// the client shows it next to the call instead of dropping it.
func proseBeforeToolCall(content string) string {
	end := -1
	consider := func(i int) {
		if i >= 0 && (end < 0 || i < end) {
			end = i
		}
	}
	for _, pattern := range []*regexp.Regexp{toolCallsObject, dsmlTag} {
		if loc := pattern.FindStringIndex(content); loc != nil {
			consider(loc[0])
		}
	}
	consider(strings.Index(content, "<tool_call"))
	if end < 0 {
		// A call without the wrapper: in a code fence, a bare object or a list.
		consider(strings.Index(content, "```"))
		consider(strings.IndexByte(content, '{'))
		if loc := bareCallList.FindStringIndex(content); loc != nil {
			consider(loc[0])
		}
	}
	if end <= 0 {
		return ""
	}
	// A call inside a code fence leaves the fence opener behind.
	return strings.TrimSpace(fenceOpener.ReplaceAllString(content[:end], ""))
}

var (
	bareCallList = regexp.MustCompile(`\[\s*\{`)
	fenceOpener  = regexp.MustCompile("```[A-Za-z]*\\s*$")
)

func parseToolCalls(text string) ([]openAIToolCall, bool) {
	if calls, ok := parseSeveralToolCallObjects(text); ok {
		return calls, true
	}
	for _, candidate := range toolJSONCandidates(text) {
		if calls, ok := parseToolCallsJSON(candidate); ok {
			return calls, true
		}
	}
	if calls, ok := parseDSMLToolCalls(text); ok {
		return calls, true
	}
	if calls, ok := parseGLMToolCalls(text); ok {
		return calls, true
	}
	if calls, ok := parseBrokenCallToolCalls(text); ok {
		return calls, true
	}
	return parseBrokenArgumentsToolCalls(text)
}

var (
	fencedCode = regexp.MustCompile("(?s)```.*?```")
	inlineCode = regexp.MustCompile("`[^`\n]+`")
)

// quotedCodeSpans finds code the model quotes rather than calls: fenced blocks
// and inline code with more text after them. Explaining a test, a model quoted
// `<tool_call>Read<arg_key>file_path</arg_key>...` in its answer; read as a
// call, Claude Code ran Read /a.rs, and the model explained and quoted it
// again, four times. A call in a fence at the very end still counts, as weaker
// models wrap their calls in ```json.
func quotedCodeSpans(text string) [][]int {
	if !strings.Contains(text, "`") {
		return nil
	}
	var spans [][]int
	for _, span := range fencedCode.FindAllStringIndex(text, -1) {
		if strings.TrimSpace(text[span[1]:]) != "" {
			spans = append(spans, span)
		}
	}
	for _, span := range inlineCode.FindAllStringIndex(maskSpans(text, spans), -1) {
		if strings.TrimSpace(text[span[1]:]) != "" {
			spans = append(spans, span)
		}
	}
	return spans
}

// quotedAt reports whether pos lies in code the text quotes.
func quotedAt(text string, pos int) bool {
	for _, span := range quotedCodeSpans(text) {
		if pos >= span[0] && pos < span[1] {
			return true
		}
	}
	return false
}

// unquotedLocs drops the matches that start in quoted code.
func unquotedLocs(text string, locs [][]int) [][]int {
	spans := quotedCodeSpans(text)
	if len(spans) == 0 {
		return locs
	}
	out := locs[:0:0]
	for _, loc := range locs {
		quoted := false
		for _, span := range spans {
			quoted = quoted || (loc[0] >= span[0] && loc[0] < span[1])
		}
		if !quoted {
			out = append(out, loc)
		}
	}
	return out
}

// maskSpans blanks out the spans, keeping every position and line in place.
func maskSpans(text string, spans [][]int) string {
	if len(spans) == 0 {
		return text
	}
	out := []byte(text)
	for _, span := range spans {
		for i := span[0]; i < span[1]; i++ {
			if out[i] != '\n' {
				out[i] = ' '
			}
		}
	}
	return string(out)
}

// maskQuotedCode blanks out quoted code, for heuristics that only look; a call
// is always parsed from the text as written, so backticks inside its arguments
// stay.
func maskQuotedCode(text string) string {
	return maskSpans(text, quotedCodeSpans(text))
}

// toolCallsObject finds the start of a {"tool_calls":...} object, also behind prose.
var toolCallsObject = regexp.MustCompile(`\{\s*"(?:tool_calls|toolCalls)"\s*:`)

// parseSeveralToolCallObjects reads answers that hold more than one
// {"tool_calls":...} object, as models write in long chats with a line of prose
// before each call, and joins their calls. Otherwise only the first would run.
func parseSeveralToolCallObjects(text string) ([]openAIToolCall, bool) {
	locs := unquotedLocs(text, toolCallsObject.FindAllStringIndex(text, -1))
	if len(locs) < 2 {
		return nil, false
	}
	var calls []openAIToolCall
	seen := make(map[string]bool)
	for i, loc := range locs {
		// Each object ends before the next one; broken quoting cannot run past it.
		segment := text[loc[0]:]
		if i+1 < len(locs) {
			segment = text[loc[0]:locs[i+1][0]]
		}
		parsed, ok := parseToolCallsJSON(extractBalancedJSON(segment, '{', '}'))
		if !ok {
			parsed, ok = parseBrokenArgumentsToolCalls(segment)
		}
		if !ok {
			return nil, false
		}
		for _, call := range parsed {
			if key := call.Function.Name + "\x00" + call.Function.Arguments; !seen[key] {
				seen[key] = true
				calls = append(calls, call)
			}
		}
	}
	return calls, len(calls) > 0
}

const maxRescuedCalls = 64

// brokenArgumentsEntry finds the name and the start of the arguments of each call.
var brokenArgumentsEntry = regexp.MustCompile(`"name"\s*:\s*"([^"]+)"\s*,\s*"arguments"\s*:\s*"?`)

// parseBrokenArgumentsToolCalls rescues {"tool_calls":[...]} answers that are
// invalid JSON because the model wrote each arguments object as a string without
// escaping its quotes, as in "arguments":"{"query":"x"}". Identical calls count once.
func parseBrokenArgumentsToolCalls(text string) ([]openAIToolCall, bool) {
	if len(unquotedLocs(text, toolCallsObject.FindAllStringIndex(text, -1))) == 0 {
		return nil, false
	}
	var calls []openAIToolCall
	seen := make(map[string]bool)
	// Each entry rescans the rest of the text, so a flood of them is not a call.
	matches := unquotedLocs(text, brokenArgumentsEntry.FindAllStringSubmatchIndex(text, maxRescuedCalls+1))
	if len(matches) > maxRescuedCalls {
		return nil, false
	}
	for _, match := range matches {
		args, ok := decodeLeadingObject(text[match[1]:])
		if !ok {
			return nil, false
		}
		call, ok := normalizeToolCall(map[string]any{"name": text[match[2]:match[3]], "arguments": args}, len(calls))
		if !ok {
			return nil, false
		}
		if key := call.Function.Name + "\x00" + call.Function.Arguments; !seen[key] {
			seen[key] = true
			calls = append(calls, call)
		}
	}
	return calls, len(calls) > 0
}

// callToolName is OpenWebUI's tool for invoking deferred tools. It takes each
// entry's params as a JSON-encoded object, which models must escape inside a string.
const callToolName = "call_tool"

// callToolEntry finds the tool_name and params of each entry in a call_tool call.
var callToolEntry = regexp.MustCompile(`"tool_name"\s*:\s*"([^"]+)"\s*,\s*"params"\s*:\s*"?`)

// parseBrokenCallToolCalls rescues call_tool calls that are invalid JSON because
// the params object sits in a string unescaped, as DeepSeek writes commands full
// of quotes. Identical entries count once, since such answers often repeat the call.
func parseBrokenCallToolCalls(text string) ([]openAIToolCall, bool) {
	if !strings.Contains(text, `"`+callToolName+`"`) {
		return nil, false
	}
	var calls []any
	seen := make(map[string]bool)
	for _, match := range unquotedLocs(text, callToolEntry.FindAllStringSubmatchIndex(text, -1)) {
		params, ok := decodeLeadingObject(text[match[1]:])
		if !ok {
			return nil, false
		}
		raw, _ := json.Marshal(params)
		name := text[match[2]:match[3]]
		if key := name + "\x00" + string(raw); !seen[key] {
			seen[key] = true
			calls = append(calls, map[string]any{"tool_name": name, "params": string(raw)})
		}
	}
	if len(calls) == 0 {
		return nil, false
	}
	call, ok := normalizeToolCall(map[string]any{"name": callToolName, "arguments": map[string]any{"calls": calls}}, 0)
	return []openAIToolCall{call}, ok
}

// decodeLeadingObject reads the JSON object at the start of text and ignores what
// follows it. The decoder stops after the object, so broken quoting behind it
// does not matter; JSON the model broke inside the object gets mended once.
func decodeLeadingObject(text string) (map[string]any, bool) {
	repaired := repairNestedJSON(text)
	for _, candidate := range []string{text, dropTrailingCommas(text), repaired, dropTrailingCommas(repaired)} {
		var object map[string]any
		if json.NewDecoder(strings.NewReader(candidate)).Decode(&object) == nil {
			return object, true
		}
	}
	return nil, false
}

// encodeCallToolParams prepares call_tool arguments for OpenWebUI, which parses
// every params value as a JSON object inside a string, in the batch form
// ({"calls":[...]}) and in the single form ({"tool_name":...,"params":...}).
func encodeCallToolParams(args any) any {
	argsMap, ok := toolArgsMap(args)
	if !ok {
		return args
	}
	if calls, isBatch := argsMap["calls"].([]any); isBatch {
		for _, call := range calls {
			if item, isMap := call.(map[string]any); isMap && item["params"] != nil {
				item["params"] = paramsString(item["params"])
			}
		}
	} else if argsMap["params"] != nil {
		argsMap["params"] = paramsString(argsMap["params"])
	}
	return argsMap
}

func toolArgsMap(args any) (map[string]any, bool) {
	if text, ok := args.(string); ok {
		var decoded map[string]any
		if json.Unmarshal([]byte(text), &decoded) != nil {
			return nil, false
		}
		return decoded, true
	}
	argsMap, ok := args.(map[string]any)
	return argsMap, ok
}

// paramsString returns params as the JSON string OpenWebUI expects. Models send
// the object itself, as they are told, or break the JSON inside the string, for
// example with a stray ] behind it; a params string OpenWebUI cannot parse fails
// the call.
func paramsString(params any) any {
	text, isString := params.(string)
	if isString && json.Valid([]byte(text)) {
		return text
	}
	if isString {
		object, ok := decodeLeadingObject(text)
		if !ok {
			return text
		}
		params = object
	}
	raw, _ := json.Marshal(params)
	return string(raw)
}

// repairNestedJSON mends how models break JSON they write inside a JSON string:
// raw line breaks and tabs in string values (heredocs), quotes they did not
// escape, and backslashes they meant literally (such as \. in a regex). A quote
// ends a string only when a delimiter follows it.
func repairNestedJSON(text string) string {
	var out strings.Builder
	inString := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if !inString {
			out.WriteByte(c)
			inString = c == '"'
			continue
		}
		switch c {
		case '\\':
			if i+1 < len(text) && strings.IndexByte(`"\/bfnrtu`, text[i+1]) >= 0 {
				out.WriteByte(c)
				i++
				out.WriteByte(text[i])
			} else {
				out.WriteString(`\\`)
			}
		case '"':
			if rest := strings.TrimLeft(text[i+1:], " \t\r\n"); rest == "" || strings.IndexByte(",:}]", rest[0]) >= 0 {
				inString = false
				out.WriteByte(c)
			} else {
				out.WriteString(`\"`)
			}
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			out.WriteByte(c)
		}
	}
	return out.String()
}

// dropTrailingCommas removes commas right before } or ], which models write
// out of habit and JSON forbids. Commas inside strings stay.
func dropTrailingCommas(text string) string {
	var out strings.Builder
	inString, escaped := false, false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if inString {
			out.WriteByte(c)
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		if c == ',' {
			if rest := strings.TrimLeft(text[i+1:], " \t\r\n"); rest != "" && (rest[0] == '}' || rest[0] == ']') {
				continue
			}
		}
		inString = c == '"'
		out.WriteByte(c)
	}
	return out.String()
}

// DeepSeek ignores the JSON instruction and writes tool calls in its own DSML
// markup, with fullwidth or ASCII bars and sometimes spaces after them:
// <｜DSML｜invoke name="f"><｜DSML｜parameter name="k" string="true">v</｜DSML｜parameter></｜DSML｜invoke>
const (
	dsmlOpen  = `<\s*[｜|]\s*DSML\s*[｜|]\s*`
	dsmlClose = `<\s*/\s*[｜|]\s*DSML\s*[｜|]\s*`
)

var (
	dsmlTag       = regexp.MustCompile(`<\s*/?\s*[｜|]\s*DSML\s*[｜|]`)
	dsmlInvoke    = regexp.MustCompile(`(?s)` + dsmlOpen + `invoke\s+name="([^"]+)"\s*>(.*?)` + dsmlClose + `invoke\s*>`)
	dsmlParameter = regexp.MustCompile(`(?s)` + dsmlOpen + `parameter\s+name="([^"]+)"(?:\s+string="(true|false)")?\s*>(.*?)` + dsmlClose + `parameter\s*>`)
)

func parseDSMLToolCalls(text string) ([]openAIToolCall, bool) {
	invokes := unquotedLocs(text, dsmlInvoke.FindAllStringSubmatchIndex(text, -1))
	if len(invokes) == 0 {
		return nil, false
	}
	calls := make([]openAIToolCall, 0, len(invokes))
	for i, loc := range invokes {
		invoke := []string{text[loc[0]:loc[1]], text[loc[2]:loc[3]], text[loc[4]:loc[5]]}
		args := make(map[string]any)
		for _, param := range dsmlParameter.FindAllStringSubmatch(invoke[2], -1) {
			args[param[1]] = param[3]
			// string="false" marks a JSON value: number, bool, list or object.
			var value any
			if param[2] == "false" && json.Unmarshal([]byte(strings.TrimSpace(param[3])), &value) == nil {
				args[param[1]] = value
			}
		}
		call, ok := normalizeToolCall(map[string]any{"name": invoke[1], "arguments": args}, i)
		if !ok {
			return nil, false
		}
		calls = append(calls, call)
	}
	return calls, true
}

// GLM's native syntax, which it falls back to despite the JSON instruction:
// <tool_call>Read<arg_key>file_path</arg_key><arg_value>/a</arg_value></tool_call>
var (
	glmToolCall = regexp.MustCompile(`(?s)<tool_call>\s*([^\s<>{}"]+)\s*((?:<arg_key>.*?</arg_key>\s*<arg_value>.*?</arg_value>\s*)*)</tool_call>`)
	glmArgument = regexp.MustCompile(`(?s)<arg_key>\s*(.*?)\s*</arg_key>\s*<arg_value>(.*?)</arg_value>`)
)

func parseGLMToolCalls(text string) ([]openAIToolCall, bool) {
	blocks := unquotedLocs(text, glmToolCall.FindAllStringSubmatchIndex(text, -1))
	if len(blocks) == 0 {
		return nil, false
	}
	calls := make([]openAIToolCall, 0, len(blocks))
	for i, loc := range blocks {
		block := []string{text[loc[0]:loc[1]], text[loc[2]:loc[3]], text[loc[4]:loc[5]]}
		args := make(map[string]any)
		for _, arg := range glmArgument.FindAllStringSubmatch(block[2], -1) {
			args[arg[1]] = arg[2]
			// Numbers, booleans, lists and objects arrive as JSON; text stays as written.
			var value any
			if trimmed := strings.TrimSpace(arg[2]); json.Unmarshal([]byte(trimmed), &value) == nil {
				if _, isString := value.(string); !isString {
					args[arg[1]] = value
				}
			}
		}
		call, ok := normalizeToolCall(map[string]any{"name": block[1], "arguments": args}, i)
		if !ok {
			return nil, false
		}
		calls = append(calls, call)
	}
	return calls, true
}

func toolJSONCandidates(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	out := []string{text}
	// Quoted code is no call: each candidate must start outside it.
	free := func(open string) bool {
		start := strings.Index(text, open)
		return start >= 0 && !quotedAt(text, start)
	}
	if free("```") {
		if fenced := extractFencedJSON(text); fenced != "" {
			out = append(out, fenced)
		}
	}
	if free("{") {
		if obj := extractBalancedJSON(text, '{', '}'); obj != "" && obj != text {
			out = append(out, obj)
		}
	}
	// Prose before the call may hold braces of its own, so also start at the call.
	// A call whose closing brackets the model left out gets them added.
	if locs := unquotedLocs(text, toolCallsObject.FindAllStringIndex(text, -1)); len(locs) > 0 {
		obj := extractBalancedJSON(text[locs[0][0]:], '{', '}')
		if obj == "" {
			obj = closeOpenJSON(text[locs[0][0]:])
		}
		if obj != "" && obj != text {
			out = append(out, obj)
		}
	}
	if free("[") {
		if arr := extractBalancedJSON(text, '[', ']'); arr != "" && arr != text {
			out = append(out, arr)
		}
	}
	return out
}

func extractFencedJSON(text string) string {
	start := strings.Index(text, "```")
	if start < 0 {
		return ""
	}
	rest := text[start+3:]
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[nl+1:]
	}
	end := strings.Index(rest, "```")
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}

// closeOpenJSON adds the closing brackets a model left out at the end of a JSON
// value, as in {"tool_calls":[{"name":"Bash","arguments":{...}}. It gives up on
// text that ends inside a string or closes a bracket it never opened.
func closeOpenJSON(text string) string {
	text = strings.TrimSpace(text)
	var closers []byte
	inString, escaped := false, false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			closers = append(closers, '}')
		case '[':
			closers = append(closers, ']')
		case '}', ']':
			if len(closers) == 0 || closers[len(closers)-1] != c {
				return ""
			}
			closers = closers[:len(closers)-1]
		}
	}
	if inString || len(closers) == 0 {
		return ""
	}
	text = strings.TrimRight(text, ", \t\r\n")
	for i := len(closers) - 1; i >= 0; i-- {
		text += string(closers[i])
	}
	return text
}

func extractBalancedJSON(text string, open, close rune) string {
	start := strings.IndexRune(text, open)
	if start < 0 {
		return ""
	}
	depth := 0
	inString := false
	escaped := false
	for i, r := range text[start:] {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch r {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}
		switch r {
		case '"':
			inString = true
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return strings.TrimSpace(text[start : start+i+1])
			}
		}
	}
	return ""
}

func parseToolCallsJSON(raw string) ([]openAIToolCall, bool) {
	var value any
	raw = strings.TrimSpace(raw)
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		if json.Unmarshal([]byte(dropTrailingCommas(raw)), &value) != nil {
			return nil, false
		}
	}
	items := toolCallItems(value)
	if len(items) == 0 {
		return nil, false
	}
	calls := make([]openAIToolCall, 0, len(items))
	for i, item := range items {
		call, ok := normalizeToolCall(item, i)
		if !ok {
			return nil, false
		}
		calls = append(calls, call)
	}
	return calls, true
}

func toolCallItems(value any) []any {
	switch typed := value.(type) {
	case []any:
		return typed
	case map[string]any:
		for _, key := range []string{"tool_calls", "toolCalls"} {
			switch raw := typed[key].(type) {
			case []any:
				return raw
			case map[string]any:
				// One call written without its list: {"tool_calls":{"name":...}}.
				return []any{raw}
			}
		}
		if _, hasName := typed["name"]; hasName {
			return []any{typed}
		}
		if _, hasFunction := typed["function"]; hasFunction {
			return []any{typed}
		}
	}
	return nil
}

func normalizeToolCall(value any, _ int) (openAIToolCall, bool) {
	item, ok := value.(map[string]any)
	if !ok {
		return openAIToolCall{}, false
	}
	id := firstNonEmpty(stringFromAny(item["id"]), "call_"+randomID())
	callType := firstNonEmpty(stringFromAny(item["type"]), "function")
	name := firstNonEmpty(stringFromAny(item["name"]), stringFromAny(item["tool"]))
	// Models also write Claude's "input" or "parameters"; read as none, the
	// call reached Claude Code as Bash {} and failed.
	var args any
	for _, key := range []string{"arguments", "args", "input", "parameters"} {
		if item[key] != nil {
			args = item[key]
			break
		}
	}
	if fn, ok := item["function"].(map[string]any); ok {
		name = firstNonEmpty(stringFromAny(fn["name"]), name)
		for _, key := range []string{"arguments", "input", "parameters"} {
			if fn[key] != nil {
				args = fn[key]
				break
			}
		}
	}
	name = strings.TrimSpace(name)
	if name == "" {
		// A call inside a tool_calls wrapper may lack its name; toolCallsFor
		// infers it from the arguments and the offered schemas, or rejects it.
		if argsMap, ok := toolArgsMap(args); !ok || len(argsMap) == 0 {
			return openAIToolCall{}, false
		}
	}
	// Models sometimes take the wrapper key for the tool name of a call_tool call.
	if name == "tool_calls" {
		if argsMap, ok := toolArgsMap(args); ok && (argsMap["calls"] != nil || argsMap["tool_name"] != nil) {
			name = callToolName
		}
	}
	if name == callToolName {
		args = encodeCallToolParams(args)
	}
	return openAIToolCall{
		ID:   id,
		Type: callType,
		Function: openAIFunctionCall{
			Name:      name,
			Arguments: argumentsString(args),
		},
	}, true
}

func stringFromAny(value any) string {
	if value == nil {
		return ""
	}
	if typed, ok := value.(string); ok {
		return strings.TrimSpace(typed)
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func argumentsString(value any) string {
	if value == nil {
		return "{}"
	}
	if text, ok := value.(string); ok {
		text = strings.TrimSpace(text)
		if text == "" {
			return "{}"
		}
		if json.Valid([]byte(text)) {
			return text
		}
		raw, _ := json.Marshal(map[string]string{"value": text})
		return string(raw)
	}
	raw, err := json.Marshal(value)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return "{}"
	}
	return string(raw)
}

func openAIUsage(promptTokens, completionTokens int) map[string]int {
	if promptTokens < 0 {
		promptTokens = 0
	}
	if completionTokens < 0 {
		completionTokens = 0
	}
	return map[string]int{
		"prompt_tokens":     promptTokens,
		"completion_tokens": completionTokens,
		"total_tokens":      promptTokens + completionTokens,
	}
}

// estimateRequestTokens estimates the whole prompt: messages, the calls in the
// history and the tool definitions. Counting only message texts left out
// Claude Code's ~47,000 characters of tools, so Claude Code saw a third of its
// real context and compacted far too late.
func estimateRequestTokens(req openAIRequest) int {
	total := estimateTokens(req.Model)
	for _, message := range req.Messages {
		total += estimateTokens(message.Role)
		total += estimateTokens(normalizeContent(message.Content))
		for _, call := range message.ToolCalls {
			total += estimateTokens(call.Function.Name + call.Function.Arguments)
		}
	}
	for _, tool := range req.Tools {
		total += estimateTokens(string(tool))
	}
	return total
}

func estimateTokens(text string) int {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0
	}
	return max(1, (len([]rune(text))+3)/4)
}

func parseVeniceLine(line string) (veniceLine, bool) {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "data:")
	line = strings.TrimSpace(line)
	if line == "" || line == "[DONE]" {
		return veniceLine{}, false
	}
	var event veniceLine
	if err := json.Unmarshal([]byte(line), &event); err != nil {
		return veniceLine{}, false
	}
	return event, true
}

func (line veniceLine) hasAssistantText() bool {
	kind := strings.ToLower(strings.TrimSpace(line.Kind))
	if kind != "" && kind != "content" {
		return false
	}
	return line.Content != "" || line.ReasoningContent != ""
}

func (line veniceLine) isInitialProcessingStatus(noAssistantTextYet bool) bool {
	return noAssistantTextYet &&
		line.ReasoningContent == "" &&
		strings.EqualFold(strings.TrimSpace(line.Content), "processing")
}

func veniceHeaders(storage authpkg.Storage, stream bool) http.Header {
	accept := "application/json"
	if stream {
		accept = "text/event-stream"
	}
	return http.Header{
		"Accept":                        []string{accept},
		"Content-Type":                  []string{"application/json"},
		"Authorization":                 []string{storage.Authorization},
		"Origin":                        []string{"https://venice.ai"},
		"Referer":                       []string{"https://venice.ai/"},
		"User-Agent":                    []string{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"},
		"X-Venice-Version":              []string{"interface@20260627.111727+571b7be"},
		"x-venice-locale":               []string{"en"},
		"x-venice-middleface-version":   []string{"0.1.828"},
		"x-venice-request-timestamp-ms": []string{fmt.Sprintf("%d", time.Now().UnixMilli())},
	}
}

func toVeniceWebModelID(model string) string {
	model = strings.TrimSpace(model)
	if id, _ := models.WebID(models.TextKind, model); id != model {
		return id
	}
	// Until the web model list arrived, keep the one rename known before it.
	return strings.Replace(model, "zai-org-glm-5-2", "zai-org-glm-5.2", 1)
}

func randomID() string {
	buf := make([]byte, 10)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func requireClient(client pluginapi.HostHTTPClient) pluginapi.HostHTTPClient {
	if client != nil {
		return client
	}
	return missingClient{}
}

type missingClient struct{}

func (missingClient) Do(context.Context, pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	return pluginapi.HTTPResponse{}, fmt.Errorf("host HTTP client is required")
}

func (missingClient) DoStream(context.Context, pluginapi.HTTPRequest) (pluginapi.HTTPStreamResponse, error) {
	return pluginapi.HTTPStreamResponse{}, fmt.Errorf("host HTTP client is required")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
