package api

// CUSTOM (cpamc-custom): tests for the MiniMax image-generation route.

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestCustomImagesMinimaxModel(t *testing.T) {
	cases := map[string]string{
		"minimax/image-01":      "image-01",
		"MiniMax/Image-01":      "image-01",
		"minimax/image-01-live": "image-01-live",
		"image-01":              "",
		"gpt-image-2.5":         "",
		"minimax/MiniMax-M3":    "",
		"":                      "",
	}
	for in, want := range cases {
		if got := customImagesMinimaxModel(in); got != want {
			t.Errorf("customImagesMinimaxModel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCustomImagesH3Model(t *testing.T) {
	cases := map[string]string{
		"minimax/MiniMax-H3-Image":           "MiniMax-H3-Image",
		"MINIMAX/minimax-h3-image":           "MiniMax-H3-Image",
		"minimax/MiniMax-H3-Image-Highspeed": "",
		"MiniMax-H3-Image":                   "",
		"minimax/image-01":                   "",
	}
	for in, want := range cases {
		if got := customImagesH3Model(in); got != want {
			t.Errorf("customImagesH3Model(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCustomImagesSize(t *testing.T) {
	cases := []struct {
		in   string
		w, h int
		ok   bool
	}{
		{"1024x1024", 1024, 1024, true},
		{"1536x1024", 1536, 1024, true},
		{"256x256", 512, 512, true},
		{"4096x1001", 2048, 1000, true},
		{"auto", 0, 0, false},
		{"", 0, 0, false},
	}
	for _, tc := range cases {
		w, h, ok := customImagesSize(tc.in)
		if w != tc.w || h != tc.h || ok != tc.ok {
			t.Errorf("customImagesSize(%q) = %d,%d,%v want %d,%d,%v", tc.in, w, h, ok, tc.w, tc.h, tc.ok)
		}
	}
}

func TestCustomImagesTranslate(t *testing.T) {
	ok := []byte(`{"data":{"image_base64":["QUJD"]},"base_resp":{"status_code":0,"status_msg":"success"}}`)
	out, status, _ := customImagesTranslate(ok, 200, false)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	items := out["data"].([]gin.H)
	if len(items) != 1 || items[0]["b64_json"] != "QUJD" {
		t.Fatalf("unexpected data: %#v", items)
	}

	urls := []byte(`{"data":{"image_urls":["https://x/y.jpeg"]},"base_resp":{"status_code":0}}`)
	out, status, _ = customImagesTranslate(urls, 200, true)
	if status != http.StatusOK || out["data"].([]gin.H)[0]["url"] != "https://x/y.jpeg" {
		t.Fatalf("url translate failed: %d %#v", status, out)
	}

	sensitive := []byte(`{"base_resp":{"status_code":1026,"status_msg":"sensitive"}}`)
	if _, status, msg := customImagesTranslate(sensitive, 200, false); status != http.StatusBadRequest || msg == "" {
		t.Fatalf("sensitive: status=%d msg=%q", status, msg)
	}
	rate := []byte(`{"base_resp":{"status_code":1002,"status_msg":"rate"}}`)
	if _, status, _ := customImagesTranslate(rate, 200, false); status != http.StatusTooManyRequests {
		t.Fatalf("rate: status=%d", status)
	}
	empty := []byte(`{"data":{},"base_resp":{"status_code":0}}`)
	if _, status, _ := customImagesTranslate(empty, 200, false); status != http.StatusBadGateway {
		t.Fatalf("empty: status=%d", status)
	}
	if _, status, _ := customImagesTranslate([]byte("not json"), 500, false); status != http.StatusBadGateway {
		t.Fatalf("garbage: status=%d", status)
	}
}

func TestCustomImagesDispatchPassesOtherModelsUpstream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := &Server{}
	var upstreamBody []byte
	upstream := func(c *gin.Context) {
		upstreamBody, _ = io.ReadAll(c.Request.Body)
		c.Status(http.StatusTeapot)
	}
	r := gin.New()
	var chatBody []byte
	chat := func(c *gin.Context) {
		chatBody, _ = io.ReadAll(c.Request.Body)
		c.Data(http.StatusOK, "application/json", []byte(`{"choices":[{"message":{"images":[{"image_url":{"url":"data:image/png;base64,QUJD"}}]}}]}`))
	}
	r.POST("/v1/images/generations", s.customImagesDispatch(upstream, chat))

	body := []byte(`{"model":"gpt-image-2.5","prompt":"apple"}`)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader(body)))
	if w.Code != http.StatusTeapot {
		t.Fatalf("expected upstream handler, got %d", w.Code)
	}
	if !bytes.Equal(upstreamBody, body) {
		t.Fatalf("upstream body not preserved: %s", upstreamBody)
	}

	// Gemini image model (Nano Banana): asked through chat, the data URL comes back as b64_json.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader([]byte(`{"model":"gemini-3.1-flash-image","prompt":"apple","size":"1024x1024"}`))))
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"b64_json":"QUJD"`)) {
		t.Fatalf("expected the chat image as b64_json, got %d: %s", w.Code, w.Body.String())
	}
	if !bytes.Contains(chatBody, []byte(`"model":"gemini-3.1-flash-image"`)) || !bytes.Contains(chatBody, []byte(`"stream":false`)) {
		t.Fatalf("unexpected chat body: %s", chatBody)
	}

	// MiniMax model with no credential configured: handled locally, 503.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader([]byte(`{"model":"minimax/image-01","prompt":"apple"}`))))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 without MiniMax key, got %d: %s", w.Code, w.Body.String())
	}

	// Missing prompt: 400 before any credential lookup.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader([]byte(`{"model":"minimax/image-01"}`))))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without prompt, got %d", w.Code)
	}
}

func TestCustomImagesEditsDispatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := &Server{}
	var upstreamBody []byte
	upstream := func(c *gin.Context) {
		upstreamBody, _ = io.ReadAll(c.Request.Body)
		c.Status(http.StatusTeapot)
	}
	r := gin.New()
	r.POST("/v1/images/edits", s.customImagesEditsDispatch(upstream))
	edit := func(model string) (*httptest.ResponseRecorder, []byte) {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		_ = writer.WriteField("model", model)
		_ = writer.WriteField("prompt", "apple")
		file, _ := writer.CreateFormFile("image", "reference.png")
		_, _ = file.Write([]byte("png bytes"))
		_ = writer.Close()
		request := httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(body.Bytes()))
		request.Header.Set("Content-Type", writer.FormDataContentType())
		w := httptest.NewRecorder()
		r.ServeHTTP(w, request)
		return w, body.Bytes()
	}

	w, sent := edit("gpt-image-2.5")
	if w.Code != http.StatusTeapot || !bytes.Equal(upstreamBody, sent) {
		t.Fatalf("other models must reach upstream unchanged: %d", w.Code)
	}
	// H3 with no MiniMax credential: handled locally, 503.
	if w, _ = edit("minimax/MiniMax-H3-Image"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 without MiniMax key, got %d", w.Code)
	}
}
