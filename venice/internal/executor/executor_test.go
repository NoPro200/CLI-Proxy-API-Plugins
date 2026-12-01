package executor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	authpkg "github.com/trungking/cpa-plugin-venice/internal/auth"
	"github.com/trungking/cpa-plugin-venice/internal/models"
)

// TestMain keeps the repair rounds' log lines out of the test output, lets
// failing repair tries go on without waiting and keeps the web model list
// fetch away from the fake clients.
func TestMain(m *testing.M) {
	repairLog = io.Discard
	repairBackoff = nil
	ensureWebIDs = func(context.Context, pluginapi.HostHTTPClient, *authpkg.Storage) {}
	os.Exit(m.Run())
}

func TestBuildVeniceRequestFromOpenAIChat(t *testing.T) {
	req := pluginapi.ExecutorRequest{
		Model: "zai-org-glm-5-2",
		Payload: []byte(`{
			"model":"zai-org-glm-5-2",
			"messages":[
				{"role":"system","content":"Be terse."},
				{"role":"user","content":"Say hi"}
			],
			"temperature":0.2,
			"top_p":0.8
		}`),
	}
	_, raw, model, err := buildVeniceRequest(req)
	if err != nil {
		t.Fatalf("buildVeniceRequest error: %v", err)
	}
	if model != "zai-org-glm-5.2" {
		t.Fatalf("model = %q", model)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["systemPrompt"] != "Be terse." {
		t.Fatalf("systemPrompt = %#v", body["systemPrompt"])
	}
	prompt := body["prompt"].([]any)
	last := prompt[len(prompt)-1].(map[string]any)
	// Without a web model list nothing says the model has a reasoning switch, so no /think.
	if last["content"] != "Say hi" || body["reasoning"] != true {
		t.Fatalf("last content = %#v, reasoning = %#v", last["content"], body["reasoning"])
	}
	if body["includeVeniceSystemPrompt"] != false {
		t.Fatalf("includeVeniceSystemPrompt = %#v", body["includeVeniceSystemPrompt"])
	}
}

func TestReasoningForMirrorsTheWebApp(t *testing.T) {
	plain := openAIRequest{ReasoningEffort: "xhigh"}
	none := openAIRequest{ReasoningEffort: "none"}
	withTools := openAIRequest{Tools: []json.RawMessage{json.RawMessage(`{}`)}}
	noneWithTools := openAIRequest{ReasoningEffort: "None", Tools: withTools.Tools}
	toggle := models.ReasoningMode{Supported: true, Toggle: true}
	always := models.ReasoningMode{Supported: true}
	cases := []struct {
		name       string
		req        openAIRequest
		mode       models.ReasoningMode
		known      bool
		wantOn     bool
		wantPrefix string
	}{
		{"no web list, effort set", plain, models.ReasoningMode{}, false, true, ""},
		{"no web list, none", none, models.ReasoningMode{}, false, false, ""},
		{"switch, on", plain, toggle, true, true, "/think "},
		{"switch, none", none, toggle, true, false, "/no_think "},
		{"switch, tools keep their prompt", withTools, toggle, true, true, ""},
		{"switch, none with tools", noneWithTools, toggle, true, false, "/no_think "},
		{"no switch stays on", none, always, true, true, ""},
		{"forced off", plain, models.ReasoningMode{Supported: true, Toggle: true, ForceOff: true}, true, false, ""},
		{"encrypted reasoning gets no prefix", none, models.ReasoningMode{Supported: true, Toggle: true, ForwardEncrypted: true}, true, false, ""},
		{"model without reasoning", plain, models.ReasoningMode{}, true, false, ""},
	}
	for _, tc := range cases {
		on, prefix := reasoningFor(tc.req, tc.mode, tc.known)
		if on != tc.wantOn || prefix != tc.wantPrefix {
			t.Errorf("%s: reasoningFor = %v, %q; want %v, %q", tc.name, on, prefix, tc.wantOn, tc.wantPrefix)
		}
	}
	prompt := prefixLastUserMessage([]map[string]string{{"role": "user", "content": "a"}, {"role": "assistant", "content": "b"}, {"role": "user", "content": "c"}}, "/no_think ")
	if prompt[0]["content"] != "a" || prompt[2]["content"] != "/no_think c" {
		t.Fatalf("prefixed prompt = %#v", prompt)
	}
}

func TestBuildVeniceRequestAddsToolInstructions(t *testing.T) {
	req := pluginapi.ExecutorRequest{
		Model: "zai-org-glm-5-2",
		Payload: []byte(`{
			"model":"zai-org-glm-5-2",
			"messages":[
				{"role":"system","content":"You are an agent."},
				{"role":"user","content":"Inspect files"}
			],
			"tools":[{
				"type":"function",
				"function":{
					"name":"list_files",
					"description":"List files",
					"parameters":{"type":"object","properties":{"path":{"type":"string"}}}
				}
			}],
			"tool_choice":"auto"
		}`),
	}
	_, raw, _, err := buildVeniceRequest(req)
	if err != nil {
		t.Fatalf("buildVeniceRequest error: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	systemPrompt := body["systemPrompt"].(string)
	if !strings.Contains(systemPrompt, "Tool calling is available") || !strings.Contains(systemPrompt, "list_files") {
		t.Fatalf("systemPrompt missing tool instructions: %s", systemPrompt)
	}
	prompt := body["prompt"].([]any)
	last := prompt[len(prompt)-1].(map[string]any)
	if strings.HasPrefix(last["content"].(string), "/think ") {
		t.Fatalf("tool-enabled request should not force /think: %#v", last["content"])
	}
	if !strings.HasSuffix(last["content"].(string), `Never use XML-style tool tags. Tool names: list_files.)`) {
		t.Fatalf("last message should end with the tool reminder and the tool names: %#v", last["content"])
	}
	if body["webEnabled"] != false {
		t.Fatalf("Venice web search must stay off when the client brings tools: %v", body["webEnabled"])
	}
	plain, _ := buildVeniceBody(openAIRequest{Messages: []openAIMessage{{Role: "user", Content: "Hallo"}}}, "m")
	if !strings.Contains(string(plain), `"webEnabled":true`) {
		t.Fatalf("a chat without tools keeps Venice web search: %s", plain)
	}
	if !strings.Contains(systemPrompt, "Never use XML-style tool tags") {
		t.Fatalf("systemPrompt should forbid native tool tags: %s", systemPrompt)
	}
}

func TestOpenAIStreamChunksConvertsVeniceStream(t *testing.T) {
	in := make(chan pluginapi.HTTPStreamChunk, 1)
	in <- pluginapi.HTTPStreamChunk{Payload: []byte(
		`data: {"kind":"meta","completion_id":"upstream-id"}` + "\n" +
			`{"kind":"status","content":"processing"}` + "\n" +
			`{"kind":"content","content":"processing"}` + "\n" +
			`{"kind":"content","reasoning_content":"thinking"}` + "\n" +
			`{"kind":"content","content":"hel"}` + "\n" +
			`data: {"kind":"content","content":"lo"}` + "\n",
	)}
	close(in)

	var frames []string
	req := openAIRequest{Model: "zai-org-glm-5.2", Messages: []openAIMessage{{Role: "user", Content: "hello"}}}
	for chunk := range openAIStreamChunks(context.Background(), in, "zai-org-glm-5.2", req) {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error: %v", chunk.Err)
		}
		// The host's translator to Claude's format drops chunks without "data:",
		// and its SSE deframer holds every chunk until a blank line ends it.
		if !strings.HasPrefix(string(chunk.Payload), "data: {") || !strings.HasSuffix(string(chunk.Payload), "}\n\n") {
			t.Fatalf("plugin stream chunk must be one complete SSE event: %q", string(chunk.Payload))
		}
		frames = append(frames, string(chunk.Payload))
	}
	joined := strings.Join(frames, "")
	if !strings.Contains(joined, `"object":"chat.completion.chunk"`) {
		t.Fatalf("stream did not contain OpenAI chunks: %s", joined)
	}
	if !strings.Contains(joined, `"reasoning_content":"thinking"`) {
		t.Fatalf("stream did not contain reasoning delta: %s", joined)
	}
	if !strings.Contains(joined, `"content":"hel"`) || !strings.Contains(joined, `"content":"lo"`) {
		t.Fatalf("stream did not contain content deltas: %s", joined)
	}
	if strings.Contains(joined, "processing") {
		t.Fatalf("stream leaked Venice status text: %s", joined)
	}
	if !strings.Contains(joined, `"usage"`) || !strings.Contains(joined, `"total_tokens"`) {
		t.Fatalf("stream did not contain usage chunk: %s", joined)
	}
	if strings.Contains(joined, `[DONE]`) {
		t.Fatalf("plugin stream should leave the terminal DONE marker to the host: %s", joined)
	}
}

func TestOpenAIStreamChunksConvertsToolCall(t *testing.T) {
	in := make(chan pluginapi.HTTPStreamChunk, 1)
	in <- pluginapi.HTTPStreamChunk{Payload: []byte(
		`data: {"kind":"content","content":"{\"tool_calls\":[{\"name\":\"list_files\",\"arguments\":{\"path\":\".\"}}]}"}` + "\n",
	)}
	close(in)

	var frames []string
	req := openAIRequest{
		Model:    "zai-org-glm-5.2",
		Messages: []openAIMessage{{Role: "user", Content: "inspect"}},
		Tools: []json.RawMessage{
			json.RawMessage(`{"type":"function","function":{"name":"list_files"}}`),
		},
	}
	for chunk := range openAIStreamChunks(context.Background(), in, "zai-org-glm-5.2", req) {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error: %v", chunk.Err)
		}
		frames = append(frames, string(chunk.Payload))
	}
	joined := strings.Join(frames, "")
	if !strings.Contains(joined, `"tool_calls"`) || !strings.Contains(joined, `"name":"list_files"`) {
		t.Fatalf("stream did not contain tool call delta: %s", joined)
	}
	if !strings.Contains(joined, `"finish_reason":"tool_calls"`) {
		t.Fatalf("stream did not finish with tool_calls: %s", joined)
	}
	if strings.Contains(joined, `"content":"{\\"tool_calls\\"`) {
		t.Fatalf("stream leaked tool JSON as content: %s", joined)
	}
}

func TestAggregateOpenAIResponse(t *testing.T) {
	raw := []byte(`{"kind":"meta","completion_id":"upstream-id"}` + "\n" +
		`{"kind":"status","content":"processing"}` + "\n" +
		`{"kind":"content","content":"processing"}` + "\n" +
		`{"kind":"content","content":"hel","reasoning_content":"r1"}` + "\n" +
		`{"kind":"content","content":"lo","reasoning_content":"r2"}` + "\n")
	req := openAIRequest{Model: "zai-org-glm-5.2", Messages: []openAIMessage{{Role: "user", Content: "hello"}}}
	out := aggregateOpenAIResponse(raw, "zai-org-glm-5.2", req)
	var body map[string]any
	if err := json.Unmarshal(out, &body); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if body["id"] != "upstream-id" {
		t.Fatalf("id = %#v", body["id"])
	}
	choice := body["choices"].([]any)[0].(map[string]any)
	message := choice["message"].(map[string]any)
	if message["content"] != "hello" {
		t.Fatalf("content = %#v", message["content"])
	}
	if strings.Contains(message["content"].(string), "processing") {
		t.Fatalf("content leaked status text: %#v", message["content"])
	}
	if message["reasoning_content"] != "r1r2" {
		t.Fatalf("reasoning = %#v", message["reasoning_content"])
	}
	usage := body["usage"].(map[string]any)
	if usage["total_tokens"].(float64) <= 0 {
		t.Fatalf("usage = %#v, want estimated tokens", usage)
	}
}

func TestAggregateOpenAIResponseWithToolCall(t *testing.T) {
	raw := []byte(`{"kind":"content","content":"{\"tool_calls\":[{\"name\":\"read_file\",\"arguments\":{\"path\":\"README.md\"}}]}"}` + "\n")
	req := openAIRequest{
		Model:    "zai-org-glm-5.2",
		Messages: []openAIMessage{{Role: "user", Content: "read readme"}},
		Tools: []json.RawMessage{
			json.RawMessage(`{"type":"function","function":{"name":"read_file"}}`),
		},
	}
	out := aggregateOpenAIResponse(raw, "zai-org-glm-5.2", req)
	var body map[string]any
	if err := json.Unmarshal(out, &body); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	choice := body["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason = %#v", choice["finish_reason"])
	}
	message := choice["message"].(map[string]any)
	calls := message["tool_calls"].([]any)
	call := calls[0].(map[string]any)
	fn := call["function"].(map[string]any)
	if fn["name"] != "read_file" || !strings.Contains(fn["arguments"].(string), "README.md") {
		t.Fatalf("tool call = %#v", call)
	}
	if message["content"] != nil {
		t.Fatalf("content = %#v, want nil for tool call", message["content"])
	}
}

func TestClientKeyLabelPrefersAlias(t *testing.T) {
	req := pluginapi.ExecutorRequest{
		Metadata: map[string]any{
			"api_key_id": "raw-key-id",
			"alias":      "team-build",
		},
		Headers: map[string][]string{
			"Authorization": {"Bearer secret-token"},
		},
	}
	if got := clientKeyLabel(req); got != "team-build" {
		t.Fatalf("clientKeyLabel = %q", got)
	}
	if got := clientKeyHash(req); got != sha256Hex("secret-token") {
		t.Fatalf("clientKeyHash = %q", got)
	}
}

func TestStreamEndsWithoutReaderWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	out := openAIStreamChunks(ctx, make(chan pluginapi.HTTPStreamChunk), "m", openAIRequest{})
	<-out // role chunk
	cancel()
	// A send after cancel would block forever once the ABI pump stopped reading.
	if chunk, ok := <-out; ok {
		t.Fatalf("chunk after cancel = %#v, want closed stream", chunk)
	}
}

func TestStreamEndsAtUpstreamError(t *testing.T) {
	in := make(chan pluginapi.HTTPStreamChunk, 1)
	in <- pluginapi.HTTPStreamChunk{Err: errors.New("upstream reset")}
	close(in)
	var chunks []pluginapi.ExecutorStreamChunk
	for chunk := range openAIStreamChunks(context.Background(), in, "m", openAIRequest{}) {
		chunks = append(chunks, chunk)
	}
	if len(chunks) != 2 || chunks[1].Err == nil {
		t.Fatalf("chunks = %d, last err = %v; want role chunk then the error, nothing after", len(chunks), chunks[len(chunks)-1].Err)
	}
}

// queuedClient answers each Venice request with the next queued body.
type queuedClient struct {
	bodies   []string
	requests [][]byte
}

func (c *queuedClient) Do(_ context.Context, req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	c.requests = append(c.requests, req.Body)
	body := c.bodies[0]
	c.bodies = c.bodies[1:]
	return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(body)}, nil
}

func (c *queuedClient) DoStream(context.Context, pluginapi.HTTPRequest) (pluginapi.HTTPStreamResponse, error) {
	return pluginapi.HTTPStreamResponse{}, errors.New("not used")
}

const freshStorage = `{"type":"venice","cookie":"__client=x","authorization":"Bearer t","authorization_expires_at":"2099-01-01T00:00:00Z"}`

const toolPayload = `{"model":"m","messages":[{"role":"user","content":"Liste /root"}],"tools":[{"type":"function","function":{"name":"list_files","parameters":{"type":"object"}}}]}`

const cutLeadIn = `{"kind":"content","content":"Ich prüfe zuerst den Ordner:"}`

