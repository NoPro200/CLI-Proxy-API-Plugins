package executor

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math/rand"
	"strings"
	"testing"
)

func pngDataURL(t *testing.T, width, height int, noise bool) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	rng := rand.New(rand.NewSource(1))
	for y := range height {
		for x := range width {
			c := color.NRGBA{R: uint8(x), G: uint8(y), B: 90, A: 255}
			if noise {
				c = color.NRGBA{R: uint8(rng.Intn(256)), G: uint8(rng.Intn(256)), B: uint8(rng.Intn(256)), A: 255}
			}
			img.SetNRGBA(x, y, c)
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(out.Bytes())
}

func imagePart(url string) map[string]any {
	return map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}}
}

type sentMessage struct {
	Role      string   `json:"role"`
	Content   string   `json:"content"`
	ImagePath []string `json:"imagePath"`
}

func sentPrompt(t *testing.T, req openAIRequest, model string) []sentMessage {
	t.Helper()
	req.images = collectChatImages(req.Messages)
	body, err := buildVeniceBody(req, model)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Prompt []sentMessage `json:"prompt"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), `"imagePath":""`) {
		t.Fatalf("an image mark reached Venice: %s", body)
	}
	return payload.Prompt
}

func withVision(t *testing.T, supported, known bool) {
	t.Helper()
	saved := visionOf
	visionOf = func(string) (bool, bool) { return supported, known }
	t.Cleanup(func() { visionOf = saved })
}

func TestChatImagesGoOnTheLastUserMessage(t *testing.T) {
	withVision(t, true, true)
	old, current := pngDataURL(t, 2, 2, false), pngDataURL(t, 3, 3, false)
	req := openAIRequest{Messages: []openAIMessage{
		{Role: "user", Content: []any{map[string]any{"type": "text", "text": "first"}, imagePart(old)}},
		{Role: "assistant", Content: "a gradient"},
		{Role: "user", Content: []any{map[string]any{"type": "text", "text": "and this?"}, imagePart(current)}},
	}}
	prompt := sentPrompt(t, req, "m")
	if len(prompt) != 3 || prompt[0].ImagePath != nil || len(prompt[2].ImagePath) != 1 {
		t.Fatalf("only the newest images should go, on the last user message: %+v", prompt)
	}
	if prompt[2].ImagePath[0] != current || prompt[2].Content != "and this?" {
		t.Fatalf("newest message changed: %+v", prompt[2])
	}

	// Venice reads imagePath only on the last message, so a follow-up carries them.
	req.Messages = append(req.Messages, openAIMessage{Role: "assistant", Content: "another one"}, openAIMessage{Role: "user", Content: "which colors?"})
	prompt = sentPrompt(t, req, "m")
	if prompt[2].ImagePath != nil || len(prompt[4].ImagePath) != 1 || prompt[4].ImagePath[0] != current {
		t.Fatalf("a follow-up should carry the images: %+v", prompt)
	}

	// OpenWebUI's memory recall puts a tool round after the user's request.
	req.Messages = []openAIMessage{
		{Role: "user", Content: []any{map[string]any{"type": "text", "text": "what is this?"}, imagePart(current)}},
		{Role: "assistant", ToolCalls: []openAIToolCall{{ID: "fc1", Type: "function", Function: openAIFunctionCall{Name: "recall_memories", Arguments: "{}"}}}},
		{Role: "tool", ToolCallID: "fc1", Content: "<memory_context>none</memory_context>"},
	}
	prompt = sentPrompt(t, req, "m")
	if last := prompt[len(prompt)-1]; last.Role != "user" || len(last.ImagePath) != 1 || prompt[0].ImagePath != nil {
		t.Fatalf("after a tool round the images should go on the tool result: %+v", prompt)
	}

	// An image-only message is sent, with empty text.
	req.Messages = []openAIMessage{{Role: "user", Content: []any{imagePart(current)}}}
	if prompt = sentPrompt(t, req, "m"); len(prompt) != 1 || prompt[0].Content != "" || len(prompt[0].ImagePath) != 1 {
		t.Fatalf("an image without text should still go: %+v", prompt)
	}
}

func TestChatImagesKeepTheWebAppLimitsAndExplainWhatIsLeftOut(t *testing.T) {
	withVision(t, true, true)
	small := pngDataURL(t, 2, 2, false)
	req := openAIRequest{Messages: []openAIMessage{{Role: "user", Content: []any{
		map[string]any{"type": "text", "text": "compare"},
		imagePart("https://example.com/cat.png"),
		imagePart(small), imagePart(small), imagePart(small), imagePart(small),
	}}}}
	prompt := sentPrompt(t, req, "m")
	if len(prompt[0].ImagePath) != maxChatImages {
		t.Fatalf("want %d images, got %d", maxChatImages, len(prompt[0].ImagePath))
	}
	for _, want := range []string{"compare", "Attached image 1 was left out: it is a link", "1 more attached images were left out: Venice takes 3 per message."} {
		if !strings.Contains(prompt[0].Content, want) {
			t.Fatalf("content lacks %q: %q", want, prompt[0].Content)
		}
	}
}

func TestChatImagesBecomeANoteForModelsWithoutVision(t *testing.T) {
	withVision(t, false, true)
	req := openAIRequest{Messages: []openAIMessage{{Role: "user", Content: []any{
		map[string]any{"type": "text", "text": "what is this?"}, imagePart(pngDataURL(t, 2, 2, false)),
	}}}}
	prompt := sentPrompt(t, req, "m")
	if prompt[0].ImagePath != nil || !strings.Contains(prompt[0].Content, "this model cannot see images") {
		t.Fatalf("a model without vision should get a note instead of images: %+v", prompt[0])
	}
	// Unknown vision sends the images and lets Venice decide.
	withVision(t, false, false)
	if prompt = sentPrompt(t, req, "m"); len(prompt[0].ImagePath) != 1 {
		t.Fatalf("unknown vision should still send the image: %+v", prompt[0])
	}
}

func TestChatWithoutImagesSendsNoImagePath(t *testing.T) {
	req := openAIRequest{Messages: []openAIMessage{{Role: "user", Content: "hi"}}}
	body, err := buildVeniceBody(req, "m")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "imagePath") {
		t.Fatalf("a chat without images sent imagePath: %s", body)
	}
}

func TestFitChatImageShrinksBelowTheWebAppLimit(t *testing.T) {
	upload, err := decodeDataURL(pngDataURL(t, 1500, 1500, true), "noise")
	if err != nil {
		t.Fatal(err)
	}
	if len(upload.Data) <= maxChatImageBytes {
		t.Fatalf("test image too small to need shrinking: %d bytes", len(upload.Data))
	}
	fitted, err := fitChatImage(upload)
	if err != nil {
		t.Fatal(err)
	}
	if len(fitted.Data) > maxChatImageBytes || fitted.ContentType != "image/jpeg" {
		t.Fatalf("fitted image: %s, %d bytes", fitted.ContentType, len(fitted.Data))
	}
	if _, _, err := image.DecodeConfig(bytes.NewReader(fitted.Data)); err != nil {
		t.Fatalf("fitted image does not decode: %v", err)
	}
}
