package api

// CUSTOM (cpamc-custom): OpenAI-style image generation backed by MiniMax image-01.
// See CUSTOM_FEATURES.md.
//
// POST /v1/images/generations  (client API key)
//   body: {"model": "minimax/image-01", "prompt": "...", "n": 1, "size": "1024x1024",
//          "response_format": "b64_json"}
//   -> {"created": ..., "data": [{"b64_json": "..."}]}
//
// Only MiniMax image models are handled here; every other model falls through to
// the upstream images handler. The MiniMax key comes from the openai-compatibility
// entry (customMinimaxKey) and never leaves the server.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

const (
	customImagesURL       = "https://api.minimax.io/v1/image_generation"
	customImagesH3URL     = "https://api.minimax.io/v1/images/generations"
	customImagesH3EditURL = "https://api.minimax.io/v1/images/edits"
	// customImagesH3EditMaxBody is MiniMax's own limit on an edit request body.
	customImagesH3EditMaxBody = 64 << 20
	customImagesMaxPrompt     = 1500
	customImagesMaxN          = 9
)

type customImagesRequest struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	N              int    `json:"n"`
	Size           string `json:"size"`
	AspectRatio    string `json:"aspect_ratio"`
	ResponseFormat string `json:"response_format"`
	Seed           *int64 `json:"seed"`
	PromptOptim    *bool  `json:"prompt_optimizer"`
}

// customImagesMinimaxModel returns the MiniMax model id for a requested model, or "".
func customImagesMinimaxModel(model string) string {
	base := strings.ToLower(strings.TrimSpace(model))
	if !strings.HasPrefix(base, "minimax/") {
		// Bare "image-01" is MiniMax-only today, but require the prefix so a
		// future upstream model with the same name is never hijacked.
		return ""
	}
	base = strings.TrimSpace(strings.TrimPrefix(base, "minimax/"))
	switch base {
	case "image-01", "image-01-live":
		return base
	}
	return ""
}

// customImagesSize maps an OpenAI size ("WxH") to MiniMax width/height, clamped to
// [512, 2048] and rounded to a multiple of 8. "auto"/empty means MiniMax's 1:1 default.
func customImagesSize(size string) (int, int, bool) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(size)), "x")
	if len(parts) != 2 {
		return 0, 0, false
	}
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	fit := func(v int) int {
		if v < 512 {
			v = 512
		}
		if v > 2048 {
			v = 2048
		}
		return v / 8 * 8
	}
	return fit(w), fit(h), true
}

// customImagesH3Model returns MiniMax's H3-Image model id for a requested model, or "".
func customImagesH3Model(model string) string {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "minimax/minimax-h3-image":
		return "MiniMax-H3-Image"
	}
	return ""
}

func (s *Server) customImagesDispatch(upstream, chat gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		raw, err := io.ReadAll(c.Request.Body)
		_ = c.Request.Body.Close()
		c.Request.Body = io.NopCloser(bytes.NewReader(raw))
		if err == nil {
			var peek struct {
				Model string `json:"model"`
			}
			if json.Unmarshal(raw, &peek) == nil && customImagesMinimaxModel(peek.Model) != "" {
				s.customImages(c, raw)
				return
			}
			if h3 := customImagesH3Model(peek.Model); h3 != "" {
				s.customImagesH3(c, raw, h3)
				return
			}
			if handlers.IsGoogleImageModel(peek.Model) {
				s.customImagesGemini(c, raw, chat)
				return
			}
		}
		upstream(c)
	}
}