func TestNeedsToolRepair(t *testing.T) {
	tools := openAIRequest{Tools: []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"list_files"}}`)}}
	none := tools
	none.ToolChoice = "none"
	textOnly := tools
	textOnly.Messages = []openAIMessage{{Role: "user", Content: "CRITICAL: Respond with TEXT ONLY. Do NOT call any tools."}}
	cases := []struct {
		name    string
		req     openAIRequest
		content string
		want    bool
	}{
		{"empty answer", tools, "", true},
		{"lead-in with colon", tools, "Ich prüfe zuerst den Ordner:", true},
		{"bold lead-in", tools, "**Ich prüfe zuerst:**", true},
		{"final answer", tools, "Fertig, die Datei ist angelegt.", false},
		{"tool call", tools, `{"tool_calls":[{"name":"list_files","arguments":{}}]}`, false},
		// GLM drops a brace behind complete arguments; the call is read without a repair round.
		{"broken tool-call json", tools, `{"tool_calls":[{"name":"run_command","arguments":{"command":"ls"}]}]}`, false},
		// Arguments that are cut off cannot be read, so they get the repair round.
		{"cut tool-call json", tools, `{"tool_calls":[{"name":"run_command","arguments":{"command":"ls`, true},
		{"native tool_call tag", tools, "<tool_call>{\"name\":\"list_files\"", true},
		{"deepseek dsml call", tools, deepseekDSMLCall, false},
		// A cut-off DSML call cannot be parsed, so it gets the repair round.
		{"cut deepseek dsml call", tools, "<｜DSML｜ calls>\n<｜DSML｜ invoke name=\"search_tools\">", true},
		// An announced step without its call did nothing; it gets the repair round.
		{"announced call", tools, "Ich rufe gleich list_files mit arguments auf.", true},
		{"prose about a tool", tools, "Die Funktion list_files liefert alle Dateien.", false},
		// Compaction asks for text only; its announcements stay text.
		{"announcement in a text-only turn", textOnly, "Ich lese jetzt die Datei.", false},
		{"no tools", openAIRequest{}, "", false},
		{"tool_choice none", none, "", false},
	}
	for _, tc := range cases {
		if got := needsToolRepair(tc.req, tc.content); got != tc.want {
			t.Errorf("%s: needsToolRepair = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// synctuneAnnouncement ended a GLM 5.3 turn in Claude Code: it announced the
// files to read, wrote no call, and the client took the turn as done.
const synctuneAnnouncement = "Ich lese jetzt die Kernmodule der Resolver-Kette, damit librespot sich sauber vor yt-dlp einfügt: state.rs (Audio-Auflösung), stream.rs, spotify.rs, downloads.rs und model.rs."

// synctuneSeparatedAnnouncement ended a turn after a compaction: "schließe ...
// ab" announces the files only through its separated particle.
const synctuneSeparatedAnnouncement = "Ich schließe die Code-Exploration ab: sync.rs (WS-Hub), config.rs, library.rs und die Web-Client-Anzeige für die Quellen-Kennzeichnung."

// synctuneCrateAnnouncement ended a turn although the announcement repair ran:
// both of its rounds asked without reasoning and got no call back.
const synctuneCrateAnnouncement = "Zuerst schaue ich mir die librespot-0.8-API in der lokalen Crate-Registry an (Session, Credentials, AudioFile), damit der neue Modul sofort korrekt kompiliert."

// synctuneSpotifyAnnouncement ended a turn on v0.8.22: its repair rounds took
// their own prompt for the user's request, so the anchor lost the task.
const synctuneSpotifyAnnouncement = "Ich baue jetzt die Spotify-Audioquelle ein. Zuerst lese ich die noch fehlenden Dateien (main.rs, api.rs komplett) und schaue mir die librespot-0.8-API in der lokalen Cargo-Registry an, damit der neue Modul sofort korrekt kompiliert."

func TestEndsWithAnnouncement(t *testing.T) {
	cases := []struct {
		content string
		want    bool
	}{
		{synctuneAnnouncement, true},
		{"Die Queue lädt jetzt aus dem Verlauf, und der Fehler beim Start ist behoben. Als Nächstes kommt der Spotify-Provider.\n\n" + synctuneAnnouncement, true},
		{"Let me read the file.", true},
		{"I'll now check the config.", true},
		{"Jetzt schaue ich mir state.rs an.", true},
		{"Perfekt! Ich lese jetzt stream.rs.", true},
		{"Gerne, ich lese jetzt stream.rs.", true},
		{"Ich prüfe jetzt diese Dateien:\n- a.rs\n- b.rs", true},
		{"Ich werde jetzt die Datei lesen.", true},
		{"**Ich baue den Provider jetzt ein.**", true},
		{"Ich empfehle Variante B.", false},
		{"Ich habe jetzt alles erledigt.", false},
		{"Let me know if you need anything else.", false},
		{"Soll ich die Datei jetzt lesen?", false},
		{"Wenn du willst, lese ich die Datei.", false},
		{"Ich lese die Datei nicht.", false},
		{"Ich werde das im Hinterkopf behalten.", false},
		{"Fertig, die Datei ist angelegt.", false},
		{"So startest du den Server:\n```\nich lese jetzt die datei.\n```", false},
		{synctuneSeparatedAnnouncement, true},
		{"Jetzt sehe ich mir state.rs an.", true},
		{"Ich sehe mir sync.rs (WS-Hub) und config.rs an.", true},
		{"Ich gehe die Module durch und prüfe die Imports.", true},
		{"Ich schließe jetzt die Analyse ab.", true},
		{"Ich nehme mir die Tests vor.", true},
		{"Ich werfe einen Blick auf library.rs.", true},
		{"Ich nehme an, dass es klappt.", false},
		{"Ich stelle fest, dass alles läuft.", false},
		{"Ich sehe das als Fehler an.", false},
		{"Ich schließe mich an.", false},
		{"Ich schließe die Analyse damit ab.", false},
		{"Ich gehe davon aus, dass es passt.", false},
		{"Ich sehe an zwei Stellen Potenzial.", false},
		{synctuneCrateAnnouncement, true},
		{synctuneSpotifyAnnouncement, true},
	}
	for _, tc := range cases {
		if got := endsWithAnnouncement(tc.content); got != tc.want {
			t.Errorf("endsWithAnnouncement(%q) = %v, want %v", tc.content, got, tc.want)
		}
	}
}

// An announced step keeps its text and gets the call behind it; the follow-up
// prompt, which names the step, goes first.
func TestAnnouncedStepGetsItsCall(t *testing.T) {
	req := openAIRequest{Tools: []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"list_files"}}`)}}
	call := `{"tool_calls":[{"name":"list_files","arguments":{}}]}`
	var prompts []string
	ask := func(_ context.Context, _ string, prompt string) (string, bool) {
		prompts = append(prompts, prompt)
		return call, true
	}
	content, err := repairAnswer(context.Background(), req, synctuneAnnouncement, "", ask)
	calls, ok := toolCallsFor(req, content)
	if err != nil || !ok || len(calls) != 1 || !strings.HasPrefix(content, synctuneAnnouncement) {
		t.Fatalf("content = %q (%v), want the announcement followed by its call", content, err)
	}
	if lead := proseBeforeToolCall(content); !strings.Contains(lead, "Kernmodule") {
		t.Errorf("lead = %q, want the announcement kept", lead)
	}
	if len(prompts) != 1 || !strings.HasPrefix(prompts[0], toolRepairFollowUpPrompt) {
		t.Errorf("prompts = %q, want the follow-up prompt first", prompts)
	}

	// Without a call in either round the announcement stays the answer.
	rounds := 0
	lost := func(context.Context, string, string) (string, bool) { rounds++; return "Mache ich.", true }
	content, err = repairAnswer(context.Background(), req, synctuneAnnouncement, "", lost)
	if err != nil || content != synctuneAnnouncement || rounds != 2 {
		t.Errorf("content = %q, rounds = %d (%v), want the announcement after two rounds", content, rounds, err)
	}

	// A call that is only in the reasoning is taken without a round.
	rounds = 0
	content, err = repairAnswer(context.Background(), req, synctuneAnnouncement, call, lost)
	if _, ok := toolCallsFor(req, content); err != nil || !ok || rounds != 0 || !strings.Contains(content, "Kernmodule") {
		t.Errorf("content = %q, rounds = %d (%v), want the reasoning's call behind the announcement", content, rounds, err)
	}
}

// librespotAnnouncement ended a turn on v0.8.26: the step comes after a clause
// closed by a semicolon, so the split at ": " never reached it.
const librespotAnnouncement = "Die API-Verifikation ist abgeschlossen; jetzt lese ich die Server-Quellen, die ich anfassen werde, und prüfe die verfügbaren librespot-Versionen."

func TestAnnouncementBehindClosedClause(t *testing.T) {
	cases := []struct {
		content string
		want    bool
	}{
		{librespotAnnouncement, true},
		{"Erledigt, jetzt lese ich state.rs.", true},
		{"Die Tests laufen – als Nächstes prüfe ich die Imports.", true},
		{"Fertig, ich habe alles geprüft.", false},
		{"Die Analyse ist abgeschlossen; soll ich die Datei jetzt lesen?", false},
		{"Die Analyse ist abgeschlossen; wenn du willst, lese ich die Datei.", false},
	}
	for _, tc := range cases {
		if got := endsWithAnnouncement(tc.content); got != tc.want {
			t.Errorf("endsWithAnnouncement(%q) = %v, want %v", tc.content, got, tc.want)
		}
	}
}

// German puts the verb second: after a leading phrase the step reads "kläre
// ich", not "ich kläre". This answer ended Claude Code's turn without a call.
const inversionAnnouncement = "Die Verifikation ist abgeschlossen; vor dem Schreiben von spotify_audio.rs kläre ich noch den letzten kritischen Punkt: wann genau check_catalogue feuert und ob der Pfad dann schon steht."

func TestInvertedAnnouncement(t *testing.T) {
	cases := []struct {
		content string
		want    bool
	}{
		{inversionAnnouncement, true},
		{"Jetzt fixe ich die bekannten Compile-Fehler in spotify_audio.rs (stray n, async AudioFile::open, instabiles stream_len, fehlende io-Traits, promote-Receiver, unbenutzte Imports, plus get_or_try_init → get_or_init, da die Zelle selbst schon Result hält) und lese parallel main.rs und state.rs für die Verdrahtung.", true},
		{"Vor dem Schreiben kläre ich noch den letzten Punkt.", true},
		{"Nach dem Build starte ich die Tests.", true},
		{"Deshalb lese ich jetzt main.rs.", true},
		{"Um das zu prüfen, lese ich main.rs.", true},
		{"Nach dem Lesen habe ich alles geprüft.", false},
		{"Bei Fragen helfe ich gerne weiter.", false},
		{"Für die Zukunft schlage ich vor, X zu nutzen.", false},
		{"Damit schließe ich die Analyse ab.", false},
		{"Zum Abschluss fasse ich zusammen.", false},
		{"Vor dem Commit lief ich die Tests.", false},
		{"Daher gehe ich davon aus, dass es funktioniert.", false},
		{"In Summe komme ich zu dem Schluss, dass X passt.", false},
		{"Bei Bedarf passe ich das gerne an.", false},
		{"Das Problem ist gelöst, wie ich jetzt sehe.", false},
		{"Für weitere Fragen stehe ich gerne zur Verfügung.", false},
	}
	for _, tc := range cases {
		if got := endsWithAnnouncement(tc.content); got != tc.want {
			t.Errorf("endsWithAnnouncement(%q) = %v, want %v", tc.content, got, tc.want)
		}
	}
}

// readTool offers Read with its schema, so a call without file_path is incomplete.
var readTool = openAIRequest{Tools: []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"Read","parameters":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}}}`)}}

// After long chats Venice sent Read {}; Claude Code failed all four calls and
// the turn ended after the model's next announcement.
func TestEmptyToolCallGetsRepaired(t *testing.T) {
	empty := `{"tool_calls":[{"name":"Read","arguments":{}}]}`
	full := `{"tool_calls":[{"name":"Read","arguments":{"file_path":"src/main.rs"}}]}`
	if !needsToolRepair(readTool, empty) {
		t.Errorf("needsToolRepair(%q) = false, want true", empty)
	}
	if needsToolRepair(readTool, full) {
		t.Errorf("needsToolRepair(%q) = true, want false", full)
	}
	if _, ok := usableToolCalls(readTool, empty); ok {
		t.Errorf("usableToolCalls(%q) took the empty call", empty)
	}

	// The repair round's complete call replaces the empty one.
	rounds := 0
	fixed := func(context.Context, string, string) (string, bool) { rounds++; return full, true }
	content, err := repairAnswer(context.Background(), readTool, empty, "", fixed)
	calls, ok := toolCallsFor(readTool, content)
	if err != nil || !ok || len(calls) != 1 || !strings.Contains(calls[0].Function.Arguments, "src/main.rs") || rounds != 1 {
		t.Fatalf("content = %q, rounds = %d (%v), want the repaired call", content, rounds, err)
	}

	// A round that brings the empty call again is no repair.
	rounds = 0
	again := func(context.Context, string, string) (string, bool) { rounds++; return empty, true }
	content, err = repairAnswer(context.Background(), readTool, empty, "", again)
	if err != nil || content != empty || rounds != 2 {
		t.Errorf("content = %q, rounds = %d (%v), want the original after two rounds", content, rounds, err)
	}

	// When the repair fails, the original call still goes out; the client's
	// error tells the model what was missing.
	failed := func(context.Context, string, string) (string, bool) { return "", false }
	content, err = repairAnswer(context.Background(), readTool, empty, "", failed)
	if err != nil || content != empty {
		t.Errorf("content = %q (%v), want the original call", content, err)
	}

	// A complete call needs no round.
	rounds = 0
	content, err = repairAnswer(context.Background(), readTool, full, "", fixed)
	if err != nil || content != full || rounds != 0 {
		t.Errorf("content = %q, rounds = %d (%v), want the call untouched", content, rounds, err)
	}
}

// deepseekDSMLCall is DeepSeek V4.1 Flash's raw answer from an OpenWebUI terminal chat.
const deepseekDSMLCall = "<｜DSML｜ calls>\n<｜DSML｜ invoke name=\"search_tools\">\n<｜DSML｜ parameter name=\"query\" string=\"true\">run shell command terminal exec</｜DSML｜ parameter>\n</｜DSML｜ invoke>\n</｜DSML｜ calls>"

func TestParseToolCallsReadsDeepSeekDSML(t *testing.T) {
	calls, ok := parseToolCalls(deepseekDSMLCall)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "search_tools" || calls[0].Function.Arguments != `{"query":"run shell command terminal exec"}` {
		t.Fatalf("calls = %#v, ok = %v", calls, ok)
	}
	// Official spelling with ASCII bars, two invokes, and JSON values marked string="false".
	text := `<|DSML|function_calls>
<|DSML|invoke name="call_tool">
<|DSML|parameter name="calls" string="false">[{"tool_name":"run_command","params":"{\"command\":\"ls\"}"}]</|DSML|parameter>
<|DSML|parameter name="count" string="false">2</|DSML|parameter>
</|DSML|invoke>
<|DSML|invoke name="list_files"></|DSML|invoke>
</|DSML|function_calls>`
	calls, ok = parseToolCalls(text)
	if !ok || len(calls) != 2 || calls[0].Function.Name != "call_tool" || calls[1].Function.Name != "list_files" || calls[1].Function.Arguments != "{}" {
		t.Fatalf("calls = %#v, ok = %v", calls, ok)
	}
	var args struct {
		Calls []map[string]string `json:"calls"`
		Count int                 `json:"count"`
	}
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil || args.Count != 2 || len(args.Calls) != 1 || args.Calls[0]["tool_name"] != "run_command" {
		t.Fatalf("call_tool arguments = %s (%v)", calls[0].Function.Arguments, err)
	}
}

// brokenCallTool has the shape of a DeepSeek answer in an OpenWebUI terminal chat:
// the params object sits unescaped in a string, a ] replaces its closing quote,
// and the answer repeats the call.
const brokenCallTool = `{"tool_calls":[{"name":"call_tool","arguments":{"calls":[{"tool_name":"run_command","params":"{"command": "ssh host 'docker ps --format \"{{.Names}} | {{.Status}}\" 2>&1'", "wait": "30"}]}]}}]}

{"tool_calls":[{"name":"call_tool","arguments":{"calls":[{"tool_name":"run_command","params":"{"command": "ssh host 'docker ps --format \"{{.Names}} | {{.Status}}\" 2>&1'", "wait": "30"}]}]}}]}`

func TestParseToolCallsRescuesBrokenCallTool(t *testing.T) {
	calls, ok := parseToolCalls(brokenCallTool)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "call_tool" {
		t.Fatalf("calls = %#v, ok = %v", calls, ok)
	}
	var args struct {
		Calls []struct {
			ToolName string `json:"tool_name"`
			Params   string `json:"params"`
		} `json:"calls"`
	}
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil || len(args.Calls) != 1 || args.Calls[0].ToolName != "run_command" {
		t.Fatalf("arguments = %s (%v)", calls[0].Function.Arguments, err)
	}
	var params map[string]string
	if err := json.Unmarshal([]byte(args.Calls[0].Params), &params); err != nil || params["command"] != `ssh host 'docker ps --format "{{.Names}} | {{.Status}}" 2>&1'` || params["wait"] != "30" {
		t.Fatalf("params = %s (%v)", args.Calls[0].Params, err)
	}
	// Models are told to send params as an object; OpenWebUI still gets the JSON string it expects.
	calls, ok = parseToolCalls(`{"tool_calls":[{"name":"call_tool","arguments":{"calls":[{"tool_name":"list_files","params":{"path":"/root"}}]}}]}`)
	if !ok || !strings.Contains(calls[0].Function.Arguments, `"params":"{\"path\":\"/root\"}"`) {
		t.Fatalf("object params = %#v", calls)
	}
	callTool := openAIRequest{Tools: []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"call_tool"}}`)}}
	listFiles := openAIRequest{Tools: []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"list_files"}}`)}}
	if !strings.Contains(toolInstructions(callTool), `write each "params" value as a plain JSON object`) || strings.Contains(toolInstructions(listFiles), "call_tool") {
		t.Fatal("the params hint belongs exactly to requests offering call_tool")
	}
}

