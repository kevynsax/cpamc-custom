package api

// CUSTOM (cpamc-custom): OpenAI-style text-to-speech backed by MiniMax T2A
// (gpt-4o-mini-tts* goes to OpenAI with the openai-live platform key).
// See CUSTOM_FEATURES.md.
//
// POST /v1/audio/speech  (client API key, same auth as /v1/chat/completions)
//   body: {"input": "...", "voice": "English_expressive_narrator", "speed": 1.0,
//          "model": "speech-2.8-hd", "response_format": "mp3",
//          "emotion": "surprised", "vol": 1.5, "pitch": 0}
//   emotion/vol/pitch/speed may also arrive inside "voice_setting"; top-level wins.
//   -> audio bytes (audio/mpeg)
//
// The MiniMax subscription key comes from the openai-compatibility entry whose
// base URL is MiniMax; it never leaves the server.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// customQuotaView serves the cached quota snapshot to client access keys.
// CUSTOM (cpamc-custom): no management key, never refreshes upstream.
func (s *Server) customQuotaView(c *gin.Context) {
	if s == nil || s.mgmt == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "quota view unavailable"})
		return
	}
	s.mgmt.CustomQuotaView(c)
}

const (
	customSpeechURL          = "https://api.minimax.io/v1/t2a_v2"
	customSpeechDefaultModel = "speech-2.8-hd"
	customSpeechDefaultVoice = "English_expressive_narrator"
	customSpeechMaxChars     = 10000
	customOpenAISpeechURL    = "https://api.openai.com/v1/audio/speech"
)

// customSpeechEmotions are MiniMax T2A v2 voice_setting.emotion values.
// MiniMax rejects fluent/whisper on models that do not support them.
var customSpeechEmotions = map[string]bool{
	"happy": true, "sad": true, "angry": true, "fearful": true, "disgusted": true,
	"surprised": true, "calm": true, "fluent": true, "whisper": true,
}

// customSpeechVoiceSetting is the optional MiniMax-style voice_setting a client
// may send; top-level request fields win over it.
type customSpeechVoiceSetting struct {
	Emotion string   `json:"emotion"`
	Pitch   *int     `json:"pitch"`
	Vol     *float64 `json:"vol"`
	Speed   float64  `json:"speed"`
}

type customSpeechRequest struct {
	Input          string                    `json:"input"`
	Voice          string                    `json:"voice"`
	Model          string                    `json:"model"`
	Speed          float64                   `json:"speed"`
	ResponseFormat string                    `json:"response_format"`
	Instructions   string                    `json:"instructions"`
	LanguageBoost  string                    `json:"language_boost"`
	Emotion        string                    `json:"emotion"`
	Pitch          *int                      `json:"pitch"`
	Vol            *float64                  `json:"vol"`
	VoiceSetting   *customSpeechVoiceSetting `json:"voice_setting"`
}

// customSpeechUpstreamVoice is the voice_setting sent to MiniMax.
type customSpeechUpstreamVoice struct {
	VoiceID string  `json:"voice_id"`
	Speed   float64 `json:"speed"`
	Vol     float64 `json:"vol"`
	Pitch   int     `json:"pitch"`
	Emotion string  `json:"emotion,omitempty"`
}

// customSpeechVoice merges top-level fields over voice_setting, applies the
// defaults (speed 1, vol 1, pitch 0, no emotion) and validates MiniMax's ranges.
func customSpeechVoice(req customSpeechRequest, voiceID string) (customSpeechUpstreamVoice, string) {
	nested := customSpeechVoiceSetting{}
	if req.VoiceSetting != nil {
		nested = *req.VoiceSetting
	}
	voice := customSpeechUpstreamVoice{VoiceID: voiceID, Speed: 1, Vol: 1}
	if nested.Speed > 0 {
		voice.Speed = nested.Speed
	}
	if req.Speed > 0 {
		voice.Speed = req.Speed
	}
	if nested.Vol != nil {
		voice.Vol = *nested.Vol
	}
	if req.Vol != nil {
		voice.Vol = *req.Vol
	}
	if nested.Pitch != nil {
		voice.Pitch = *nested.Pitch
	}
	if req.Pitch != nil {
		voice.Pitch = *req.Pitch
	}
	voice.Emotion = strings.ToLower(strings.TrimSpace(nested.Emotion))
	if emotion := strings.ToLower(strings.TrimSpace(req.Emotion)); emotion != "" {
		voice.Emotion = emotion
	}
	if voice.Emotion != "" && !customSpeechEmotions[voice.Emotion] {
		return voice, "emotion must be one of happy, sad, angry, fearful, disgusted, surprised, calm, fluent, whisper"
	}
	if voice.Speed < 0.5 || voice.Speed > 2 {
		return voice, "speed must be between 0.5 and 2"
	}
	if voice.Vol <= 0 || voice.Vol > 10 {
		return voice, "vol must be greater than 0 and at most 10"
	}
	if voice.Pitch < -12 || voice.Pitch > 12 {
		return voice, "pitch must be between -12 and 12"
	}
	return voice, ""
}

