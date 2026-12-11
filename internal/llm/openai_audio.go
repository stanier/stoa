package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The audio endpoints are called with plain HTTP rather than the OpenAI SDK:
// OpenAI-compatible servers differ in small ways (llama.cpp answers a
// streaming transcription with plain JSON, speech formats vary, voice
// listings are non-standard), and raw calls let the gateway pass those
// differences through instead of failing inside the SDK.

var (
	_ Transcriber = (*OpenAIClient)(nil)
	_ Synthesizer = (*OpenAIClient)(nil)
	_ VoiceLister = (*OpenAIClient)(nil)
)

// maxAudioErrorBody bounds how much of an upstream error body is kept.
const maxAudioErrorBody = 4 << 10

func (c *OpenAIClient) audioBaseURL() string {
	base := strings.TrimRight(c.pc.APIURL, "/")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	return base
}

func (c *OpenAIClient) doAudio(ctx context.Context, method, path, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.audioBaseURL()+path, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	key := c.pc.APIKey
	if ov := OverridesFromContext(ctx); ov != nil && ov.APIKey != nil && *ov.APIKey != "" {
		key = *ov.APIKey // per-user stoa-infgw_* key when routing through the gateway
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	hc := c.httpClient
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxAudioErrorBody))
		// The status code appears in the message so IsRetryable sees it.
		return nil, &AudioHTTPError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(b))}
	}
	return resp, nil
}

// AudioHTTPError is a non-2xx answer from an upstream audio endpoint.
type AudioHTTPError struct {
	StatusCode int
	Body       string
}

func (e *AudioHTTPError) Error() string {
	msg := e.Body
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(e.Body), &parsed) == nil && parsed.Error.Message != "" {
		msg = parsed.Error.Message
	}
	if msg == "" {
		return fmt.Sprintf("upstream status %d", e.StatusCode)
	}
	return fmt.Sprintf("upstream status %d: %s", e.StatusCode, msg)
}

// transcriptionForm builds the multipart body for /audio/transcriptions.
func transcriptionForm(req TranscribeRequest, stream bool) (*bytes.Buffer, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	name := strings.Map(func(r rune) rune {
		if r == '"' || r == '\\' || r < 0x20 {
			return '_'
		}
		return r
	}, req.Audio.Filename)
	if name == "" {
		name = "audio"
	}
	h := make(map[string][]string)
	h["Content-Disposition"] = []string{fmt.Sprintf(`form-data; name="file"; filename="%s"`, name)}
	ct := req.Audio.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	h["Content-Type"] = []string{ct}
	fw, err := mw.CreatePart(h)
	if err != nil {
		return nil, "", err
	}
	if _, err := fw.Write(req.Audio.Data); err != nil {
		return nil, "", err
	}
	field := func(k, v string) {
		if v != "" {
			_ = mw.WriteField(k, v)
		}
	}
	field("model", req.Model)
	field("prompt", req.Prompt)
	field("language", req.Language)
	rf := req.ResponseFormat
	if rf == "" {
		rf = "json"
	}
	field("response_format", rf)
	if req.Temperature != nil {
		field("temperature", strconv.FormatFloat(*req.Temperature, 'f', -1, 64))
	}
	for _, g := range req.TimestampGranularities {
		field("timestamp_granularities[]", g)
	}
	if stream {
		field("stream", "true")
	}
	for k, v := range req.Extra {
		field(k, v)
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return &buf, mw.FormDataContentType(), nil
}

// Transcribe calls POST /audio/transcriptions and returns the parsed result.
func (c *OpenAIClient) Transcribe(ctx context.Context, req TranscribeRequest) (*Transcript, error) {
	body, ct, err := transcriptionForm(req, false)
	if err != nil {
		return nil, err
	}
	resp, err := c.doAudio(ctx, http.MethodPost, "/audio/transcriptions", ct, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return decodeTranscript(resp)
}

func decodeTranscript(resp *http.Response) (*Transcript, error) {
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	var t Transcript
	if strings.HasPrefix(strings.TrimSpace(resp.Header.Get("Content-Type")), "text/plain") {
		t.Text = strings.TrimSpace(string(b))
		return &t, nil
	}
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("decode transcription: %w", err)
	}
	return &t, nil
}

// TranscribeStream calls POST /audio/transcriptions with stream=true. An
// upstream that ignores stream and answers with JSON yields one delta + Done.
func (c *OpenAIClient) TranscribeStream(ctx context.Context, req TranscribeRequest) (<-chan TranscriptChunk, error) {
	body, ct, err := transcriptionForm(req, true)
	if err != nil {
		return nil, err
	}
	resp, err := c.doAudio(ctx, http.MethodPost, "/audio/transcriptions", ct, body)
	if err != nil {
		return nil, err
	}
	out := make(chan TranscriptChunk, 16)
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		go func() {
			defer close(out)
			defer resp.Body.Close()
			t, err := decodeTranscript(resp)
			if err != nil {
				out <- TranscriptChunk{Err: err}
				return
			}
			if t.Text != "" {
				out <- TranscriptChunk{Delta: t.Text}
			}
			out <- TranscriptChunk{Done: true, Transcript: t}
		}()
		return out, nil
	}
	go func() {
		defer close(out)
		defer resp.Body.Close()
		var sb strings.Builder
		err := readSSE(resp.Body, func(data []byte) bool {
			var ev struct {
				Type  string      `json:"type"`
				Delta string      `json:"delta"`
				Text  string      `json:"text"`
				Usage *AudioUsage `json:"usage"`
			}
			if json.Unmarshal(data, &ev) != nil {
				return true
			}
			switch ev.Type {
			case "transcript.text.delta":
				sb.WriteString(ev.Delta)
				select {
				case out <- TranscriptChunk{Delta: ev.Delta}:
				case <-ctx.Done():
					return false
				}
			case "transcript.text.done":
				text := ev.Text
				if text == "" {
					text = sb.String()
				}
				out <- TranscriptChunk{Done: true, Transcript: &Transcript{Text: text, Usage: ev.Usage}}
				return false
			}
			return true
		})
		if err != nil {
			out <- TranscriptChunk{Err: err}
		}
	}()
	return out, nil
}