// unescapedArguments is a tool call seen in Claude Code: prose, then arguments
// written as strings whose quotes the model did not escape.
const unescapedArguments = "Als Nächstes suche ich nach „Nrich“ (Firmen, Vereine).\n\n" +
	`{"tool_calls":[{"name":"WebSearch","arguments":"{"query":"\"Nrich\" Bernsdorf Sachsen"}"},{"name":"WebSearch","arguments":"{"query":"\"Nrich\" Kamenz"}"},{"name":"WebSearch","arguments":"{"query":"\"Nrich\" Kamenz"}"}]}`

func TestParseToolCallsRescuesUnescapedArguments(t *testing.T) {
	calls, ok := parseToolCalls(unescapedArguments)
	if !ok || len(calls) != 2 {
		t.Fatalf("calls = %#v, ok = %v", calls, ok)
	}
	for i, want := range []string{`"Nrich" Bernsdorf Sachsen`, `"Nrich" Kamenz`} {
		var args map[string]string
		if err := json.Unmarshal([]byte(calls[i].Function.Arguments), &args); err != nil || calls[i].Function.Name != "WebSearch" || args["query"] != want {
			t.Fatalf("call %d = %#v (%v)", i, calls[i], err)
		}
	}
	// Braces in the prose must not hide a valid call behind it.
	calls, ok = parseToolCalls("Plan: {a} [b] {c}\n\n" + `{"tool_calls":[{"name":"Read","arguments":{"file_path":"/x"}}]}`)
	if !ok || len(calls) != 1 || calls[0].Function.Arguments != `{"file_path":"/x"}` {
		t.Fatalf("behind braces = %#v, ok = %v", calls, ok)
	}
	// A call that stays unreadable behind prose is still sent back for repair.
	req := openAIRequest{Tools: []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"WebSearch"}}`)}}
	if !needsToolRepair(req, "Ich suche jetzt.\n\n"+`{"tool_calls":[{"name":"WebSearch","arguments":{"query":"x`) {
		t.Fatal("a cut call behind prose needs repair")
	}
	if needsToolRepair(req, `Antwort: die Option "tool_calls" steuert das.`) {
		t.Fatal("prose that only mentions tool_calls needs no repair")
	}
}

// claudeCodeTools is a request offering tools the way Claude Code names them.
var claudeCodeTools = openAIRequest{Tools: []json.RawMessage{
	json.RawMessage(`{"type":"function","function":{"name":"Read"}}`),
	json.RawMessage(`{"type":"function","function":{"name":"WebSearch"}}`),
	json.RawMessage(`{"type":"function","function":{"name":"mcp__camoufox__navigate"}}`),
}}

func TestToolCallsForMatchesOfferedNames(t *testing.T) {
	cases := []struct{ written, want string }{
		{"Read", "Read"},
		{"functions.Read", "Read"},
		{"default_api:WebSearch", "WebSearch"},
		{"web_search", "WebSearch"},
		{"MCP__CAMOUFOX__NAVIGATE", "mcp__camoufox__navigate"},
		// An unknown tool in the wrapper still goes out; the client's error tells the model.
		{"Bash", "Bash"},
	}
	for _, tc := range cases {
		calls, ok := toolCallsFor(claudeCodeTools, `{"tool_calls":[{"name":"`+tc.written+`","arguments":{}}]}`)
		if !ok || calls[0].Function.Name != tc.want {
			t.Errorf("%s: calls = %#v, ok = %v, want %s", tc.written, calls, ok, tc.want)
		}
	}
	// JSON data with a "name" field is an answer, not a call.
	for _, data := range []string{`[{"name":"Max","alter":3},{"name":"Eva","alter":5}]`, `{"name":"Max","alter":3}`} {
		if calls, ok := toolCallsFor(claudeCodeTools, data); ok {
			t.Errorf("%s became calls %#v", data, calls)
		}
		if needsToolRepair(claudeCodeTools, data) {
			t.Errorf("%s needs no repair", data)
		}
	}
}

func TestToolChoiceNoneSwitchesToolCallsOff(t *testing.T) {
	none := claudeCodeTools
	none.ToolChoice = "none"
	none.Messages = []openAIMessage{{Role: "user", Content: "Fass zusammen."}}
	if system, prompt := splitMessages(none); strings.Contains(system, "Tool calling") || strings.Contains(prompt[0]["content"], "Tool reminder") {
		t.Fatalf("tool_choice none still asks for calls: %q / %q", system, prompt[0]["content"])
	}
	call := `{"tool_calls":[{"name":"Read","arguments":{"file_path":"/a"}}]}`
	if strings.Contains(string(openAICompletion(call, "", "id", "m", none)), `"tool_calls":[{"id"`) {
		t.Fatal("tool_choice none turned the answer into a tool call")
	}
	// With tool results in the history, a call there gets the final-answer round.
	none.Messages = append(none.Messages, openAIMessage{Role: "tool", ToolCallID: "c1", Content: "x"})
	if !needsFinalAnswer(none, call) {
		t.Fatal("a call after tool results with tool_choice none needs a plain answer")
	}
}

func TestToolCallKeepsProseAndForgivesTrailingCommas(t *testing.T) {
	cases := []struct{ content, prose string }{
		{"Ich lese die Datei [1].\n\n" + `{"tool_calls":[{"name":"Read","arguments":{"file_path":"/a",},},]}`, "Ich lese die Datei [1]."},
		{"Ich lese die Datei.\n```json\n" + `{"tool_calls":[{"name":"Read","arguments":{"file_path":"/a"}}]}` + "\n```", "Ich lese die Datei."},
		{"Erst lesen:\n" + `[{"name":"Read","arguments":{"file_path":"/a"}}]`, "Erst lesen:"},
		{`{"tool_calls":[{"name":"Read","arguments":{"file_path":"/a"}}]}`, ""},
	}
	for _, tc := range cases {
		var out struct {
			Choices []struct {
				Message struct {
					Content   *string          `json:"content"`
					ToolCalls []openAIToolCall `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(openAICompletion(tc.content, "", "id", "m", claudeCodeTools), &out); err != nil {
			t.Fatal(err)
		}
		message := out.Choices[0].Message
		if len(message.ToolCalls) != 1 || message.ToolCalls[0].Function.Arguments != `{"file_path":"/a"}` {
			t.Errorf("%q: tool calls = %#v", tc.content, message.ToolCalls)
		}
		got := ""
		if message.Content != nil {
			got = *message.Content
		}
		if got != tc.prose || (tc.prose == "" && message.Content != nil) {
			t.Errorf("%q: content = %q, want %q", tc.content, got, tc.prose)
		}
	}
}

func TestStreamSendsReasoningLiveAndProseWithToolCall(t *testing.T) {
	in := make(chan pluginapi.HTTPStreamChunk, 3)
	in <- pluginapi.HTTPStreamChunk{Payload: []byte(`{"kind":"content","reasoning_content":"Ich brauche die Datei."}` + "\n")}
	in <- pluginapi.HTTPStreamChunk{Payload: []byte(`{"kind":"content","content":"Ich lese sie.\n\n{\"tool_calls\":[{\"name\":\"functions.Read\","}` + "\n")}
	in <- pluginapi.HTTPStreamChunk{Payload: []byte(`{"kind":"content","content":"\"arguments\":{\"file_path\":\"/a\"}}]}"}` + "\n")}
	close(in)
	var frames []string
	for chunk := range openAIStreamChunks(context.Background(), in, "m", claudeCodeTools) {
		frames = append(frames, string(chunk.Payload))
	}
	joined := strings.Join(frames, "\n")
	if len(frames) < 2 || !strings.Contains(frames[1], `"reasoning_content":"Ich brauche die Datei."`) {
		t.Fatalf("reasoning did not stream first: %s", joined)
	}
	if strings.Count(joined, "Ich brauche die Datei.") != 1 {
		t.Fatalf("reasoning sent twice: %s", joined)
	}
	prose := strings.Index(joined, `"content":"Ich lese sie."`)
	call := strings.Index(joined, `"name":"Read"`)
	if prose < 0 || call < 0 || prose > call || !strings.Contains(joined, `"finish_reason":"tool_calls"`) || strings.Contains(joined, `\"tool_calls\"`) {
		t.Fatalf("stream = %s, want the prose, then the Read call", joined)
	}
}

func TestParseToolCallsJoinsSeveralObjects(t *testing.T) {
	text := "Erst lese ich die Datei.\n" + `{"tool_calls":[{"name":"Read","arguments":{"file_path":"/a"}}]}` +
		"\nDann suche ich.\n" + `{"tool_calls":[{"name":"WebSearch","arguments":"{"query":"\"x\" y"}"}]}` +
		"\nNochmal:\n" + `{"tool_calls":[{"name":"Read","arguments":{"file_path":"/a"}}]}`
	calls, ok := parseToolCalls(text)
	if !ok || len(calls) != 2 || calls[0].Function.Name != "Read" || calls[1].Function.Arguments != `{"query":"\"x\" y"}` {
		t.Fatalf("calls = %#v, ok = %v", calls, ok)
	}
}

// shellTools offers Bash and PowerShell with the same arguments, as Claude Code
// does on Windows, and Read.
func shellTools(history ...openAIMessage) openAIRequest {
	shell := `{"type":"object","properties":{"command":{"type":"string"},"description":{"type":"string"},"timeout":{"type":"number"}},"required":["command"]}`
	return openAIRequest{
		Messages: append([]openAIMessage{{Role: "user", Content: "Prüf den Player."}}, history...),
		Tools: []json.RawMessage{
			json.RawMessage(`{"type":"function","function":{"name":"Bash","parameters":` + shell + `}}`),
			json.RawMessage(`{"type":"function","function":{"name":"PowerShell","parameters":` + shell + `}}`),
			json.RawMessage(`{"type":"function","function":{"name":"Read","parameters":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}}}`),
		},
	}
}

// DeepSeek, after a compacted chat, wrote calls without a name and without the
// closing brackets, in both of these forms; all three repair rounds failed.
func TestNamelessUnclosedCallsAreRead(t *testing.T) {
	usedBash := openAIMessage{Role: "assistant", ToolCalls: []openAIToolCall{{ID: "c1", Type: "function", Function: openAIFunctionCall{Name: "Bash", Arguments: `{"command":"ls"}`}}}}
	req := shellTools(usedBash, openAIMessage{Role: "tool", ToolCallID: "c1", Content: "player.js"})
	const command = `{"command":"cd web/js && sed -n '30,45p' player.js","description":"Verify thumbbar call site"}`
	for name, content := range map[string]string{
		"object, no name":  "Die Verdrahtung ist komplett.\n\nIch schaue mir jetzt den Player-Code an.\n\n" + `{"tool_calls":{"arguments":` + command + `}`,
		"list, no closers": `{"tool_calls":[{"arguments":` + command + `}`,
	} {
		calls, ok := toolCallsFor(req, content)
		var args map[string]string
		if !ok || len(calls) != 1 || calls[0].Function.Name != "Bash" || json.Unmarshal([]byte(calls[0].Function.Arguments), &args) != nil ||
			args["command"] != "cd web/js && sed -n '30,45p' player.js" || args["description"] != "Verify thumbbar call site" {
			t.Errorf("%s: calls = %#v, ok = %v", name, calls, ok)
		}
	}
	// One schema fits: no history needed.
	if calls, ok := toolCallsFor(req, `{"tool_calls":[{"arguments":{"file_path":"/a"}}]}`); !ok || calls[0].Function.Name != "Read" {
		t.Errorf("Read = %#v, ok = %v", calls, ok)
	}
	// Bash and PowerShell both fit and neither was called: no guess, a repair round.
	fresh := shellTools()
	if _, ok := toolCallsFor(fresh, `{"tool_calls":[{"arguments":{"command":"ls"}}]}`); ok || !needsToolRepair(fresh, `{"tool_calls":[{"arguments":{"command":"ls"}}]}`) {
		t.Error("an ambiguous nameless call must go to the repair round")
	}
	// Arguments no schema takes are no call.
	if _, ok := toolCallsFor(req, `{"tool_calls":[{"arguments":{"url":"x"}}]}`); ok {
		t.Error("arguments that fit no tool must not become a call")
	}
}

// Explaining a test, the model quoted the GLM text it had written; read as a
// call, Claude Code ran Read /a.rs four times in a row. Quoted code with more
// text after it is no call; a fenced call at the very end still is, and a real
// call keeps the backticks in its arguments.
func TestQuotedCodeIsNoCall(t *testing.T) {
	req := shellTools()
	for name, answer := range map[string]string{
		"glm in a fence": "Fertig. Der Test übergibt den Text als Raw-String:\n```go\ntext := `<tool_call>Read<arg_key>file_path</arg_key><arg_value>/a.rs</arg_value></tool_call>`\n```\nund prüft genau einen Aufruf.",
		"json inline":    "Das Format ist `{\"tool_calls\":[{\"name\":\"Read\",\"arguments\":{\"file_path\":\"/a\"}}]}` und wird vom Plugin gelesen.",
		"json in fence":  "Beispiel:\n```json\n{\"tool_calls\":[{\"name\":\"Read\",\"arguments\":{\"file_path\":\"/a\"}}]}\n```\nSo sieht ein Aufruf aus.",
	} {
		if calls, ok := toolCallsFor(req, answer); ok {
			t.Errorf("%s: read as calls %#v", name, calls)
		}
		if needsToolRepair(req, answer) {
			t.Errorf("%s: a finished answer must not get a repair round", name)
		}
	}
	// A call wrapped in a fence at the very end is a call.
	if calls, ok := toolCallsFor(req, "Ich lese die Datei:\n```json\n{\"tool_calls\":[{\"name\":\"Read\",\"arguments\":{\"file_path\":\"/a\"}}]}\n```"); !ok || calls[0].Function.Name != "Read" {
		t.Errorf("fenced call at the end = %#v, ok = %v", calls, ok)
	}
	// Backticks inside a real call's arguments stay as written.
	write := `{"tool_calls":[{"name":"Read","arguments":{"file_path":"/a"}},{"name":"Bash","arguments":{"command":"echo 'Nutze ` + "`go test`" + ` und ` + "`go vet`" + `'","description":"x"}}]}`
	calls, ok := toolCallsFor(req, write)
	if !ok || len(calls) != 2 || !strings.Contains(calls[1].Function.Arguments, "`go test` und `go vet`") {
		t.Errorf("backticks in arguments = %#v, ok = %v", calls, ok)
	}
}

// deepseek-v4-1-flash-uncensored wrapped the arguments once more in a Claude
// Code run; Claude Code found no command and refused three calls in a row.
func TestNestedArgumentsAreUnwrapped(t *testing.T) {
	req := shellTools()
	for name, content := range map[string]string{
		"arguments":      `{"tool_calls":[{"name":"Bash","arguments":{"arguments":{"command":"go vet ./...","description":"vet"}}}]}`,
		"name and input": `{"tool_calls":[{"name":"Bash","arguments":{"name":"Bash","input":{"command":"go vet ./...","description":"vet"}}}]}`,
		"parameters":     `{"tool_calls":[{"name":"Bash","arguments":{"parameters":{"command":"go vet ./...","description":"vet"}}}]}`,
		// Seen in the second run: the wrapper held a JSON string with a stray brace.
		"string wrapper": `{"tool_calls":[{"name":"Bash","arguments":{"arguments":"{\"command\": \"go vet ./...\", \"description\": \"vet\"}}"}}]}`,
	} {
		calls, ok := toolCallsFor(req, content)
		if !ok || calls[0].Function.Arguments != `{"command":"go vet ./...","description":"vet"}` {
			t.Errorf("%s: calls = %#v, ok = %v", name, calls, ok)
		}
	}
	// Claude's own field names for the arguments: read as none, Bash {} failed.
	for _, key := range []string{"input", "parameters"} {
		content := `{"tool_calls":[{"name":"Bash","` + key + `":{"command":"go vet ./...","description":"vet"}}]}`
		if calls, ok := toolCallsFor(req, content); !ok || calls[0].Function.Arguments != `{"command":"go vet ./...","description":"vet"}` {
			t.Errorf("%s: calls = %#v, ok = %v", key, calls, ok)
		}
	}
	// A wrapper beside other arguments, or one the schema takes, stays.
	for _, keep := range []string{
		`{"tool_calls":[{"name":"Bash","arguments":{"command":"ls","input":{"x":1}}}]}`,
		`{"tool_calls":[{"name":"Bash","arguments":{"name":"Other","arguments":{"command":"ls"}}}]}`,
	} {
		calls, _ := toolCallsFor(req, keep)
		var want map[string]any
		_ = json.Unmarshal([]byte(keep), &want)
		wantArgs, _ := json.Marshal(want["tool_calls"].([]any)[0].(map[string]any)["arguments"])
		if calls[0].Function.Arguments != string(wantArgs) {
			t.Errorf("changed %s to %s", wantArgs, calls[0].Function.Arguments)
		}
	}
	withArgumentsField := openAIRequest{Tools: []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"Run","parameters":{"type":"object","properties":{"arguments":{"type":"object"}}}}}`)}}
	if calls, _ := toolCallsFor(withArgumentsField, `{"tool_calls":[{"name":"Run","arguments":{"arguments":{"a":1}}}]}`); calls[0].Function.Arguments != `{"arguments":{"a":1}}` {
		t.Errorf("a schema field named arguments was unwrapped: %s", calls[0].Function.Arguments)
	}
}

// The model wrote the description into the command, escaped as if the whole
// arguments object were a string; Bash ran `... stream.rs", "description": ...}`.
func TestSmuggledArgumentsAreUnpacked(t *testing.T) {
	req := shellTools()
	smuggled := `{"tool_calls":[{"name":"Bash","arguments":{"command":"cd server && cat src/downloads.rs && echo '=== stream.rs ===' && cat src/stream.rs\", \"description\": \"Read downloads and stream\"}"}}]}`
	calls, ok := toolCallsFor(req, smuggled)
	var args map[string]string
	if !ok || json.Unmarshal([]byte(calls[0].Function.Arguments), &args) != nil {
		t.Fatalf("calls = %#v, ok = %v", calls, ok)
	}
	if args["command"] != "cd server && cat src/downloads.rs && echo '=== stream.rs ===' && cat src/stream.rs" || args["description"] != "Read downloads and stream" {
		t.Fatalf("arguments = %#v", args)
	}
	// Without the closing brace the rest is taken all the same.
	calls, _ = toolCallsFor(req, `{"tool_calls":[{"name":"Bash","arguments":{"command":"ls\", \"description\": \"List\""}}]}`)
	if !strings.Contains(calls[0].Function.Arguments, `"description":"List"`) {
		t.Errorf("unclosed rest = %s", calls[0].Function.Arguments)
	}
	// Quotes that belong to the command stay, and so do keys the schema lacks.
	for _, keep := range []string{
		`{"tool_calls":[{"name":"Bash","arguments":{"command":"jq '{\"command\":\"x\", \"description\":\"y\"}' f.json"}}]}`,
		`{"tool_calls":[{"name":"Bash","arguments":{"command":"echo \"a\", \"url\": \"b\""}}]}`,
		`{"tool_calls":[{"name":"Bash","arguments":{"command":"grep \"x\" f"}}]}`,
	} {
		calls, ok := toolCallsFor(req, keep)
		var want map[string]any
		_ = json.Unmarshal([]byte(keep), &want)
		wantArgs, _ := json.Marshal(want["tool_calls"].([]any)[0].(map[string]any)["arguments"])
		if !ok || calls[0].Function.Arguments != string(wantArgs) {
			t.Errorf("changed %s to %s", wantArgs, calls[0].Function.Arguments)
		}
	}
}

// After /compact, Claude Code's summary comes first and ends with "pick up the
// last task"; the user's new request then lies behind a long tool loop.
func TestCurrentRequestNoteAnchorsTheLatestRequest(t *testing.T) {
	summary := openAIMessage{Role: "user", Content: compactionSummaryStart + " that ran out of context.\n7. Pending Tasks: Spotify einbauen\nPick up the last task as if the break never happened."}
	request := openAIMessage{Role: "user", Content: []any{
		map[string]any{"type": "text", "text": "<system-reminder>\nskills used earlier\n</system-reminder>"},
		map[string]any{"type": "text", "text": "fix das 2: die Warteschlange ist der Verlauf. Kein <tool_call> bitte."},
	}}
	call := openAIMessage{Role: "assistant", ToolCalls: []openAIToolCall{{ID: "c1", Type: "function", Function: openAIFunctionCall{Name: "Bash", Arguments: `{"command":"ls"}`}}}}
	result := openAIMessage{Role: "tool", ToolCallID: "c1", Content: "queue.rs"}
	req := shellTools()
	req.Messages = []openAIMessage{summary, {Role: "assistant", Content: "Alle drei Funktionen sind fertig."}, request, call, result}

	_, prompt := splitMessages(req)
	last := prompt[len(prompt)-1]["content"]
	note := strings.Index(last, "(Current request:")
	if note < 0 || note > strings.Index(last, "(Tool reminder:") {
		t.Fatalf("last message lacks the anchor before the tool reminder:\n%s", last)
	}
	for _, want := range []string{"fix das 2: die Warteschlange ist der Verlauf.", "made 1 tool call", "do not repeat a call", "do not override this request"} {
		if !strings.Contains(last[note:], want) {
			t.Errorf("anchor lacks %q:\n%s", want, last[note:])
		}
	}
	// "Background" wording made DeepSeek redo the calls it had made.
	for _, unwanted := range []string{"skills used earlier", "Pending Tasks", "<tool_call>", "background"} {
		if strings.Contains(last[note:], unwanted) {
			t.Errorf("anchor repeats %q:\n%s", unwanted, last[note:])
		}
	}

	// A tool loop without a summary gets the anchor without the summary note.
	req.Messages = []openAIMessage{request, call, result}
	if note := currentRequestNote(req); !strings.Contains(note, "fix das 2") || strings.Contains(note, "summary") {
		t.Errorf("tool-loop anchor = %q", note)
	}
	// A request that is the last message needs no anchor, nor does a chat without tools.
	req.Messages = []openAIMessage{request}
	if note := currentRequestNote(req); note != "" {
		t.Errorf("anchor for the last message = %q", note)
	}
	if note := currentRequestNote(openAIRequest{Messages: []openAIMessage{summary, request, result}}); note != "" {
		t.Errorf("anchor without tools = %q", note)
	}
}

// A repair round sends its prompt as the last user message. On v0.8.22 the
// anchor took that prompt for the user's request, so the round lost the task.
func TestRepairRoundKeepsTheUsersRequest(t *testing.T) {
	request := openAIMessage{Role: "user", Content: "Baue librespot als Audioquelle ein."}
	call := openAIMessage{Role: "assistant", ToolCalls: []openAIToolCall{{ID: "c1", Type: "function", Function: openAIFunctionCall{Name: "Bash", Arguments: `{"command":"ls"}`}}}}
	result := openAIMessage{Role: "tool", ToolCallID: "c1", Content: "main.rs\napi.rs"}
	partial := openAIMessage{Role: "assistant", Content: synctuneSpotifyAnnouncement}
	prompts := map[string]string{
		"cut":           toolRepairPrompt,
		"cut with plan": withRepairPlan(toolRepairPrompt, "Next I read main.rs <tool_call>"),
		"announce":      toolRepairFollowUpPrompt,
		"final":         finalAnswerPrompt,
	}
	for name, prompt := range prompts {
		req := shellTools()
		req.Messages = []openAIMessage{request, call, result, partial, {Role: "user", Content: prompt}}
		index, text := latestUserRequest(req.Messages)
		if index != 0 || text != "Baue librespot als Audioquelle ein." {
			t.Errorf("%s: latestUserRequest = %d, %q", name, index, text)
		}
		note := currentRequestNote(req)
		for _, want := range []string{"Baue librespot als Audioquelle ein.", "made 1 tool call"} {
			if !strings.Contains(note, want) {
				t.Errorf("%s: anchor lacks %q:\n%s", name, want, note)
			}
		}
		if strings.Contains(note, "cut off") || strings.Contains(note, "announced a step") {
			t.Errorf("%s: anchor quotes the repair prompt:\n%s", name, note)
		}
		// The repair prompt stays a tool round; only the user's own words can
		// make a request text-only.
		if textOnlyRequest(req) {
			t.Errorf("%s: repair round taken as text-only", name)
		}
	}

	// Claude Code's compaction request stays text-only.
	compact := shellTools()
	compact.Messages = []openAIMessage{request, call, result, {Role: "user", Content: "Your task is to create a detailed summary. Do NOT call any tools."}}
	if !textOnlyRequest(compact) {
		t.Error("compaction request no longer text-only")
	}
}

func TestRepairPromptKind(t *testing.T) {
	cases := map[string]string{
		toolRepairPrompt: "cut",
		withRepairPlan(toolRepairPrompt, "I read main.rs next."): "cut",
		toolRepairFollowUpPrompt:                                 "announce",
		finalAnswerPrompt:                                        "final",
		"Baue librespot als Audioquelle ein.":                    "",
		"Your previous reply was cut off, weiter so.":            "",
	}
	for text, want := range cases {
		if got := repairPromptKind(text); got != want {
			t.Errorf("repairPromptKind(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestLogSnippetShortensAndDefuses(t *testing.T) {
	text := "  <tool_call>" + strings.Repeat("ä", 100) + "<function=Bash>  "
	head := logSnippet(text, 20, false)
	tail := logSnippet(text, 20, true)
	if !strings.HasSuffix(head, "…") || len([]rune(head)) != 21 || !strings.HasPrefix(head, "tool_call") {
		t.Errorf("head = %q", head)
	}
	if !strings.HasPrefix(tail, "…") || len([]rune(tail)) != 21 || !strings.HasSuffix(tail, "functionBash>") {
		t.Errorf("tail = %q", tail)
	}
	for _, snippet := range []string{head, tail, logSnippet(text, 1000, false)} {
		for _, marker := range veniceCutMarkers {
			if strings.Contains(snippet, marker) {
				t.Errorf("snippet %q holds cut marker %q", snippet, marker)
			}
		}
	}
	if got := logSnippet(" kurz ", 20, false); got != "kurz" {
		t.Errorf("short snippet = %q", got)
	}
}

// The repair log names each round, so the journal shows why a turn ended.
func TestRepairRoundsAreLogged(t *testing.T) {
	var log strings.Builder
	repairLog = &log
	defer func() { repairLog = io.Discard }()
	announcement := `{"kind":"content","content":` + mustJSON(t, synctuneSpotifyAnnouncement) + `}`
	client := &queuedClient{bodies: []string{announcement, `{"kind":"content","content":""}`, listFilesCall}}
	if _, err := executeFinish(t, client, announcementPayload); err != nil {
		t.Fatalf("execute: %v", err)
	}
	for _, want := range []string{"venice repair: start kind=announce", "venice repair: try kind=announce effort=none", "parsed=false", "parsed=true", "venice repair: fixed kind=announce"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, log.String())
		}
	}
}

// turnLimitClient answers like Venice: "userPromptTooLong" when the system
// prompt plus the last message exceed limit, otherwise a Read call.
type turnLimitClient struct {
	limit int
	turns []int
}

func (c *turnLimitClient) answer(body []byte) (int, []byte) {
	var payload struct {
		SystemPrompt string              `json:"systemPrompt"`
		Prompt       []map[string]string `json:"prompt"`
	}
	_ = json.Unmarshal(body, &payload)
	turn := len(payload.SystemPrompt) + len(payload.Prompt[len(payload.Prompt)-1]["content"])
	c.turns = append(c.turns, turn)
	if turn > c.limit {
		return 413, []byte(`{"error":"userPromptTooLong"}`)
	}
	return 200, []byte(`{"kind":"content","content":"{\"tool_calls\":[{\"name\":\"Read\",\"arguments\":{\"file_path\":\"d.rs\"}}]}"}` + "\n")
}

func (c *turnLimitClient) Do(_ context.Context, req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	status, body := c.answer(req.Body)
	return pluginapi.HTTPResponse{StatusCode: status, Body: body}, nil
}

func (c *turnLimitClient) DoStream(_ context.Context, req pluginapi.HTTPRequest) (pluginapi.HTTPStreamResponse, error) {
	status, body := c.answer(req.Body)
	chunks := make(chan pluginapi.HTTPStreamChunk, 1)
	chunks <- pluginapi.HTTPStreamChunk{Payload: body}
	close(chunks)
	return pluginapi.HTTPStreamResponse{StatusCode: status, Chunks: chunks}, nil
}

// longReadTurn is Claude Code after three parallel reads: a 100,000-character
// system prompt and three file contents of 50,000 characters each.
func longReadTurn() []byte {
	file := func(name string) string {
		return name + "-START\n" + strings.Repeat("fn line() { let x = 1; }\n", 2000) + name + "-END"
	}
	raw, _ := json.Marshal(map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "system", "content": strings.Repeat("Claude Code system prompt. ", 3700)},
			map[string]any{"role": "user", "content": "Lies a.rs, b.rs und c.rs."},
			map[string]any{"role": "assistant", "content": "", "tool_calls": []any{
				map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "Read", "arguments": `{"file_path":"a.rs"}`}},
				map[string]any{"id": "c2", "type": "function", "function": map[string]any{"name": "Read", "arguments": `{"file_path":"b.rs"}`}},
				map[string]any{"id": "c3", "type": "function", "function": map[string]any{"name": "Read", "arguments": `{"file_path":"c.rs"}`}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "c1", "content": file("A")},
			map[string]any{"role": "tool", "tool_call_id": "c2", "content": file("B")},
			map[string]any{"role": "tool", "tool_call_id": "c3", "content": file("C")},
		},
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "Read", "parameters": map[string]any{
			"type": "object", "properties": map[string]any{"file_path": map[string]any{"type": "string"}}}}}},
	})
	return raw
}

