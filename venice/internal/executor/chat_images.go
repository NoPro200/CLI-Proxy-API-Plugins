package executor

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"path"
	"strings"

	"github.com/trungking/cpa-plugin-venice/internal/models"
)

// The Venice web app attaches at most three images to a message and shrinks
// each to 4320 px on the long side (fitEditImage) and 3.5 MiB.
const (
	maxChatImages     = 3
	maxChatImageBytes = 3670016
)

// imagePathKey marks, in a prompt message, the message the chat images belong
// to; venicePrompt turns it into the list the web app sends there.
const imagePathKey = "imagePath"

// chatImages are the images of the newest message that has any, ready to send.
// The web app sends only those: images of older messages stay behind.
type chatImages struct {
	attached int      // images in that message
	urls     []string // data: URLs within the web app's limits
	notes    []string // why attached images were left out
}

// visionOf tells whether a model takes images; a variable so tests can set it.
var visionOf = models.Vision

// collectChatImages reads and shrinks the images of the newest message that
// has any. Only embedded (data:) images go: fetching a linked one would let a
// client make the proxy request any URL.
func collectChatImages(messages []openAIMessage) *chatImages {
	set := &chatImages{}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "system" {
			continue
		}
		refs := imageRefs(messages[i].Content)
		if len(refs) == 0 {
			continue
		}
		set.attached = len(refs)
		for j, ref := range refs {
			if len(set.urls) == maxChatImages {
				set.notes = append(set.notes, fmt.Sprintf("%d more attached images were left out: Venice takes %d per message.", len(refs)-j, maxChatImages))
				break
			}
			url, errImage := chatImageURL(ref)
			if errImage != nil {
				set.notes = append(set.notes, fmt.Sprintf("Attached image %d was left out: %v.", j+1, errImage))
				continue
			}
			set.urls = append(set.urls, url)
		}
		return set
	}
	return set
}

// imageRefs returns the image URLs of a message's content parts.
func imageRefs(content any) []string {
	parts, _ := content.([]any)
	var refs []string
	for _, item := range parts {
		part, _ := item.(map[string]any)
		if kind, _ := part["type"].(string); kind != "image_url" && kind != "input_image" {
			continue
		}
		raw, _ := json.Marshal(part)
		if ref := imageRefURL(raw); ref != "" {
			refs = append(refs, ref)
		}
	}
	return refs
}

func chatImageURL(ref string) (string, error) {
	if !strings.HasPrefix(strings.TrimSpace(ref), "data:") {
		return "", fmt.Errorf("it is a link, and only embedded images reach Venice")
	}
	upload, errDecode := decodeDataURL(ref, "image")
	if errDecode != nil {
		return "", errDecode
	}
	if !strings.HasPrefix(upload.ContentType, "image/") {
		return "", fmt.Errorf("it is %s, not an image", upload.ContentType)
	}
	fitted, errFit := fitChatImage(upload)
	if errFit != nil {
		return "", errFit
	}
	return "data:" + fitted.ContentType + ";base64," + base64.StdEncoding.EncodeToString(fitted.Data), nil
}

// fitChatImage brings an image within the web app's limits. One still above
// 3.5 MiB goes out as JPEG, at falling quality and then smaller, as the web app
// does.
func fitChatImage(upload imageUpload) (imageUpload, error) {
	fitted, errFit := fitEditImage(upload)
	if errFit != nil || len(fitted.Data) <= maxChatImageBytes {
		return fitted, errFit
	}
	src, _, errDecode := image.Decode(bytes.NewReader(fitted.Data))
	if errDecode != nil {
		return imageUpload{}, fmt.Errorf("it has %.1f MB, Venice takes 3.5 MB, and its format cannot be shrunk here", float64(len(fitted.Data))/1048576)
	}
	bounds := src.Bounds()
	name := strings.TrimSuffix(fitted.Name, path.Ext(fitted.Name)) + ".jpg"
	for scale := 1.0; scale > 0.05; scale *= 0.9 {
		img := image.Image(src)
		if scale < 1 {
			img = downscale(src, max(1, int(float64(bounds.Dx())*scale)), max(1, int(float64(bounds.Dy())*scale)))
		}
		for quality := 90; quality >= 70; quality -= 10 {
			var out bytes.Buffer
			if errEncode := jpeg.Encode(&out, img, &jpeg.Options{Quality: quality}); errEncode != nil {
				return imageUpload{}, errEncode
			}
			if out.Len() <= maxChatImageBytes {
				return imageUpload{Name: name, ContentType: "image/jpeg", Data: out.Bytes()}, nil
			}
		}
	}
	return imageUpload{}, fmt.Errorf("it could not be shrunk to 3.5 MB")
}

// venicePrompt is the prompt as Venice gets it: the chat images go as
// imagePath on the message that had them, or on the last user message when
// fitting the context cut or dropped that one. A model the web list marks as
// without vision gets a note instead, so it does not guess.
func venicePrompt(prompt []map[string]string, images *chatImages, model string) any {
	if images == nil || images.attached == 0 {
		for _, message := range prompt {
			delete(message, imagePathKey)
		}
		return prompt
	}
	out := make([]map[string]any, len(prompt))
	target, lastUser := -1, -1
	for i, message := range prompt {
		out[i] = map[string]any{"role": message["role"], "content": message["content"]}
		if _, marked := message[imagePathKey]; marked {
			target = i
		}
		if message["role"] == "user" {
			lastUser = i
		}
	}
	if target < 0 {
		target = lastUser
	}
	if target < 0 {
		return out
	}
	urls, notes := images.urls, images.notes
	if vision, known := visionOf(model); known && !vision {
		urls = nil
		notes = []string{fmt.Sprintf("The user attached %d image(s), but this model cannot see images; say so instead of guessing what they show.", images.attached)}
	}
	if len(urls) > 0 {
		out[target][imagePathKey] = urls
	}
	if repairLog != nil {
		fmt.Fprintf(repairLog, "venice images: model=%s attached=%d sent=%d notes=%d\n", model, images.attached, len(urls), len(notes))
	}
	if len(notes) > 0 {
		out[target]["content"] = strings.TrimSpace(out[target]["content"].(string) + "\n\n(" + strings.Join(notes, " ") + ")")
	}
	return out
}
