package api

// CUSTOM (cpamc-custom): Gemini image models (Nano Banana) on /v1/images/generations.
// See CUSTOM_FEATURES.md ("Gemini image models on the images endpoint").
//
// Gemini image models answer on chat completions with `message.images[].image_url.url`
// as a data URL. Here an images request for one of them becomes a non-streaming chat
// completion, runs through the normal chat handler (same auth, routing, accounts and
// usage), and the images in the answer come back as `data[].b64_json`.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type customGeminiImagesRequest struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
	N      int    `json:"n"`
	Size   string `json:"size"`
}

type customGeminiChatAnswer struct {
	Choices []struct {
		Message struct {
			Images []struct {
				ImageURL struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"images"`
		} `json:"message"`
	} `json:"choices"`
}

// customImagesGeminiChatBody turns an images request into the chat completion that asks the model for the image.
func customImagesGeminiChatBody(req customGeminiImagesRequest) []byte {
	prompt := strings.TrimSpace(req.Prompt)
	if size := strings.TrimSpace(req.Size); size != "" && !strings.EqualFold(size, "auto") {
		prompt += "\n\nImage size: " + size + "."
	}
	message := map[string]any{"role": "user", "content": prompt}
	body := map[string]any{"model": req.Model, "messages": []any{message}, "stream": false}
	raw, _ := json.Marshal(body)
	return raw
}

// customImagesGeminiData takes the images of a chat answer (data URLs) and returns them as images data.
func customImagesGeminiData(answer []byte) []gin.H {
	var parsed customGeminiChatAnswer
	if json.Unmarshal(answer, &parsed) != nil {
		return nil
	}
	data := []gin.H{}
	for _, choice := range parsed.Choices {
		for _, image := range choice.Message.Images {
			url := image.ImageURL.URL
			comma := strings.Index(url, ",")
			if !strings.HasPrefix(url, "data:") || comma < 0 {
				continue
			}
			data = append(data, gin.H{"b64_json": url[comma+1:]})
		}
	}
	return data
}

// customImagesGemini answers an images request for a Gemini image model through the chat handler.
func (s *Server) customImagesGemini(c *gin.Context, raw []byte, chat gin.HandlerFunc) {
	var req customGeminiImagesRequest
	if err := json.Unmarshal(raw, &req); err != nil || strings.TrimSpace(req.Prompt) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "prompt is required"}})
		return
	}
	n := req.N
	if n <= 0 {
		n = 1
	}
	if n > customImagesMaxN {
		n = customImagesMaxN
	}
	body := customImagesGeminiChatBody(req)
	data := []gin.H{}
	for range n {
		recorder := &customImagesRecorder{header: http.Header{}, status: http.StatusOK}
		inner := c.Copy()
		inner.Request = c.Request.Clone(c.Request.Context())
		inner.Request.Body = io.NopCloser(bytes.NewReader(body))
		inner.Request.ContentLength = int64(len(body))
		inner.Request.URL.Path = "/v1/chat/completions"
		inner.Writer = recorder
		chat(inner)
		if recorder.status != http.StatusOK {
			c.Data(recorder.status, "application/json", recorder.body.Bytes())
			return
		}
		images := customImagesGeminiData(recorder.body.Bytes())
		data = append(data, images...)
	}
	if len(data) == 0 {
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "the model answered without an image"}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"created": time.Now().Unix(), "data": data})
}

// customImagesRecorder keeps the chat handler's answer instead of sending it.
type customImagesRecorder struct {
	gin.ResponseWriter
	header http.Header
	body   bytes.Buffer
	status int
	wrote  bool
}

func (r *customImagesRecorder) Header() http.Header         { return r.header }
func (r *customImagesRecorder) Write(b []byte) (int, error) { r.wrote = true; return r.body.Write(b) }
func (r *customImagesRecorder) WriteString(s string) (int, error) {
	r.wrote = true
	return r.body.WriteString(s)
}
func (r *customImagesRecorder) WriteHeader(code int) { r.status = code }
func (r *customImagesRecorder) WriteHeaderNow()      {}
func (r *customImagesRecorder) Status() int          { return r.status }
func (r *customImagesRecorder) Size() int            { return r.body.Len() }
func (r *customImagesRecorder) Written() bool        { return r.wrote }
func (r *customImagesRecorder) Flush()               {}