// Venice refuses a turn whose system prompt plus last message exceed its limit
// ("userPromptTooLong"); joined parallel reads behind Claude Code's system prompt
// did. Long messages are cut into alternating parts, each result says which
// call it answers, and a refused turn goes again with smaller parts.
func TestLongTurnsStayWithinVeniceLimit(t *testing.T) {
	var req openAIRequest
	if err := json.Unmarshal(longReadTurn(), &req); err != nil {
		t.Fatal(err)
	}
	system, prompt := splitMessages(req)
	last := prompt[len(prompt)-1]["content"]
	if turn := len(system) + len(last); turn > veniceTurnBudget {
		t.Fatalf("system %d + last %d = %d, over the budget %d", len(system), len(last), turn, veniceTurnBudget)
	}
	joined := ""
	for i, message := range prompt {
		if i > 0 && prompt[i-1]["role"] == message["role"] {
			t.Fatalf("messages %d and %d are both %s; Venice would drop one", i-1, i, message["role"])
		}
		joined += message["content"] + "\n"
	}
	for _, want := range []string{`Read {"file_path":"a.rs"}`, `Read {"file_path":"c.rs"}`, "A-START", "A-END", "B-END", "C-START", "C-END"} {
		if !strings.Contains(joined, want) {
			t.Errorf("prompt lost %q", want)
		}
	}
	if !strings.Contains(last, "(Tool reminder:") {
		t.Error("the tool reminder must stay in the last part")
	}

	// A model with a lower limit refuses the turn; the retry fits.
	for name, run := range map[string]func(*turnLimitClient) error{
		"execute": func(client *turnLimitClient) error {
			_, err := NewExecutor().Execute(context.Background(), pluginapi.ExecutorRequest{Model: "m", Payload: longReadTurn(), StorageJSON: []byte(freshStorage), HTTPClient: client})
			return err
		},
		"stream": func(client *turnLimitClient) error {
			resp, err := NewExecutor().ExecuteStream(context.Background(), pluginapi.ExecutorRequest{Model: "m", Payload: longReadTurn(), StorageJSON: []byte(freshStorage), HTTPClient: client})
			if err != nil {
				return err
			}
			for chunk := range resp.Chunks {
				if chunk.Err != nil {
					return chunk.Err
				}
			}
			return nil
		},
	} {
		// The first turn is close to the budget; a lower limit takes retries
		// with a smaller last part, each one smaller than before.
		client := &turnLimitClient{limit: 115000}
		err := run(client)
		if err != nil || len(client.turns) < 2 || client.turns[len(client.turns)-1] > client.limit {
			t.Errorf("%s: turns = %v (%v), want refused turns and then one that fits", name, client.turns, err)
		}
		for i := 1; i < len(client.turns); i++ {
			if client.turns[i] >= client.turns[i-1] {
				t.Errorf("%s: retry %d sent %d bytes after %d; it must shrink", name, i, client.turns[i], client.turns[i-1])
			}
		}
	}
	// A limit below the system prompt cannot be met: the refusal reaches the
	// client after the last retry instead of looping.
	client := &turnLimitClient{limit: 50000}
	_, err := NewExecutor().Execute(context.Background(), pluginapi.ExecutorRequest{Model: "m", Payload: longReadTurn(), StorageJSON: []byte(freshStorage), HTTPClient: client})
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != 413 || len(client.turns) != maxTurnRetry+1 {
		t.Fatalf("err = %v after %d turns, want the 413 after %d", err, len(client.turns), maxTurnRetry+1)
	}
}