func (s *Server) customMinimaxKey() string {
	if s == nil || s.handlers == nil || s.handlers.AuthManager == nil {
		return ""
	}
	for _, a := range s.handlers.AuthManager.List() {
		if a == nil || a.Disabled || a.Status == coreauth.StatusDisabled || a.Attributes == nil {
			continue
		}
		base := strings.ToLower(a.Attributes["base_url"])
		if strings.Contains(base, "minimax.io") || strings.EqualFold(a.Attributes["compat_name"], "minimax") {
			if key := strings.TrimSpace(a.Attributes["api_key"]); key != "" {
				return key
			}
		}
	}
	return ""
}

func customSpeechUpstreamModel(model string) bool {
	base := strings.ToLower(strings.TrimSpace(model))
	for _, prefix := range []string{"xai/", "x-ai/", "grok/"} {
		if strings.HasPrefix(base, prefix) {
			base = strings.TrimSpace(base[len(prefix):])
			break
		}
	}
	return base == "grok-tts" || base == "grok-voice-tts-1.0"
}

func (s *Server) customSpeechDispatch(upstream gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		raw, err := io.ReadAll(c.Request.Body)
		_ = c.Request.Body.Close()
		c.Request.Body = io.NopCloser(bytes.NewReader(raw))
		if err == nil {
			var peek struct {
				Model string `json:"model"`
			}
			if json.Unmarshal(raw, &peek) == nil && customSpeechUpstreamModel(peek.Model) {
				upstream(c)
				return
			}
			if customOpenAISpeechModel(peek.Model) {
				s.customOpenAISpeech(c, raw)
				return
			}
			if customLocalSpeechModel(peek.Model) {
				s.customLocalAudioRelay(c, "/audio/speech", raw)
				return
			}
		}
		s.customSpeech(c)
	}
}

func (s *Server) customSpeech(c *gin.Context) {
	var req customSpeechRequest
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Input) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "input is required"}})
		return
	}
	text := strings.TrimSpace(req.Input)
	if r := []rune(text); len(r) > customSpeechMaxChars {
		text = string(r[:customSpeechMaxChars])
	}
	key := s.customMinimaxKey()
	if key == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"message": "no MiniMax credential configured"}})
		return
	}
	model := strings.TrimSpace(req.Model)
	if model == "" || strings.HasPrefix(model, "tts-") || strings.HasPrefix(model, "gpt-") {
		model = customSpeechDefaultModel
	}
	voice := strings.TrimSpace(req.Voice)
	if voice == "" {
		voice = customSpeechDefaultVoice
	}
	voiceSetting, invalid := customSpeechVoice(req, voice)
	if invalid != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": invalid}})
		return
	}
	format := strings.ToLower(strings.TrimSpace(req.ResponseFormat))
	if format != "wav" && format != "flac" && format != "pcm" {
		format = "mp3"
	}
	payload := map[string]any{
		"model":         model,
		"text":          text,
		"stream":        false,
		"output_format": "hex",
		"voice_setting": voiceSetting,
		"audio_setting": map[string]any{"sample_rate": 32000, "bitrate": 128000, "format": format, "channel": 1},
	}
	if lb := strings.TrimSpace(req.LanguageBoost); lb != "" {
		payload["language_boost"] = lb
	} else {
		payload["language_boost"] = "auto"
	}
	body, _ := json.Marshal(payload)
	log.Infof("minimax speech: model=%s language_boost=%v voice_setting=%+v", model, payload["language_boost"], voiceSetting)

	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()
	up, _ := http.NewRequestWithContext(ctx, http.MethodPost, customSpeechURL, bytes.NewReader(body))
	up.Header.Set("Authorization", "Bearer "+key)
	up.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(up)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "speech upstream request failed"}})
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	var out struct {
		Data struct {
			Audio string `json:"audio"`
		} `json:"data"`
		BaseResp struct {
			StatusCode int    `json:"status_code"`
			StatusMsg  string `json:"status_msg"`
		} `json:"base_resp"`
	}
	if json.Unmarshal(raw, &out) != nil || out.BaseResp.StatusCode != 0 || out.Data.Audio == "" {
		msg := out.BaseResp.StatusMsg
		if msg == "" {
			msg = fmt.Sprintf("upstream status %d", resp.StatusCode)
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "speech failed: " + msg}})
		return
	}
	audio, err := hex.DecodeString(out.Data.Audio)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "invalid audio payload"}})
		return
	}
	contentType := map[string]string{"mp3": "audio/mpeg", "wav": "audio/wav", "flac": "audio/flac", "pcm": "audio/pcm"}[format]
	c.Data(http.StatusOK, contentType, audio)
}