func (s *Server) customImages(c *gin.Context, raw []byte) {
	var req customImagesRequest
	if err := json.Unmarshal(raw, &req); err != nil || strings.TrimSpace(req.Prompt) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "prompt is required"}})
		return
	}
	prompt := strings.TrimSpace(req.Prompt)
	if r := []rune(prompt); len(r) > customImagesMaxPrompt {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": fmt.Sprintf("prompt exceeds %d characters", customImagesMaxPrompt)}})
		return
	}
	key := s.customMinimaxKey()
	if key == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"message": "no MiniMax credential configured"}})
		return
	}
	n := req.N
	if n <= 0 {
		n = 1
	}
	if n > customImagesMaxN {
		n = customImagesMaxN
	}
	wantURL := strings.EqualFold(strings.TrimSpace(req.ResponseFormat), "url")
	format := "base64"
	if wantURL {
		format = "url"
	}
	payload := map[string]any{
		"model":           customImagesMinimaxModel(req.Model),
		"prompt":          prompt,
		"n":               n,
		"response_format": format,
	}
	if ar := strings.TrimSpace(req.AspectRatio); ar != "" {
		payload["aspect_ratio"] = ar
	} else if w, h, ok := customImagesSize(req.Size); ok {
		payload["width"] = w
		payload["height"] = h
	}
	if req.Seed != nil {
		payload["seed"] = *req.Seed
	}
	if req.PromptOptim != nil {
		payload["prompt_optimizer"] = *req.PromptOptim
	}
	body, _ := json.Marshal(payload)

	ctx, cancel := context.WithTimeout(c.Request.Context(), 180*time.Second)
	defer cancel()
	up, _ := http.NewRequestWithContext(ctx, http.MethodPost, customImagesURL, bytes.NewReader(body))
	up.Header.Set("Authorization", "Bearer "+key)
	up.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(up)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "image upstream request failed"}})
		return
	}
	defer resp.Body.Close()
	respRaw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<20))

	out, status, msg := customImagesTranslate(respRaw, resp.StatusCode, wantURL)
	if status != http.StatusOK {
		c.JSON(status, gin.H{"error": gin.H{"message": msg}})
		return
	}
	c.JSON(http.StatusOK, out)
}

// customImagesEditsDispatch sends multipart edits for minimax/MiniMax-H3-Image to
// MiniMax; every other model goes to the upstream edits handler.
func (s *Server) customImagesEditsDispatch(upstream gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !strings.HasPrefix(c.ContentType(), "multipart/form-data") {
			upstream(c)
			return
		}
		// The configured request-body cap is enforced by the server middleware.
		// Stop before it so an oversized body reaches that check instead of a parse error.
		limit := int64(customImagesH3EditMaxBody)
		if maxBytes := s.maxRequestBodyBytes(); maxBytes > 0 && maxBytes < limit {
			limit = maxBytes
		}
		body := c.Request.Body
		raw, err := io.ReadAll(io.LimitReader(body, limit+1))
		if err != nil || int64(len(raw)) > limit {
			// The prefix is not a complete request. Put the original reader back so
			// the size limit answers 413 instead of a truncated multipart parse.
			c.Request.Body = body
			upstream(c)
			return
		}
		_ = body.Close()
		c.Request.Body = io.NopCloser(bytes.NewReader(raw))
		form, errForm := customImagesMultipart(c.Request.Header.Get("Content-Type"), raw)
		if errForm != nil {
			upstream(c)
			return
		}
		h3 := customImagesH3Model(form.model)
		if h3 == "" {
			upstream(c)
			return
		}
		s.customImagesH3Edit(c, form, h3)
	}
}

// customImagesForm is a parsed multipart edit request, in field order.
type customImagesForm struct {
	model string
	parts []customImagesPart
}

// customImagesPart is one multipart field or file.
type customImagesPart struct {
	name        string
	fileName    string
	contentType string
	data        []byte
}

func customImagesMultipart(contentType string, raw []byte) (customImagesForm, error) {
	var form customImagesForm
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return form, err
	}
	reader := multipart.NewReader(bytes.NewReader(raw), params["boundary"])
	for {
		part, errPart := reader.NextPart()
		if errPart == io.EOF {
			return form, nil
		}
		if errPart != nil {
			return form, errPart
		}
		data, errRead := io.ReadAll(part)
		if errRead != nil {
			return form, errRead
		}
		if part.FormName() == "model" {
			form.model = string(data)
		}
		form.parts = append(form.parts, customImagesPart{
			name: part.FormName(), fileName: part.FileName(),
			contentType: part.Header.Get("Content-Type"), data: data,
		})
	}
}