// A model with a limited context sees only the newest ~160,000 characters, and
// Venice drops the oldest unseen: the task and summary first. The plugin fits
// the chat itself: old tool results shrink to their heads, the task stays, the
// current turn stays whole.
func TestLimitedContextKeepsTaskAndCurrentTurn(t *testing.T) {
	file := func(name string) string { return name + "\n" + strings.Repeat("fn line() { let x = 1; }\n", 800) }
	messages := []openAIMessage{
		{Role: "system", Content: strings.Repeat("Claude Code system prompt. ", 3700)},
		{Role: "user", Content: compactionSummaryStart + ".\n8. Current Work: --ngram einbauen"},
		{Role: "user", Content: []any{
			map[string]any{"type": "text", "text": "<system-reminder>" + strings.Repeat("skills ", 3000) + "</system-reminder>"},
			map[string]any{"type": "text", "text": "Baue --exclude-numbers ein."},
		}},
	}
	for i := 1; i <= 8; i++ {
		id := fmt.Sprintf("c%d", i)
		messages = append(messages,
			openAIMessage{Role: "assistant", ToolCalls: []openAIToolCall{{ID: id, Type: "function", Function: openAIFunctionCall{Name: "Read", Arguments: fmt.Sprintf(`{"file_path":"f%d.rs"}`, i)}}}},
			openAIMessage{Role: "tool", ToolCallID: id, Content: file(fmt.Sprintf("FILE%d", i))},
		)
	}
	req := shellTools()
	req.Messages = messages
	system, prompt := splitMessages(req)
	before := len(system)
	for _, message := range prompt {
		before += len(message["content"])
	}
	if before <= limitedContextBudget {
		t.Fatalf("test chat has %d bytes, want more than the budget", before)
	}
	lastBefore := prompt[len(prompt)-1]["content"]

	prompt = fitLimitedContext(system, prompt, limitedContextBudget)
	after := len(system)
	joined := ""
	for i, message := range prompt {
		after += len(message["content"])
		joined += message["content"] + "\n"
		if i > 0 && prompt[i-1]["role"] == message["role"] {
			t.Fatalf("messages %d and %d are both %s", i-1, i, message["role"])
		}
	}
	if after > limitedContextBudget {
		t.Fatalf("fitted chat has %d bytes, over the budget %d", after, limitedContextBudget)
	}
	if prompt[len(prompt)-1]["content"] != lastBefore {
		t.Error("the current turn must stay whole")
	}
	for _, want := range []string{"Current Work: --ngram einbauen", "Baue --exclude-numbers ein.", `Read {"file_path":"f7.rs"}`, "FILE7\n", "FILE8\n"} {
		if !strings.Contains(joined, want) {
			t.Errorf("fitted chat lost %q", want)
		}
	}
	// The current turn stays whole: FILE8 keeps all its lines. (The budget holds
	// no second file of this size beside the system prompt.)
	if lines := strings.Count(joined, "fn line()"); lines < 800 {
		t.Errorf("results kept %d lines, want the current file whole", lines)
	}
	// Older results give way, as heads or with a note that they were left out.
	if !strings.Contains(joined, "call the tool again") && !strings.Contains(joined, "were left out here") {
		t.Error("older results must give way visibly")
	}
	// The files Claude Code restored after compacting keep their starts with a
	// note instead of vanishing; deleted, the model read them all again.
	if !strings.Contains(joined, "<system-reminder>skills skills") || !strings.Contains(joined, "more characters left out") {
		t.Error("old system reminders must keep their starts with a note")
	}
	if strings.Count(joined, "skills") >= 3000 {
		t.Error("old system reminders must give way")
	}
	// A chat within the budget stays as it is.
	small := []map[string]string{{"role": "user", "content": "hi"}, {"role": "assistant", "content": "ok"}, {"role": "user", "content": "weiter"}}
	if fitted := fitLimitedContext("sys", small, limitedContextBudget); len(fitted) != 3 || fitted[2]["content"] != "weiter" {
		t.Errorf("small chat changed: %v", fitted)
	}
}

// After compacting, Claude Code restores the files it worked on as system
// reminders in the first message. They stay whole while older messages can
// give way; cut away, the model read them all again and Claude Code compacted
// again after each step.
func TestLimitedContextKeepsRestoredFiles(t *testing.T) {
	restored := "<system-reminder>Called the Read tool: main.rs\nRESTORED-START\n" + strings.Repeat("let restored = 1;\n", 500) + "RESTORED-END</system-reminder>"
	messages := []openAIMessage{
		{Role: "system", Content: strings.Repeat("Claude Code system prompt. ", 1000)},
		{Role: "user", Content: []any{
			map[string]any{"type": "text", "text": compactionSummaryStart + ".\n8. Current Work: spotify_audio.rs schreiben"},
			map[string]any{"type": "text", "text": restored},
		}},
	}
	for i := 1; i <= 10; i++ {
		id := fmt.Sprintf("r%d", i)
		messages = append(messages,
			openAIMessage{Role: "assistant", ToolCalls: []openAIToolCall{{ID: id, Type: "function", Function: openAIFunctionCall{Name: "Read", Arguments: fmt.Sprintf(`{"file_path":"f%d.rs"}`, i)}}}},
			openAIMessage{Role: "tool", ToolCallID: id, Content: fmt.Sprintf("FILE%d\n", i) + strings.Repeat("fn line() { let x = 1; }\n", 800)},
		)
	}
	req := shellTools()
	req.Messages = messages
	system, prompt := splitMessages(req)
	prompt = fitLimitedContext(system, prompt, limitedContextBudget)
	size := len(system)
	for _, message := range prompt {
		size += len(message["content"])
	}
	if size > limitedContextBudget {
		t.Fatalf("fitted chat has %d bytes, over the budget %d", size, limitedContextBudget)
	}
	if first := prompt[0]["content"]; !strings.Contains(first, restored) || !strings.Contains(first, "Current Work: spotify_audio.rs schreiben") {
		t.Errorf("the summary and the restored file must stay whole, first message:\n%.300s", first)
	}
}

// trimReminders cuts long system reminders to their starts with a note and
// leaves short ones and the text around them as they are.
func TestTrimReminders(t *testing.T) {
	short := "<system-reminder>kurz</system-reminder>"
	long := "<system-reminder>HEAD " + strings.Repeat("body ", 2000) + "</system-reminder>"
	content := "Summary.\n" + short + "\n" + long + "\nTask."
	if got := trimReminders(content, len(long)); got != content {
		t.Error("reminders within the limit must stay as they are")
	}
	got := trimReminders(content, 1000)
	if !strings.HasPrefix(got, "Summary.\n"+short+"\n<system-reminder>HEAD body") || !strings.HasSuffix(got, "</system-reminder>\nTask.") {
		t.Errorf("trimmed content lost its frame:\n%s", got)
	}
	if !strings.Contains(got, "more characters left out") || strings.Count(got, "</system-reminder>") != 2 || len(got) > 1300 {
		t.Errorf("long reminder must keep about 1000 bytes and a note, got %d bytes:\n%s", len(got), got)
	}
}

// For a model with a limited context the tool list keeps the names, the
// schemas and the starts of the descriptions. Claude Code's full list, about
// 100,000 characters, left no room for the files it restored after compacting.
func TestToolsListingIsCompactForLimitedContext(t *testing.T) {
	advice := strings.Repeat("Usage advice that goes on and on. ", 60)
	paramAdvice := strings.Repeat("More words about this parameter. ", 30)
	req := openAIRequest{Tools: []json.RawMessage{
		json.RawMessage(`{"type":"function","function":{"name":"Read","description":"Reads a file.\n\n` + advice + `","parameters":{"type":"object","properties":{"file_path":{"type":"string","description":"` + paramAdvice + `"},"description":{"type":"string","description":"` + paramAdvice + `"},"limit":{"type":"number","maximum":2000}},"required":["file_path"]}}}`),
		json.RawMessage(`{"name":"Grep","description":"Searches <files> & more.\n\n` + advice + `","input_schema":{"type":"object","properties":{"pattern":{"type":"string","description":"` + paramAdvice + `"}},"required":["pattern"]}}`),
	}}
	original := make([]string, len(req.Tools))
	for i, tool := range req.Tools {
		original[i] = string(tool)
	}
	full, _ := json.Marshal(req.Tools)
	if got := toolsListing(req); string(got) != string(full) {
		t.Error("a model with a full context must get the full tool list")
	}
	req.limitedContext = true
	compact := string(toolsListing(req))
	if len(compact)*3 > len(full) {
		t.Errorf("compact list has %d bytes of %d, want far fewer", len(compact), len(full))
	}
	var tools []map[string]any
	if err := json.Unmarshal([]byte(compact), &tools); err != nil || len(tools) != 2 {
		t.Fatalf("compact list is no list of two tools: %v\n%s", err, compact)
	}
	for _, want := range []string{`"name":"Read"`, `"name":"Grep"`, `"required":["file_path"]`, `"required":["pattern"]`, `"file_path":{`, `"description":{"description":"More words`, `"maximum":2000`, "Reads a file. …", "Searches <files> & more. …"} {
		if !strings.Contains(compact, want) {
			t.Errorf("compact list lost %q:\n%s", want, compact)
		}
	}
	for i, tool := range req.Tools {
		if string(tool) != original[i] {
			t.Errorf("tool %d changed in the request", i)
		}
	}
}

// Round 12 of the Claude Code test: far over budget, every older tool result
// shrank, the previous turn's too, and the model, needing a file and its test
// together, read the two by turns 110 times. Older messages give way first,
// with old Write contents cut inside valid JSON; the newest turns stay whole.
func TestLimitedContextKeepsTheRecentTurns(t *testing.T) {
	big := strings.Repeat("// generated line of a big earlier file\n", 600)
	messages := []openAIMessage{
		{Role: "system", Content: strings.Repeat("Claude Code system prompt. ", 3700)},
		{Role: "user", Content: "Schreib Tests für errors.go."},
	}
	for i := 1; i <= 6; i++ {
		id := fmt.Sprintf("w%d", i)
		args, _ := json.Marshal(map[string]string{"file_path": fmt.Sprintf("old%d.go", i), "content": big})
		messages = append(messages,
			openAIMessage{Role: "assistant", ToolCalls: []openAIToolCall{{ID: id, Type: "function", Function: openAIFunctionCall{Name: "Write", Arguments: string(args)}}}},
			openAIMessage{Role: "tool", ToolCallID: id, Content: "File written"},
		)
	}
	read := func(id, file, body string) []openAIMessage {
		return []openAIMessage{
			{Role: "assistant", ToolCalls: []openAIToolCall{{ID: id, Type: "function", Function: openAIFunctionCall{Name: "Read", Arguments: `{"file_path":"` + file + `"}`}}}},
			{Role: "tool", ToolCallID: id, Content: body},
		}
	}
	messages = append(messages, read("r1", "errors.go", "ERRORS-START\n"+strings.Repeat("func x() {}\n", 300)+"ERRORS-END")...)
	messages = append(messages, read("r2", "errors_table_test.go", "TESTS-START\n"+strings.Repeat("{name: \"x\"},\n", 300)+"TESTS-END")...)
	req := shellTools()
	req.Messages = messages
	system, prompt := splitMessages(req)
	prompt = fitLimitedContext(system, prompt, limitedContextBudget)

	size := len(system)
	joined := ""
	for _, message := range prompt {
		size += len(message["content"])
		joined += message["content"] + "\n"
		if message["role"] == "assistant" {
			if loc := toolCallsObject.FindStringIndex(message["content"]); loc != nil {
				if _, ok := parseToolCallsJSON(message["content"][loc[0]:]); !ok {
					t.Errorf("a shortened call in the history is no valid call: %.200s", message["content"][loc[0]:])
				}
			}
		}
	}
	if size > limitedContextBudget {
		t.Fatalf("fitted chat has %d bytes, over the budget %d", size, limitedContextBudget)
	}
	for _, want := range []string{"ERRORS-START", "ERRORS-END", "TESTS-START", "TESTS-END", "Schreib Tests für errors.go.", `"file_path":"old1.go"`} {
		if !strings.Contains(joined, want) {
			t.Errorf("fitted chat lost %q", want)
		}
	}
	// The newest write lies in the protected recent turns; the older five give way.
	if lines := strings.Count(joined, "generated line of a big earlier file"); lines > 600+5*10 {
		t.Errorf("old Write contents kept %d lines; they must give way before the recent reads", lines)
	}
}