// customOpenAISpeechPayload is the body sent to OpenAI's /v1/audio/speech.
type customOpenAISpeechPayload struct {
	Model          string  `json:"model"`
	Input          string  `json:"input"`
	Voice          string  `json:"voice"`
	Instructions   string  `json:"instructions,omitempty"`
	Speed          float64 `json:"speed,omitempty"`
	ResponseFormat string  `json:"response_format,omitempty"`
}

func customOpenAISpeechModel(model string) bool {
	base := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(base, "gpt-4o-mini-tts")
}

// customOpenAIKey returns the platform key of the Codex API-key credential
// whose base URL is api.openai.com (the openai-live group).
func (s *Server) customOpenAIKey() string {
	if s == nil || s.handlers == nil || s.handlers.AuthManager == nil {
		return ""
	}
	for _, a := range s.handlers.AuthManager.List() {
		if a == nil || a.Disabled || a.Status == coreauth.StatusDisabled || a.Attributes == nil {
			continue
		}
		if !strings.EqualFold(a.Provider, "codex") {
			continue
		}
		base := strings.ToLower(a.Attributes["base_url"])
		if !strings.Contains(base, "api.openai.com") {
			continue
		}
		if key := strings.TrimSpace(a.Attributes["api_key"]); key != "" {
			return key
		}
	}
	return ""
}

// customOpenAISpeech relays one OpenAI text-to-speech request.
func (s *Server) customOpenAISpeech(c *gin.Context, raw []byte) {
	var req customSpeechRequest
	if err := json.Unmarshal(raw, &req); err != nil || strings.TrimSpace(req.Input) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "input is required"}})
		return
	}
	key := s.customOpenAIKey()
	if key == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"message": "no OpenAI API key credential configured"}})
		return
	}
	voice := strings.TrimSpace(req.Voice)
	if voice == "" {
		voice = "marin"
	}
	payload := customOpenAISpeechPayload{
		Model:          strings.TrimSpace(req.Model),
		Input:          strings.TrimSpace(req.Input),
		Voice:          voice,
		Instructions:   strings.TrimSpace(req.Instructions),
		Speed:          req.Speed,
		ResponseFormat: strings.ToLower(strings.TrimSpace(req.ResponseFormat)),
	}
	body, _ := json.Marshal(payload)
	log.Infof("openai speech: model=%s voice=%s instructions=%d chars", payload.Model, voice, len(payload.Instructions))

	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()
	bodyReader := bytes.NewReader(body)
	up, _ := http.NewRequestWithContext(ctx, http.MethodPost, customOpenAISpeechURL, bodyReader)
	up.Header.Set("Authorization", "Bearer "+key)
	up.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(up)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "speech upstream request failed"}})
		return
	}
	defer resp.Body.Close()
	limited := io.LimitReader(resp.Body, 64<<20)
	audio, err := io.ReadAll(limited)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "speech upstream read failed"}})
		return
	}
	contentType := resp.Header.Get("Content-Type")
	c.Data(resp.StatusCode, contentType, audio)
}