// customImagesH3Edit rebuilds the multipart body with MiniMax's model id and
// response_format b64_json unless the caller chose one, then returns MiniMax's
// status and body unchanged.
func (s *Server) customImagesH3Edit(c *gin.Context, form customImagesForm, model string) {
	key := s.customMinimaxKey()
	if key == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"message": "no MiniMax credential configured"}})
		return
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	hasFormat := false
	for _, part := range form.parts {
		data := part.data
		if part.name == "model" {
			data = []byte(model)
		}
		if part.name == "response_format" {
			hasFormat = true
		}
		header := textproto.MIMEHeader{}
		disposition := fmt.Sprintf(`form-data; name=%q`, part.name)
		if part.fileName != "" {
			disposition += fmt.Sprintf(`; filename=%q`, part.fileName)
		}
		header.Set("Content-Disposition", disposition)
		if part.contentType != "" {
			header.Set("Content-Type", part.contentType)
		}
		field, _ := writer.CreatePart(header)
		_, _ = field.Write(data)
	}
	if !hasFormat {
		_ = writer.WriteField("response_format", "b64_json")
	}
	_ = writer.Close()

	up, _ := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, customImagesH3EditURL, &body)
	up.Header.Set("Authorization", "Bearer "+key)
	up.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := http.DefaultClient.Do(up)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "image upstream request failed"}})
		return
	}
	defer resp.Body.Close()
	respRaw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	c.Data(resp.StatusCode, "application/json", respRaw)
}

// customImagesH3 forwards an OpenAI-shaped request to MiniMax's OpenAI-compatible
// H3-Image route. Only the model id changes; response_format defaults to b64_json
// like OpenAI's images API. MiniMax's status and body are returned unchanged.
func (s *Server) customImagesH3(c *gin.Context, raw []byte, model string) {
	var req map[string]any
	if err := json.Unmarshal(raw, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid request body"}})
		return
	}
	key := s.customMinimaxKey()
	if key == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"message": "no MiniMax credential configured"}})
		return
	}
	req["model"] = model
	if _, ok := req["response_format"]; !ok {
		req["response_format"] = "b64_json"
	}
	body, _ := json.Marshal(req)

	up, _ := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, customImagesH3URL, bytes.NewReader(body))
	up.Header.Set("Authorization", "Bearer "+key)
	up.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(up)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "image upstream request failed"}})
		return
	}
	defer resp.Body.Close()
	respRaw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	c.Data(resp.StatusCode, "application/json", respRaw)
}

// customImagesTranslate converts a MiniMax image_generation response into the
// OpenAI images response shape. Returns (body, httpStatus, errorMessage).
func customImagesTranslate(raw []byte, upstreamStatus int, wantURL bool) (gin.H, int, string) {
	var mm struct {
		Data struct {
			ImageURLs   []string `json:"image_urls"`
			ImageBase64 []string `json:"image_base64"`
		} `json:"data"`
		BaseResp struct {
			StatusCode int    `json:"status_code"`
			StatusMsg  string `json:"status_msg"`
		} `json:"base_resp"`
	}
	if err := json.Unmarshal(raw, &mm); err != nil {
		return nil, http.StatusBadGateway, fmt.Sprintf("image failed: upstream status %d", upstreamStatus)
	}
	if mm.BaseResp.StatusCode != 0 {
		status := http.StatusBadGateway
		switch mm.BaseResp.StatusCode {
		case 1002:
			status = http.StatusTooManyRequests
		case 1026, 2013:
			status = http.StatusBadRequest
		case 1008:
			status = http.StatusPaymentRequired
		}
		return nil, status, fmt.Sprintf("image failed: %s (minimax %d)", mm.BaseResp.StatusMsg, mm.BaseResp.StatusCode)
	}
	items := make([]gin.H, 0, len(mm.Data.ImageBase64)+len(mm.Data.ImageURLs))
	if wantURL {
		for _, u := range mm.Data.ImageURLs {
			items = append(items, gin.H{"url": u})
		}
	} else {
		for _, b := range mm.Data.ImageBase64 {
			items = append(items, gin.H{"b64_json": b})
		}
	}
	if len(items) == 0 {
		return nil, http.StatusBadGateway, "image failed: no images returned (content may have been filtered)"
	}
	return gin.H{"created": time.Now().Unix(), "data": items}, http.StatusOK, ""
}