// Claude Code compacts by the input tokens it is told; without the tool
// definitions it saw a third of its real context.
func TestUsageCountsToolsAndCalls(t *testing.T) {
	bare := openAIRequest{Messages: []openAIMessage{{Role: "user", Content: "hi"}}}
	withTools := bare
	withTools.Tools = []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"Read","description":"` + strings.Repeat("x", 4000) + `"}}`)}
	if diff := estimateRequestTokens(withTools) - estimateRequestTokens(bare); diff < 900 {
		t.Fatalf("4,000 characters of tools added %d tokens, want about 1,000", diff)
	}
}

// Venice keeps only the last of several messages in a row from one role, so
// parallel tool results, system reminders and the request behind them must
// reach it as one message each turn.
func TestMessagesInARowReachVeniceAsOne(t *testing.T) {
	calls := openAIMessage{Role: "assistant", Content: "Ich lese drei Dateien.", ToolCalls: []openAIToolCall{
		{ID: "c1", Type: "function", Function: openAIFunctionCall{Name: "Read", Arguments: `{"file_path":"thumbbar.rs"}`}},
		{ID: "c2", Type: "function", Function: openAIFunctionCall{Name: "Read", Arguments: `{"file_path":"lib.rs"}`}},
		{ID: "c3", Type: "function", Function: openAIFunctionCall{Name: "Read", Arguments: `{"file_path":"media.rs"}`}},
	}}
	req := shellTools(
		openAIMessage{Role: "user", Content: "<system-reminder>skills</system-reminder>"},
		calls,
		openAIMessage{Role: "tool", ToolCallID: "c1", Name: "Read", Content: "THUMBBAR"},
		openAIMessage{Role: "tool", ToolCallID: "c2", Name: "Read", Content: "LIBRS"},
		openAIMessage{Role: "tool", ToolCallID: "c3", Name: "Read", Content: "MEDIARS"},
		openAIMessage{Role: "user", Content: "<system-reminder>Environment update</system-reminder>"},
	)
	_, prompt := splitMessages(req)
	roles := make([]string, len(prompt))
	for i, message := range prompt {
		roles[i] = message["role"]
	}
	if strings.Join(roles, ",") != "user,assistant,user" {
		t.Fatalf("roles = %v, want user,assistant,user", roles)
	}
	if first := prompt[0]["content"]; !strings.Contains(first, "Prüf den Player.") || !strings.Contains(first, "skills") {
		t.Errorf("the request and its reminder must share a message: %q", first)
	}
	last := prompt[2]["content"]
	for _, want := range []string{"THUMBBAR", "LIBRS", "MEDIARS", "Environment update", "(Tool reminder:"} {
		if !strings.Contains(last, want) {
			t.Errorf("last message lacks %q", want)
		}
	}
	if strings.Index(last, "THUMBBAR") > strings.Index(last, "MEDIARS") {
		t.Error("tool results must keep their order")
	}
}

// "weiter" names no task; the anchor points to the request it continues, or to
// the summary's current work when compaction left no request behind.
func TestContinuationPointsToTheEarlierRequest(t *testing.T) {
	for text, want := range map[string]bool{
		"weiter": true, "Mach weiter!": true, "ok": true, "ja bitte": true, "continue please": true,
		"weiter mit dem Spotify-Provider": false, "Spotify": false, "": false,
	} {
		if got := isContinuation(text); got != want {
			t.Errorf("isContinuation(%q) = %v, want %v", text, got, want)
		}
	}
	summary := openAIMessage{Role: "user", Content: compactionSummaryStart + ".\n8. Current Work: thumbbar.rs"}
	request := openAIMessage{Role: "user", Content: "Baue librespot als Audioquelle ein."}
	call := openAIMessage{Role: "assistant", ToolCalls: []openAIToolCall{{ID: "c1", Type: "function", Function: openAIFunctionCall{Name: "Read", Arguments: `{"file_path":"a.rs"}`}}}}
	result := openAIMessage{Role: "tool", ToolCallID: "c1", Content: "a"}
	weiter := openAIMessage{Role: "user", Content: []any{
		map[string]any{"type": "text", "text": "<system-reminder>x</system-reminder>"},
		map[string]any{"type": "text", "text": "weiter"},
	}}

	req := shellTools()
	req.Messages = []openAIMessage{summary, request, call, result, weiter}
	note := currentRequestNote(req)
	for _, want := range []string{`wrote "weiter" to go on`, "Baue librespot als Audioquelle ein.", "made 1 tool call", "do not override this request", strings.TrimSpace(summaryExtensionNote)} {
		if !strings.Contains(note, want) {
			t.Errorf("note lacks %q:\n%s", want, note)
		}
	}
	// Without a summary, "weiter" as the last message still gets the pointer.
	req.Messages = []openAIMessage{request, call, result, weiter}
	if note := currentRequestNote(req); !strings.Contains(note, "Baue librespot") {
		t.Errorf("note without summary = %q", note)
	}
	// Right after compaction there is no request to point to: the summary leads.
	req.Messages = []openAIMessage{summary, {Role: "assistant", Content: "Fertig."}, weiter}
	note = currentRequestNote(req)
	if !strings.Contains(note, "summary describes as current") || strings.Contains(note, "do not override") {
		t.Errorf("note after compaction = %q", note)
	}
	// A continuation that names its task is its own request.
	req.Messages = []openAIMessage{summary, request, call, result, {Role: "user", Content: "weiter mit dem Spotify-Provider"}}
	if note := currentRequestNote(req); !strings.Contains(note, "<<<\nweiter mit dem Spotify-Provider\n>>>") {
		t.Errorf("named continuation = %q", note)
	}
}

func TestHistoryToolCallsUseTheInstructedFormat(t *testing.T) {
	got := formatAssistantToolCalls([]openAIToolCall{
		{ID: "call_1", Type: "function", Function: openAIFunctionCall{Name: "WebSearch", Arguments: `{"query":"\"Nrich\" Kamenz"}`}},
		{ID: "call_2", Type: "function", Function: openAIFunctionCall{Name: "TodoRead"}},
	})
	// The name leads, as in the instructions; behind long arguments models dropped it.
	want := `{"tool_calls":[{"name":"WebSearch","arguments":{"query":"\"Nrich\" Kamenz"}},{"name":"TodoRead","arguments":{}}]}`
	if got != want {
		t.Fatalf("history = %s\nwant      %s", got, want)
	}
	if calls, ok := parseToolCalls(got); !ok || len(calls) != 2 {
		t.Fatalf("history is not a readable call: %#v", calls)
	}
}

func TestExecuteRepairsCutToolCall(t *testing.T) {
	client := &queuedClient{bodies: []string{
		cutLeadIn,
		`{"kind":"content","content":"{\"tool_calls\":[{\"name\":\"list_files\",\"arguments\":{\"path\":\"/root\"}}]}"}`,
	}}
	resp, err := NewExecutor().Execute(context.Background(), pluginapi.ExecutorRequest{
		Model: "m", Payload: []byte(toolPayload), StorageJSON: []byte(freshStorage), HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if len(client.requests) != 2 {
		t.Fatalf("requests = %d, want the answer plus one repair", len(client.requests))
	}
	var retry map[string]any
	if err := json.Unmarshal(client.requests[1], &retry); err != nil {
		t.Fatalf("decode repair request: %v", err)
	}
	prompt := retry["prompt"].([]any)
	partial := prompt[len(prompt)-2].(map[string]any)
	last := prompt[len(prompt)-1].(map[string]any)
	if partial["role"] != "assistant" || partial["content"] != "Ich prüfe zuerst den Ordner:" || !strings.HasPrefix(last["content"].(string), toolRepairPrompt) {
		t.Fatalf("repair prompt = %#v", prompt)
	}
	var body map[string]any
	if err := json.Unmarshal(resp.Payload, &body); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	choice := body["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "tool_calls" {
		t.Fatalf("choice = %#v, want the repaired tool call", choice)
	}
}

// A lead-in whose call stays lost must not end the client's turn as an answer:
// two repair rounds, each without and then with reasoning, then an error the
// client reports and retries.
func TestExecuteFailsWhenRepairRoundsFail(t *testing.T) {
	client := &queuedClient{bodies: []string{cutLeadIn, cutLeadIn, cutLeadIn, cutLeadIn, cutLeadIn}}
	_, err := NewExecutor().Execute(context.Background(), pluginapi.ExecutorRequest{
		Model: "m", Payload: []byte(toolPayload), StorageJSON: []byte(freshStorage), HTTPClient: client,
	})
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != 502 || !strings.Contains(err.Error(), "cut off the tool call") {
		t.Fatalf("err = %v, want a 502 naming the lost call", err)
	}
	if len(client.requests) != 5 {
		t.Fatalf("requests = %d, want two repair rounds of two tries", len(client.requests))
	}
	for i, want := range []bool{false, true, false, true} {
		if got := reasoningOf(t, client.requests[i+1]); got != want {
			t.Errorf("repair request %d reasoning = %v, want %v", i+1, got, want)
		}
	}
	if !strings.Contains(string(client.requests[3]), "announced a step") {
		t.Fatal("the second repair round must name the announced step")
	}
}

// reasoningOf reads the reasoning switch of a Venice request body.
func reasoningOf(t *testing.T, body []byte) bool {
	t.Helper()
	var payload struct {
		Reasoning bool `json:"reasoning"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	return payload.Reasoning
}

// statusClient answers each Venice request with the next queued status and body.
type statusClient struct {
	answers  []statusAnswer
	requests [][]byte
}

type statusAnswer struct {
	status int
	body   string
}

func (c *statusClient) Do(_ context.Context, req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	c.requests = append(c.requests, req.Body)
	answer := c.answers[0]
	c.answers = c.answers[1:]
	return pluginapi.HTTPResponse{StatusCode: answer.status, Body: []byte(answer.body)}, nil
}

func (c *statusClient) DoStream(context.Context, pluginapi.HTTPRequest) (pluginapi.HTTPStreamResponse, error) {
	return pluginapi.HTTPStreamResponse{}, errors.New("not used")
}

// announcementPayload is the SynchTune turn: Claude Code's tools and a user
// request, after which GLM only announced its step.
const announcementPayload = `{"model":"m","messages":[{"role":"user","content":"Baue den librespot-Provider ein."}],"tools":[{"type":"function","function":{"name":"list_files","parameters":{"type":"object"}}}]}`

const listFilesCall = `{"kind":"content","content":"{\"tool_calls\":[{\"name\":\"list_files\",\"arguments\":{}}]}"}`

func executeFinish(t *testing.T, client pluginapi.HostHTTPClient, payload string) (map[string]any, error) {
	t.Helper()
	resp, err := NewExecutor().Execute(context.Background(), pluginapi.ExecutorRequest{
		Model: "m", Payload: []byte(payload), StorageJSON: []byte(freshStorage), HTTPClient: client,
	})
	if err != nil {
		return nil, err
	}
	var body map[string]any
	if err := json.Unmarshal(resp.Payload, &body); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	return body["choices"].([]any)[0].(map[string]any), nil
}

// The SynchTune announcement turn: the round without reasoning loses the call
// (Venice cuts GLM's own call format), the try with the client's reasoning
// brings it, and the turn goes on with the announcement and its call.
func TestAnnouncementRepairFallsBackToReasoning(t *testing.T) {
	announcement := `{"kind":"content","content":` + mustJSON(t, synctuneCrateAnnouncement) + `}`
	client := &queuedClient{bodies: []string{announcement, `{"kind":"content","content":""}`, listFilesCall}}
	choice, err := executeFinish(t, client, announcementPayload)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if choice["finish_reason"] != "tool_calls" {
		t.Fatalf("choice = %#v, want the announced call", choice)
	}
	if len(client.requests) != 3 || reasoningOf(t, client.requests[1]) || !reasoningOf(t, client.requests[2]) {
		t.Fatalf("requests = %d, want the repair asked without, then with reasoning", len(client.requests))
	}
	message, _ := choice["message"].(map[string]any)
	if content, _ := message["content"].(string); !strings.Contains(content, "librespot") {
		t.Errorf("content = %q, want the announcement kept", content)
	}
}

// A repair try that Venice refuses as too long is asked again with smaller
// parts, and a reply that holds only an error event is no answer.
func TestRepairTryRetriesTooLongAndSkipsErrorReply(t *testing.T) {
	client := &statusClient{answers: []statusAnswer{
		{200, cutLeadIn},
		{413, `{"error":"userPromptTooLong"}`},
		{200, listFilesCall},
	}}
	choice, err := executeFinish(t, client, toolPayload)
	if err != nil || choice["finish_reason"] != "tool_calls" {
		t.Fatalf("choice = %#v (%v), want the call after the smaller retry", choice, err)
	}
	if len(client.requests) != 3 || reasoningOf(t, client.requests[2]) {
		t.Fatalf("requests = %d, want the smaller retry still without reasoning", len(client.requests))
	}

	client = &statusClient{answers: []statusAnswer{
		{200, cutLeadIn},
		{200, `{"kind":"error","error":"rate limited"}`},
		{200, listFilesCall},
	}}
	choice, err = executeFinish(t, client, toolPayload)
	if err != nil || choice["finish_reason"] != "tool_calls" {
		t.Fatalf("choice = %#v (%v), want the call from the reasoning try", choice, err)
	}
	if len(client.requests) != 3 || !reasoningOf(t, client.requests[2]) {
		t.Fatalf("requests = %d, want the error reply followed by the reasoning try", len(client.requests))
	}
}

// A client that turned reasoning off is asked once per round: there is no
// reasoning to fall back to.
func TestRepairTryAsksSameBodyOnce(t *testing.T) {
	payload := strings.Replace(toolPayload, `"model":"m"`, `"model":"m","reasoning_effort":"none"`, 1)
	client := &queuedClient{bodies: []string{cutLeadIn, cutLeadIn, cutLeadIn}}
	if _, err := executeFinish(t, client, payload); err == nil {
		t.Fatal("want an error after the lost call")
	}
	if len(client.requests) != 3 {
		t.Fatalf("requests = %d, want one try per repair round", len(client.requests))
	}
}