// readSSE calls fn with the data of each SSE event until fn returns false,
// the stream ends or "[DONE]" arrives.
func readSSE(r io.Reader, fn func(data []byte) bool) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	var data []byte
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			if len(data) > 0 {
				if bytes.Equal(data, []byte("[DONE]")) {
					return nil
				}
				if !fn(data) {
					return nil
				}
				data = data[:0]
			}
			continue
		}
		if v, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(v, []byte(" "))...)
		}
	}
	if len(data) > 0 && !bytes.Equal(data, []byte("[DONE]")) {
		fn(data)
	}
	return sc.Err()
}

// Speak calls POST /audio/speech. The caller owns the returned body.
func (c *OpenAIClient) Speak(ctx context.Context, req SpeechRequest) (*SpeechResponse, error) {
	payload := map[string]any{
		"model": req.Model,
		"input": req.Input,
	}
	if req.Voice != "" {
		payload["voice"] = req.Voice
	}
	if req.Instructions != "" {
		payload["instructions"] = req.Instructions
	}
	if req.ResponseFormat != "" {
		payload["response_format"] = req.ResponseFormat
	}
	if req.Speed != nil {
		payload["speed"] = *req.Speed
	}
	if req.StreamFormat != "" {
		payload["stream_format"] = req.StreamFormat
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	resp, err := c.doAudio(ctx, http.MethodPost, "/audio/speech", "application/json", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	ct := resp.Header.Get("Content-Type")
	return &SpeechResponse{
		ContentType: ct,
		Body:        resp.Body,
		SSE:         strings.HasPrefix(ct, "text/event-stream"),
	}, nil
}

// Voices calls GET /audio/voices, the de facto listing served by
// Kokoro-FastAPI, vLLM-Omni and others. It accepts {"voices": [...]} with
// string or object entries, or a bare array.
func (c *OpenAIClient) Voices(ctx context.Context, model string) ([]Voice, error) {
	path := "/audio/voices"
	if model != "" {
		path += "?model=" + url.QueryEscape(model)
	}
	resp, err := c.doAudio(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	return ParseVoiceList(b)
}

// ParseVoiceList decodes the voice listings servers use in practice.
func ParseVoiceList(b []byte) ([]Voice, error) {
	var wrapped struct {
		Voices []json.RawMessage `json:"voices"`
		Data   []json.RawMessage `json:"data"`
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(b, &wrapped); err == nil && (wrapped.Voices != nil || wrapped.Data != nil) {
		entries = wrapped.Voices
		if entries == nil {
			entries = wrapped.Data
		}
	} else if err := json.Unmarshal(b, &entries); err != nil {
		return nil, fmt.Errorf("decode voices: unrecognised shape")
	}
	voices := make([]Voice, 0, len(entries))
	for _, e := range entries {
		var s string
		if json.Unmarshal(e, &s) == nil {
			if s != "" {
				voices = append(voices, Voice{ID: s, Name: s})
			}
			continue
		}
		var obj struct {
			ID      string `json:"id"`
			VoiceID string `json:"voice_id"`
			Name    string `json:"name"`
			Model   string `json:"model"`
		}
		if json.Unmarshal(e, &obj) != nil {
			continue
		}
		id := obj.ID
		if id == "" {
			id = obj.VoiceID
		}
		if id == "" {
			id = obj.Name
		}
		if id == "" {
			continue
		}
		name := obj.Name
		if name == "" {
			name = id
		}
		voices = append(voices, Voice{ID: id, Name: name, Model: obj.Model})
	}
	return voices, nil
}