func mustJSON(t *testing.T, s string) string {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Venice ends the stream where the model writes a cut marker, in the reasoning
// too, and thinking models quote the instructions they weigh. The plugin's own
// texts must therefore never spell one out.
func TestPluginTextsHoldNoVeniceCutMarker(t *testing.T) {
	req := openAIRequest{
		Messages: []openAIMessage{{Role: "user", Content: "Hallo"}},
		Tools: []json.RawMessage{
			json.RawMessage(`{"type":"function","function":{"name":"Bash"}}`),
			json.RawMessage(`{"type":"function","function":{"name":"call_tool"}}`),
		},
	}
	system, prompt := splitMessages(req)
	texts := map[string]string{
		"system prompt":     system,
		"last user message": prompt[len(prompt)-1]["content"],
		"repair prompt":     toolRepairPrompt,
		"follow-up prompt":  toolRepairFollowUpPrompt,
		"final prompt":      finalAnswerPrompt,
		"extension note":    summaryExtensionNote,
	}
	for name, text := range texts {
		for _, marker := range veniceCutMarkers {
			if strings.Contains(text, marker) {
				t.Errorf("%s spells out the cut marker %q", name, marker)
			}
		}
	}
}

// The repair round names the planned step from the cut-off reasoning, without
// the cut marker that ended it, and asks for the task, not a format test.
func TestRepairRoundCarriesThePlan(t *testing.T) {
	var prompts []string
	ask := func(_ context.Context, _ string, prompt string) (string, bool) {
		prompts = append(prompts, prompt)
		return `{"tool_calls":[{"name":"Read","arguments":{"file_path":"/etc/hostname"}}]}`, true
	}
	reasoning := strings.Repeat("x", 3000) + "Ich lese zuerst /etc/hostname. Laut Regel nie <tool_call> oder <function=Read> nutzen, also "
	if _, err := repairAnswer(context.Background(), claudeCodeTools, "", reasoning, ask); err != nil || len(prompts) != 1 {
		t.Fatalf("prompts = %d (%v)", len(prompts), err)
	}
	prompt := prompts[0]
	if !strings.Contains(prompt, "next step of the user's task") || !strings.Contains(prompt, "Ich lese zuerst /etc/hostname.") {
		t.Fatalf("prompt lacks the task or the plan: %s", prompt)
	}
	for _, marker := range veniceCutMarkers {
		if strings.Contains(prompt, marker) {
			t.Fatalf("prompt repeats the cut marker %q", marker)
		}
	}
	if len([]rune(prompt)) > len([]rune(toolRepairPrompt))+repairPlanLimit+100 {
		t.Fatalf("prompt repeats too much reasoning: %d runes", len([]rune(prompt)))
	}
}

// DeepSeek's first answer ran into a loop of "<tool_calls>" lines; asked for
// the call, it answered in text and asked the user which variant to build.
// That answer must reach the user instead of a 500 after the last round.
func TestRepairRoundDeliversATextAnswer(t *testing.T) {
	looped := "Ich bau's jetzt. Ich fange mit der Planung an.\n\n<tool_calls>\n<tool_calls>\n<tool_calls>"
	question := "Den Teil mit der Entschlüsselung baue ich nicht. Ich kann dir stattdessen anbieten:\n1. das Web Playback SDK\n2. einen geteilten Account für Metadaten\n\nWelche Variante soll ich bauen?"
	rounds := 0
	ask := func(context.Context, string, string) (string, bool) {
		rounds++
		return question, true
	}
	content, err := repairAnswer(context.Background(), claudeCodeTools, looped, "", ask)
	if err != nil || content != question || rounds != 1 {
		t.Fatalf("content = %q, rounds = %d (%v), want the question after one round", content, rounds, err)
	}
	long := strings.Repeat("Die Warteschlange kommt aus dem Verlauf, weil der Server sie beim Start neu lädt. ", 5)
	if content, err := repairAnswer(context.Background(), claudeCodeTools, looped, "", func(context.Context, string, string) (string, bool) { return long, true }); err != nil || content != long {
		t.Fatalf("a long explanation must count as the answer: %q (%v)", content, err)
	}
	// A short announcement is still no answer; both rounds run, then the error.
	rounds = 0
	short := func(context.Context, string, string) (string, bool) {
		rounds++
		return "Ich lese jetzt die Datei.", true
	}
	if _, err := repairAnswer(context.Background(), claudeCodeTools, looped, "", short); err == nil || rounds != 2 {
		t.Fatalf("a short announcement passed as the answer (rounds = %d, err = %v)", rounds, err)
	}
}

func TestSecondRepairRoundRescuesTheCall(t *testing.T) {
	rounds := 0
	ask := func(context.Context, string, string) (string, bool) {
		rounds++
		if rounds == 1 {
			return "Ich lese jetzt die Datei:", true
		}
		return `{"tool_calls":[{"name":"list_files","arguments":{}}]}`, true
	}
	req := openAIRequest{Tools: []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"list_files"}}`)}}
	content, err := repairAnswer(context.Background(), req, "Dann wende ich alle Patches an:", "", ask)
	if _, ok := toolCallsFor(req, content); err != nil || !ok || rounds != 2 {
		t.Fatalf("content = %q, rounds = %d (%v)", content, rounds, err)
	}
	// The stream ends in an error, never in a "stop" after the lead-in.
	lost := func(context.Context, string, string) (string, bool) { return "Gleich:", true }
	joined, err := streamOf(t, req, lost, `{"kind":"content","content":"Dann wende ich alle Patches an:"}`+"\n")
	if err == nil || strings.Contains(joined, `"finish_reason":"stop"`) {
		t.Fatalf("stream = %s (%v), want an error instead of a silent end", joined, err)
	}
	// A real answer without a call stays an answer.
	if content, err := repairAnswer(context.Background(), req, "Fertig, alles angewendet.", "", lost); err != nil || content != "Fertig, alles angewendet." {
		t.Fatalf("answer = %q (%v)", content, err)
	}
}

func TestStreamRepairsCutToolCall(t *testing.T) {
	in := make(chan pluginapi.HTTPStreamChunk, 1)
	in <- pluginapi.HTTPStreamChunk{Payload: []byte(`{"kind":"meta","completion_id":"upstream-id"}` + "\n")}
	close(in)
	req := openAIRequest{Tools: []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"list_files"}}`)}}
	ask := func(context.Context, string, string) (string, bool) {
		return `{"tool_calls":[{"name":"list_files","arguments":{}}]}`, true
	}
	var frames []string
	for chunk := range openAIStreamChunksWithMonitor(context.Background(), in, "m", req, nil, ask) {
		frames = append(frames, string(chunk.Payload))
	}
	joined := strings.Join(frames, "")
	if !strings.Contains(joined, `"finish_reason":"tool_calls"`) || !strings.Contains(joined, `"name":"list_files"`) {
		t.Fatalf("stream = %s, want the repaired tool call", joined)
	}
}

// finalAnswerPayload is OpenWebUI's last request of a tool loop: tool results in
// the history, tools switched off.
const finalAnswerPayload = `{"model":"m","tool_choice":"none","messages":[
	{"role":"user","content":"Liste /root"},
	{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"list_files","arguments":"{}"}}]},
	{"role":"tool","tool_call_id":"c1","content":"a b"},
	{"role":"system","content":"Tool use has stopped for this response."}]}`

func TestExecuteReplacesToolCallInFinalAnswer(t *testing.T) {
	client := &queuedClient{bodies: []string{
		`{"kind":"content","content":"Noch ein Blick:\n\n{\"tool_calls\":[{\"name\":\"list_files\",\"arguments\":{\"path\":\"/root/a\"}}]}"}`,
		`{"kind":"content","content":"In /root liegen a und b."}`,
	}}
	resp, err := NewExecutor().Execute(context.Background(), pluginapi.ExecutorRequest{
		Model: "m", Payload: []byte(finalAnswerPayload), StorageJSON: []byte(freshStorage), HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if len(client.requests) != 2 {
		t.Fatalf("requests = %d, want the answer plus one plain-text retry", len(client.requests))
	}
	var retry map[string]any
	if err := json.Unmarshal(client.requests[1], &retry); err != nil {
		t.Fatalf("decode retry: %v", err)
	}
	prompt := retry["prompt"].([]any)
	if last := prompt[len(prompt)-1].(map[string]any); last["content"] != finalAnswerPrompt {
		t.Fatalf("retry prompt = %#v", last)
	}
	var body map[string]any
	if err := json.Unmarshal(resp.Payload, &body); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	choice := body["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "stop" || choice["message"].(map[string]any)["content"] != "In /root liegen a und b." {
		t.Fatalf("choice = %#v, want the plain answer", choice)
	}
}

func TestStreamReplacesToolCallInFinalAnswer(t *testing.T) {
	var req openAIRequest
	if err := json.Unmarshal([]byte(finalAnswerPayload), &req); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	line, _ := json.Marshal(map[string]string{"kind": "content", "content": brokenCallTool[:strings.Index(brokenCallTool, "\n")]})
	in := make(chan pluginapi.HTTPStreamChunk, 1)
	in <- pluginapi.HTTPStreamChunk{Payload: append(line, '\n')}
	close(in)
	var prompts []string
	ask := func(_ context.Context, _ string, prompt string) (string, bool) {
		prompts = append(prompts, prompt)
		return "Hier ist der Stand.", true
	}
	var frames []string
	for chunk := range openAIStreamChunksWithMonitor(context.Background(), in, "m", req, nil, ask) {
		frames = append(frames, string(chunk.Payload))
	}
	joined := strings.Join(frames, "")
	if len(prompts) != 1 || prompts[0] != finalAnswerPrompt || !strings.Contains(joined, "Hier ist der Stand.") || strings.Contains(joined, "tool_calls") {
		t.Fatalf("prompts = %q, stream = %s", prompts, joined)
	}
	// Without tool results in the history a request without tools streams as before.
	if finalAnswerTurn(openAIRequest{ToolChoice: "none", Messages: []openAIMessage{{Role: "user", Content: "hi"}}}) {
		t.Fatal("a plain chat is not a final-answer turn")
	}
}

func TestCallToolParamsReachOpenWebUIAsValidJSON(t *testing.T) {
	cases := []struct {
		name, params, command string
	}{
		// A heredoc with raw line breaks and a regex backslash the model did not double.
		{"line breaks", "{\"command\":\"cat > /tmp/p.sh <<'EOF'\ngrep -oE 'host\\.example' log\nEOF\"}", "cat > /tmp/p.sh <<'EOF'\ngrep -oE 'host\\.example' log\nEOF"},
		// Quotes of the shell command left unescaped inside the JSON string.
		{"quotes", `{"command": "ssh host "grep -n 'key' /tmp/r.txt | head -10; echo ==="", "wait": "30"}`, `ssh host "grep -n 'key' /tmp/r.txt | head -10; echo ==="`},
		// A valid object with a stray ] behind it, as if closing the calls array.
		{"trailing bracket", `{"command":"curl -s -w \"%{http_code}\\n\" https://example.org","wait":"60"}]`, `curl -s -w "%{http_code}\n" https://example.org`},
	}
	for _, tc := range cases {
		fixed, _ := paramsString(tc.params).(string)
		var decoded map[string]any
		if err := json.Unmarshal([]byte(fixed), &decoded); err != nil || decoded["command"] != tc.command {
			t.Errorf("%s: params = %s (%v), command = %q", tc.name, fixed, err, decoded["command"])
		}
	}
	if broken := `{"command": "ls`; paramsString(broken) != broken {
		t.Error("params that cannot be mended must stay as they are")
	}
	// The single form with params as an object, and the wrapper key used as tool name.
	for _, text := range []string{
		`{"tool_calls":[{"name":"call_tool","arguments":{"tool_name":"run_command","params":{"command":"ls"}}}]}`,
		`{"tool_calls":[{"name":"tool_calls","arguments":{"calls":[{"tool_name":"run_command","params":{"command":"ls"}}]}}]}`,
	} {
		calls, ok := parseToolCalls(text)
		if !ok || calls[0].Function.Name != "call_tool" || !strings.Contains(calls[0].Function.Arguments, `"params":"{\"command\":\"ls\"}"`) {
			t.Errorf("%s: calls = %#v", text, calls)
		}
	}
}

// streamOf feeds the stream converter with raw reads, as the host passes them.
func streamOf(t *testing.T, req openAIRequest, ask func(context.Context, string, string) (string, bool), reads ...string) (string, error) {
	t.Helper()
	in := make(chan pluginapi.HTTPStreamChunk, len(reads))
	for _, read := range reads {
		in <- pluginapi.HTTPStreamChunk{Payload: []byte(read)}
	}
	close(in)
	var frames []string
	var errStream error
	for chunk := range openAIStreamChunksWithMonitor(context.Background(), in, "m", req, nil, ask) {
		if chunk.Err != nil {
			errStream = chunk.Err
			continue
		}
		frames = append(frames, string(chunk.Payload))
	}
	return strings.Join(frames, "\n"), errStream
}

func TestStreamJoinsLinesSplitAcrossReads(t *testing.T) {
	line := `{"kind":"content","content":"{\"tool_calls\":[{\"name\":\"Read\",\"arguments\":{\"file_path\":\"/a\"}}]}"}` + "\n"
	// Split inside the JSON line, then a last line without a newline at all.
	joined, err := streamOf(t, claudeCodeTools, nil, `{"kind":"content","reasoning_content":"ok"}`+"\n"+line[:25], line[25:60], line[60:], `{"kind":"content","content":""}`)
	if err != nil || !strings.Contains(joined, `"name":"Read"`) || !strings.Contains(joined, `"finish_reason":"tool_calls"`) {
		t.Fatalf("stream = %s (%v), want the call from the split line", joined, err)
	}
	plain, err := streamOf(t, openAIRequest{}, nil, `{"kind":"content","content":"Hal`, `lo"}`)
	if err != nil || !strings.Contains(plain, `"content":"Hallo"`) {
		t.Fatalf("plain stream = %s (%v), want the last line without newline", plain, err)
	}
}

func TestToolCallInReasoningBecomesTheCall(t *testing.T) {
	cases := map[string]string{
		"json":       `Ich könnte {"tool_calls":[{"name":"Read","arguments":{"file_path":"/alt"}}]} nehmen, besser: {"tool_calls":[{"name":"Read","arguments":{"file_path":"/a"}}]}`,
		"glm native": "Erst lesen.\n<tool_call>Read<arg_key>file_path</arg_key><arg_value>/a</arg_value></tool_call>",
	}
	for name, reasoning := range cases {
		content, err := repairAnswer(context.Background(), claudeCodeTools, "", reasoning, nil)
		calls, ok := toolCallsFor(claudeCodeTools, content)
		if err != nil || !ok || len(calls) != 1 || calls[0].Function.Arguments != `{"file_path":"/a"}` {
			t.Errorf("%s: content = %q, calls = %#v (%v)", name, content, calls, err)
		}
	}
	// A real answer stays, even when the reasoning considered a call.
	content, err := repairAnswer(context.Background(), claudeCodeTools, "Die Datei ist leer.", cases["json"], nil)
	if err != nil || content != "Die Datei ist leer." {
		t.Fatalf("answer = %q (%v)", content, err)
	}
	// Reasoning that only mentions a tool not offered is no call.
	if _, ok := callsInReasoning(claudeCodeTools, `{"tool_calls":[{"name":"Bash","arguments":{}}]}`); ok {
		t.Fatal("a call to a tool that is not offered must not come from reasoning")
	}
	// The stream, too: content empty, the call in the reasoning.
	joined, err := streamOf(t, claudeCodeTools, nil, `{"kind":"content","reasoning_content":"`+strings.ReplaceAll(cases["glm native"], "\n", `\n`)+`"}`+"\n")
	if err != nil || !strings.Contains(joined, `"name":"Read"`) {
		t.Fatalf("stream = %s (%v)", joined, err)
	}
}

func TestParseGLMNativeToolCalls(t *testing.T) {
	text := "<tool_call>Bash\n<arg_key>command</arg_key>\n<arg_value>ls -la \"a b\"</arg_value>\n<arg_key>timeout</arg_key>\n<arg_value>30</arg_value>\n</tool_call>\n<tool_call>TodoRead\n</tool_call>"
	calls, ok := parseToolCalls(text)
	if !ok || len(calls) != 2 || calls[0].Function.Name != "Bash" || calls[0].Function.Arguments != `{"command":"ls -la \"a b\"","timeout":30}` || calls[1].Function.Arguments != `{}` {
		t.Fatalf("calls = %#v, ok = %v", calls, ok)
	}
}

func TestEmptyAnswerIsAnError(t *testing.T) {
	// Execute: answer and repair round stay empty; the error names Venice's reason.
	client := &queuedClient{bodies: []string{
		`{"kind":"content","reasoning_content":"Hmm."}` + "\n" + `{"kind":"error","error":"daily limit reached"}`,
		`{"kind":"content","content":""}`,
		`{"kind":"content","content":""}`,
		`{"kind":"content","content":""}`,
		`{"kind":"content","content":""}`,
	}}
	_, err := NewExecutor().Execute(context.Background(), pluginapi.ExecutorRequest{
		Model: "m", Payload: []byte(toolPayload), StorageJSON: []byte(freshStorage), HTTPClient: client,
	})
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != 502 || !strings.Contains(err.Error(), "daily limit reached") {
		t.Fatalf("err = %v, want a 502 with Venice's reason", err)
	}
	// Each repair round asks without reasoning first, so the call lands in the
	// content, then with the client's reasoning.
	var retry map[string]any
	if json.Unmarshal(client.requests[1], &retry) != nil || retry["reasoning"] != false {
		t.Fatalf("repair request reasoning = %v, want false", retry["reasoning"])
	}
	// Stream: thinking went out, then the error instead of a silent end.
	empty := func(context.Context, string, string) (string, bool) { return "", true }
	joined, err := streamOf(t, claudeCodeTools, empty, `{"kind":"content","reasoning_content":"Hmm."}`+"\n")
	if err == nil || !strings.Contains(joined, "Hmm.") || strings.Contains(joined, `"finish_reason":"stop"`) {
		t.Fatalf("stream = %s (%v), want thinking, then an error", joined, err)
	}
	// Without tools an empty answer is not this plugin's to judge.
	if _, err := streamOf(t, openAIRequest{}, nil, `{"kind":"content","reasoning_content":"Hmm."}`+"\n"); err != nil {
		t.Fatalf("plain chat: %v", err)
	}
}

// scriptedClient answers buffered and streamed requests from separate scripts
// and counts both, so a test sees which way each try went out.
type scriptedClient struct {
	do, stream           []scriptedReply
	doCalls, streamCalls int
	streamAccepts        []string
}

type scriptedReply struct {
	status int
	body   string
	err    error
}

func (c *scriptedClient) Do(context.Context, pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	c.doCalls++
	if len(c.do) == 0 {
		return pluginapi.HTTPResponse{}, errors.New("no buffered reply left")
	}
	reply := c.do[0]
	c.do = c.do[1:]
	if reply.err != nil {
		return pluginapi.HTTPResponse{}, reply.err
	}
	return pluginapi.HTTPResponse{StatusCode: reply.status, Body: []byte(reply.body)}, nil
}

func (c *scriptedClient) DoStream(_ context.Context, req pluginapi.HTTPRequest) (pluginapi.HTTPStreamResponse, error) {
	c.streamCalls++
	c.streamAccepts = append(c.streamAccepts, req.Headers.Get("Accept"))
	if len(c.stream) == 0 {
		return pluginapi.HTTPStreamResponse{}, errors.New("no stream reply left")
	}
	reply := c.stream[0]
	c.stream = c.stream[1:]
	if reply.err != nil {
		return pluginapi.HTTPStreamResponse{}, reply.err
	}
	chunks := make(chan pluginapi.HTTPStreamChunk, 1)
	chunks <- pluginapi.HTTPStreamChunk{Payload: []byte(reply.body)}
	close(chunks)
	return pluginapi.HTTPStreamResponse{StatusCode: reply.status, Chunks: chunks}, nil
}

// askLogged runs one repair request and returns its answer with the log lines
// it wrote.
func askLogged(t *testing.T, ctx context.Context, client pluginapi.HostHTTPClient, req openAIRequest) (string, bool, string) {
	t.Helper()
	var log strings.Builder
	repairLog = &log
	defer func() { repairLog = io.Discard }()
	content, _, ok := askVenice(ctx, client, &authpkg.Storage{}, "m", &req)
	return content, ok, log.String()
}

func plainRepairRequest() openAIRequest {
	return openAIRequest{ReasoningEffort: "none", Messages: []openAIMessage{{Role: "user", Content: "hi"}}}
}

func withRepairBackoff(t *testing.T, waits ...time.Duration) {
	t.Helper()
	saved := repairBackoff
	repairBackoff = waits
	t.Cleanup(func() { repairBackoff = saved })
}

// authRoutingClient answers Venice's Clerk and user-session lookups with a
// fresh token and hands chat requests to the script, so a test sees which
// token each repair try sent.
type authRoutingClient struct {
	scriptedClient
	jwt       string
	refreshes int
	chatAuth  []string
}

func newAuthRoutingClient(script scriptedClient) *authRoutingClient {
	claims, _ := json.Marshal(map[string]any{"exp": 4102444800, "sub": "user_test"})
	jwt := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
	return &authRoutingClient{scriptedClient: script, jwt: jwt}
}

func (c *authRoutingClient) Do(ctx context.Context, req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	switch {
	case strings.HasPrefix(req.URL, "https://clerk.venice.ai/v1/client?"):
		c.refreshes++
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"response":{"last_active_session_id":"sess_test","sessions":[{"id":"sess_test","last_active_token":{"jwt":"` + c.jwt + `"},"user":{"id":"user_test"}}]}}`)}, nil
	case strings.Contains(req.URL, "/tokens?"):
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"jwt":"` + c.jwt + `"}`)}, nil
	case strings.HasPrefix(req.URL, "https://outerface.venice.ai/api/user/session"):
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"token":"` + c.jwt + `"}`)}, nil
	}
	c.chatAuth = append(c.chatAuth, req.Headers.Get("Authorization"))
	return c.scriptedClient.Do(ctx, req)
}

func (c *authRoutingClient) DoStream(ctx context.Context, req pluginapi.HTTPRequest) (pluginapi.HTTPStreamResponse, error) {
	c.chatAuth = append(c.chatAuth, req.Headers.Get("Authorization"))
	return c.scriptedClient.DoStream(ctx, req)
}

// A repair try after a long answer fetches a new token first: the one the
// turn started with has run out by then, and Venice refuses it with 401.
func TestRepairTryRenewsAnExpiredToken(t *testing.T) {
	client := newAuthRoutingClient(scriptedClient{do: []scriptedReply{{status: 200, body: `{"kind":"content","content":"Fertig."}`}}})
	storage := &authpkg.Storage{Cookie: "__client=x", Authorization: "Bearer old", AuthorizationExpiresAt: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)}
	req := plainRepairRequest()
	answer, _, ok := askVenice(context.Background(), client, storage, "m", &req)
	if !ok || answer != "Fertig." {
		t.Fatalf("answer = %q (%t), want the repair answer", answer, ok)
	}
	if client.refreshes != 1 || len(client.chatAuth) != 1 || client.chatAuth[0] != "Bearer "+client.jwt {
		t.Fatalf("refreshes = %d, chat auth = %q; want one refresh before a try with the new token", client.refreshes, client.chatAuth)
	}
}

// A token Venice calls expired before its stated end gets one forced renewal
// and the try goes out again, buffered or streamed.
func TestRepairTryRetriesOnceAfterExpiredSession(t *testing.T) {
	valid := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	expired := scriptedReply{status: 401, body: `{"error":"Expired Clerk session"}`}

	client := newAuthRoutingClient(scriptedClient{do: []scriptedReply{expired, {status: 200, body: `{"kind":"content","content":"Fertig."}`}}})
	storage := &authpkg.Storage{Cookie: "__client=x", Authorization: "Bearer old", AuthorizationExpiresAt: valid}
	req := plainRepairRequest()
	var log strings.Builder
	repairLog = &log
	answer, _, ok := askVenice(context.Background(), client, storage, "m", &req)
	repairLog = io.Discard
	if !ok || answer != "Fertig." {
		t.Fatalf("answer = %q (%t), want the retried answer", answer, ok)
	}
	if client.refreshes != 1 || len(client.chatAuth) != 2 || client.chatAuth[0] != "Bearer old" || client.chatAuth[1] != "Bearer "+client.jwt {
		t.Fatalf("refreshes = %d, chat auth = %q; want the old token, one refresh, then the new token", client.refreshes, client.chatAuth)
	}
	if !strings.Contains(log.String(), "renewing auth") {
		t.Errorf("log = %q, want the renewal logged", log.String())
	}

	client = newAuthRoutingClient(scriptedClient{
		do:     []scriptedReply{{status: 400, body: `{"error":"invalid model"}`}},
		stream: []scriptedReply{expired, {status: 200, body: `{"kind":"content","content":"Fertig."}` + "\n"}},
	})
	storage = &authpkg.Storage{Cookie: "__client=x", Authorization: "Bearer old", AuthorizationExpiresAt: valid}
	req = plainRepairRequest()
	answer, _, ok = askVenice(context.Background(), client, storage, "m", &req)
	if !ok || answer != "Fertig." || client.streamCalls != 2 || client.refreshes != 1 {
		t.Fatalf("answer = %q (%t) after %d streams, %d refreshes; want one renewal and a second stream", answer, ok, client.streamCalls, client.refreshes)
	}

	// A second 401 is final: no endless renewal loop.
	client = newAuthRoutingClient(scriptedClient{do: []scriptedReply{expired, expired}, stream: []scriptedReply{expired, expired}})
	storage = &authpkg.Storage{Cookie: "__client=x", Authorization: "Bearer old", AuthorizationExpiresAt: valid}
	req = plainRepairRequest()
	if _, _, ok = askVenice(context.Background(), client, storage, "m", &req); ok {
		t.Fatal("want no answer after repeated 401")
	}
	if client.doCalls > 2 || client.streamCalls > 2 {
		t.Fatalf("calls = %d buffered, %d stream; want at most one renewal each", client.doCalls, client.streamCalls)
	}
}

// A refused repair try is logged with its status and body, and a status that
// will not change is not asked again buffered; the stream try follows.
func TestRepairTryLogsWhyVeniceRefused(t *testing.T) {
	client := &scriptedClient{
		do:     []scriptedReply{{status: 400, body: `{"error":"invalid model"}`}},
		stream: []scriptedReply{{status: 400, body: `{"error":"invalid model"}`}},
	}
	_, ok, log := askLogged(t, context.Background(), client, plainRepairRequest())
	if ok {
		t.Fatal("want no answer")
	}
	if client.doCalls != 1 || client.streamCalls != 1 {
		t.Fatalf("calls = %d buffered, %d stream; want one each", client.doCalls, client.streamCalls)
	}
	for _, want := range []string{"ask failed: try=1 status=400", "invalid model", "stream failed: status=400"} {
		if !strings.Contains(log, want) {
			t.Errorf("log = %q, want %q", log, want)
		}
	}
}

// A repair round starts with its own shrinks: the main turn may have used all
// of them on a different last message.
func TestRepairRoundGetsItsOwnShrinks(t *testing.T) {
	client := &scriptedClient{do: []scriptedReply{
		{status: 413, body: `{"error":"userPromptTooLong"}`},
		{status: 200, body: `{"kind":"content","content":"Fertig."}`},
	}}
	req := plainRepairRequest()
	req.turnRetry = maxTurnRetry
	answer, ok := askAgain(context.Background(), client, &authpkg.Storage{}, "m", req, "", "Weiter.")
	if !ok || answer != "Fertig." || client.doCalls != 2 {
		t.Fatalf("answer = %q (%t) after %d requests, want the smaller retry's answer", answer, ok, client.doCalls)
	}

	client = &scriptedClient{do: []scriptedReply{{status: 413, body: `{"error":"userPromptTooLong"}`}}}
	_, ok, log := askLogged(t, context.Background(), client, req)
	if ok || client.streamCalls != 0 || !strings.Contains(log, "no smaller parts left") {
		t.Fatalf("ok = %t, stream calls = %d, log = %q; want a logged give-up and no stream", ok, client.streamCalls, log)
	}
}

// A rate limit and a server error get another buffered try after the wait.
func TestRepairTryWaitsOutTransientErrors(t *testing.T) {
	withRepairBackoff(t, 0, 0)
	client := &scriptedClient{do: []scriptedReply{
		{status: 429, body: `{"error":"too many requests"}`},
		{status: 503, body: "busy"},
		{status: 200, body: `{"kind":"content","content":"Da."}`},
	}}
	content, ok, log := askLogged(t, context.Background(), client, plainRepairRequest())
	if !ok || content != "Da." || client.doCalls != 3 || client.streamCalls != 0 {
		t.Fatalf("content = %q (%t), calls = %d buffered, %d stream; want the third try's answer", content, ok, client.doCalls, client.streamCalls)
	}
	if !strings.Contains(log, "try=1 status=429") || !strings.Contains(log, "try=2 status=503") {
		t.Errorf("log = %q, want both failures", log)
	}
}

// A request the client gave up on is not asked again.
func TestRepairTryStopsWithTheClient(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := &scriptedClient{do: []scriptedReply{{err: context.Canceled}}}
	_, ok, log := askLogged(t, ctx, client, plainRepairRequest())
	if ok || client.doCalls != 1 || client.streamCalls != 0 || !strings.Contains(log, "ask stopped") {
		t.Fatalf("ok = %t, calls = %d buffered, %d stream, log = %q; want a stop", ok, client.doCalls, client.streamCalls, log)
	}

	withRepairBackoff(t, time.Hour)
	client = &scriptedClient{do: []scriptedReply{{status: 429, body: "slow down"}}}
	_, ok, log = askLogged(t, ctx, client, plainRepairRequest())
	if ok || client.doCalls != 1 || client.streamCalls != 0 || !strings.Contains(log, "ask stopped") {
		t.Fatalf("ok = %t, calls = %d buffered, %d stream, log = %q; want a stop without waiting", ok, client.doCalls, client.streamCalls, log)
	}
}

// When every buffered try breaks, the request goes out once more as a stream,
// the way the main turn asks.
func TestRepairTryFallsBackToAStream(t *testing.T) {
	withRepairBackoff(t, 0, 0)
	broken := errors.New("connection reset by peer")
	client := &scriptedClient{
		do:     []scriptedReply{{err: broken}, {err: broken}, {err: broken}},
		stream: []scriptedReply{{status: 200, body: `{"kind":"content","content":"Per Stream."}`}},
	}
	content, ok, log := askLogged(t, context.Background(), client, plainRepairRequest())
	if !ok || content != "Per Stream." {
		t.Fatalf("content = %q (%t), want the stream's answer", content, ok)
	}
	if client.doCalls != 3 || client.streamCalls != 1 || client.streamAccepts[0] != "text/event-stream" {
		t.Fatalf("calls = %d buffered, %d stream (accept %v); want three, then one stream", client.doCalls, client.streamCalls, client.streamAccepts)
	}
	if !strings.Contains(log, "connection reset by peer") || !strings.Contains(log, "stream answered") {
		t.Errorf("log = %q, want the broken tries and the stream's answer", log)
	}
}

// A reply holding only an error event is no answer, and its message reaches
// the log.
func TestRepairTryLogsErrorEvents(t *testing.T) {
	limit := `{"kind":"error","error":"daily limit reached"}`
	client := &scriptedClient{
		do:     []scriptedReply{{status: 200, body: limit}},
		stream: []scriptedReply{{status: 200, body: limit}},
	}
	_, ok, log := askLogged(t, context.Background(), client, plainRepairRequest())
	if ok {
		t.Fatal("want no answer")
	}
	if !strings.Contains(log, `error_event="daily limit reached"`) || !strings.Contains(log, "stream failed: error_event=") {
		t.Errorf("log = %q, want the error event from both tries", log)
	}
}

// A stream that breaks keeps what arrived and reports the break.
func TestReadWholeStreamReportsABreak(t *testing.T) {
	chunks := make(chan pluginapi.HTTPStreamChunk, 2)
	chunks <- pluginapi.HTTPStreamChunk{Payload: []byte("teil")}
	chunks <- pluginapi.HTTPStreamChunk{Err: io.ErrUnexpectedEOF}
	close(chunks)
	body, err := readWholeStream(context.Background(), chunks)
	if string(body) != "teil" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("body = %q, err = %v; want the part and the break", body, err)
	}
}
