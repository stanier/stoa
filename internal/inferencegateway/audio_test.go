package inferencegateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// fakeAudioUpstream is an OpenAI-compatible server that records what the
// gateway sent it. Its behaviour is set per test.
type fakeAudioUpstream struct {
	mu        sync.Mutex
	forms     []map[string]string // transcription form fields
	files     [][]byte
	speech    []map[string]any
	chat      []map[string]any
	status    int    // non-zero: answer every request with this status
	streamSSE bool   // answer stream=true transcriptions with SSE
	speechCT  string // Content-Type of speech replies
	speechOut []byte
	voicesRaw string // body for GET /v1/audio/voices; "" = 404
	modelsRaw string // body for GET /v1/models
}

func (f *fakeAudioUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status != 0 {
		http.Error(w, `{"error":{"message":"busy"}}`, f.status)
		return
	}
	switch r.URL.Path {
	case "/v1/audio/transcriptions":
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		form := map[string]string{}
		for k, v := range r.MultipartForm.Value {
			form[k] = v[0]
		}
		file, _, _ := r.FormFile("file")
		data, _ := io.ReadAll(file)
		f.forms = append(f.forms, form)
		f.files = append(f.files, data)
		if form["stream"] == "true" && f.streamSSE {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"transcript.text.delta\",\"delta\":\"hello \"}\n\n")
			_, _ = io.WriteString(w, "data: {\"type\":\"transcript.text.delta\",\"delta\":\"world\"}\n\n")
			_, _ = io.WriteString(w, "data: {\"type\":\"transcript.text.done\",\"text\":\"hello world\",\"usage\":{\"type\":\"tokens\",\"input_tokens\":7}}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if form["response_format"] == "verbose_json" {
			_, _ = io.WriteString(w, `{"text":"hello world","language":"english","duration":2.5,"segments":[{"id":0,"start":0,"end":1.2,"text":" hello"},{"id":1,"start":1.2,"end":2.5,"text":" world"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"text":"hello world"}`)
	case "/v1/audio/speech":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.speech = append(f.speech, body)
		ct := f.speechCT
		if ct == "" {
			ct = "audio/wav"
		}
		w.Header().Set("Content-Type", ct)
		_, _ = w.Write(f.speechOut)
	case "/v1/audio/voices":
		if f.voicesRaw == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, f.voicesRaw)
	case "/v1/models":
		body := f.modelsRaw
		if body == "" {
			body = `{"object":"list","data":[]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	case "/v1/chat/completions":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.chat = append(f.chat, body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"heard it"},"finish_reason":null}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	default:
		http.NotFound(w, r)
	}
}

func newFakeAudio(t *testing.T) (*fakeAudioUpstream, string) {
	t.Helper()
	f := &fakeAudioUpstream{}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	return f, ts.URL + "/v1"
}

func newAudioServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return s
}

// testWAV returns a 16-bit mono WAV of n samples at rate.
func testWAV(rate, n int) []byte {
	hdr := wavHeader(wavInfo{SampleRate: rate, Channels: 1, BitsPerSample: 16}, uint32(n*2), false)
	return append(hdr, make([]byte, n*2)...)
}

func multipartBody(t *testing.T, fields map[string]string, file []byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if file != nil {
		fw, _ := mw.CreateFormFile("file", "clip.wav")
		_, _ = fw.Write(file)
	}
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	mw.Close()
	return &buf, mw.FormDataContentType()
}

func doTranscribe(t *testing.T, s *Server, fields map[string]string, file []byte) *httptest.ResponseRecorder {
	t.Helper()
	body, ct := multipartBody(t, fields, file)
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func doJSON(t *testing.T, s *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestTranscriptions_Formats(t *testing.T) {
	f, url := newFakeAudio(t)
	s := newAudioServer(t, Config{Upstreams: []UpstreamConfig{{Name: "local", Dialect: "openai", APIURL: url}}})
	wav := testWAV(16000, 32000) // 2 s

	rec := doTranscribe(t, s, map[string]string{"model": "whisper", "language": "en"}, wav)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"text":"hello world"}` {
		t.Fatalf("json: %d %s", rec.Code, rec.Body)
	}
	if f.forms[0]["model"] != "whisper" || f.forms[0]["language"] != "en" || f.forms[0]["response_format"] != "json" {
		t.Errorf("forwarded form = %v", f.forms[0])
	}
	if !bytes.Equal(f.files[0], wav) {
		t.Error("audio bytes not forwarded unchanged")
	}
	// Input seconds come from the WAV when the upstream reports no duration.
	if got := counterValue(s.metrics.audioSeconds.WithLabelValues("whisper", "in")); got != 2 {
		t.Errorf("audio_seconds_total in = %v, want 2", got)
	}

	rec = doTranscribe(t, s, map[string]string{"model": "whisper", "response_format": "text"}, wav)
	if rec.Body.String() != "hello world" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("text: %q %q", rec.Body, rec.Header().Get("Content-Type"))
	}

	rec = doTranscribe(t, s, map[string]string{"model": "whisper", "response_format": "srt"}, wav)
	if f.forms[2]["response_format"] != "verbose_json" {
		t.Errorf("srt should ask upstream for verbose_json, got %q", f.forms[2]["response_format"])
	}
	wantSRT := "1\n00:00:00,000 --> 00:00:01,200\nhello\n\n2\n00:00:01,200 --> 00:00:02,500\nworld\n\n"
	if rec.Body.String() != wantSRT {
		t.Errorf("srt = %q", rec.Body)
	}

	rec = doTranscribe(t, s, map[string]string{"model": "whisper", "response_format": "vtt"}, wav)
	if !strings.HasPrefix(rec.Body.String(), "WEBVTT\n\n00:00:00.000 --> 00:00:01.200\nhello") {
		t.Errorf("vtt = %q", rec.Body)
	}

	rec = doTranscribe(t, s, map[string]string{"model": "whisper", "response_format": "verbose_json"}, wav)
	var vj map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &vj)
	if vj["duration"] != 2.5 || vj["language"] != "english" || len(vj["segments"].([]any)) != 2 {
		t.Errorf("verbose_json = %s", rec.Body)
	}
}

func TestTranscriptions_Validation(t *testing.T) {
	_, url := newFakeAudio(t)
	s := newAudioServer(t, Config{Upstreams: []UpstreamConfig{{Name: "local", Dialect: "openai", APIURL: url}}})
	cases := []struct {
		name   string
		fields map[string]string
		file   []byte
	}{
		{"no model", map[string]string{}, []byte("x")},
		{"no file", map[string]string{"model": "m"}, nil},
		{"bad format", map[string]string{"model": "m", "response_format": "xml"}, []byte("x")},
		{"stream with srt", map[string]string{"model": "m", "response_format": "srt", "stream": "true"}, []byte("x")},
	}
	for _, c := range cases {
		if rec := doTranscribe(t, s, c.fields, c.file); rec.Code != 400 {
			t.Errorf("%s: status %d, want 400", c.name, rec.Code)
		}
	}
}

func sseEvents(t *testing.T, body string) []map[string]any {
	t.Helper()
	var evs []map[string]any
	for _, line := range strings.Split(body, "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			var ev map[string]any
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				t.Fatalf("bad SSE data %q", data)
			}
			evs = append(evs, ev)
		}
	}
	return evs
}

func TestTranscriptions_StreamFromNonStreamingUpstream(t *testing.T) {
	f, url := newFakeAudio(t)
	s := newAudioServer(t, Config{Upstreams: []UpstreamConfig{{Name: "llama", Dialect: "openai", APIURL: url}}})
	rec := doTranscribe(t, s, map[string]string{"model": "m", "stream": "true"}, []byte("audio"))
	if f.forms[0]["stream"] != "" {
		t.Error("stream should not be sent to an upstream without transcription_stream")
	}
	evs := sseEvents(t, rec.Body.String())
	if len(evs) != 2 || evs[0]["type"] != "transcript.text.delta" || evs[0]["delta"] != "hello world" ||
		evs[1]["type"] != "transcript.text.done" || evs[1]["text"] != "hello world" {
		t.Fatalf("events = %v", evs)
	}
}

func TestTranscriptions_StreamPassthrough(t *testing.T) {
	f, url := newFakeAudio(t)
	f.streamSSE = true
	s := newAudioServer(t, Config{Upstreams: []UpstreamConfig{{Name: "oai", Dialect: "openai", APIURL: url, Audio: AudioConfig{TranscriptionStream: true}}}})
	rec := doTranscribe(t, s, map[string]string{"model": "m", "stream": "true"}, []byte("audio"))
	evs := sseEvents(t, rec.Body.String())
	if len(evs) != 3 || evs[0]["delta"] != "hello " || evs[1]["delta"] != "world" || evs[2]["text"] != "hello world" {
		t.Fatalf("events = %v", evs)
	}
	if evs[2]["usage"] == nil {
		t.Error("usage from the upstream done event should be passed on")
	}
}

func TestTranscriptions_ResponseTransformAndPreAudioHooks(t *testing.T) {
	_, url := newFakeAudio(t)
	s := newAudioServer(t, Config{Upstreams: []UpstreamConfig{{Name: "local", Dialect: "openai", APIURL: url}}})
	var sawTask string
	s.WithHooks(Hooks{
		ResponseTransform: []ResponseTransformHook{func(_ context.Context, resp *HookResponse) error {
			sawTask = resp.Task
			resp.Content = strings.ReplaceAll(resp.Content, "world", "[REDACTED]")
			return nil
		}},
	})
	rec := doTranscribe(t, s, map[string]string{"model": "m", "stream": "true"}, []byte("audio"))
	evs := sseEvents(t, rec.Body.String())
	if sawTask != "transcription" || evs[len(evs)-1]["text"] != "hello [REDACTED]" {
		t.Fatalf("task=%q events=%v", sawTask, evs)
	}

	s.WithHooks(Hooks{PreAudio: []PreAudioHook{func(ctx context.Context, req *AudioHookRequest) (context.Context, error) {
		if req.Upstream != "local" || len(req.Parts) != 1 || req.Parts[0].Format != "wav" {
			t.Errorf("audio hook request = %+v", req)
		}
		return ctx, errors.New("audio not allowed")
	}}})
	if rec := doTranscribe(t, s, map[string]string{"model": "m"}, []byte("audio")); rec.Code != 400 {
		t.Errorf("blocked audio: status %d", rec.Code)
	}
}

func TestTranscriptions_TaskRouteAndFallback(t *testing.T) {
	busy, busyURL := newFakeAudio(t)
	busy.status = 503
	good, goodURL := newFakeAudio(t)
	chatOnly, chatURL := newFakeAudio(t)
	s := newAudioServer(t, Config{
		Upstreams: []UpstreamConfig{
			{Name: "chat", Dialect: "openai", APIURL: chatURL},
			{Name: "busy", Dialect: "openai", APIURL: busyURL},
			{Name: "good", Dialect: "openai", APIURL: goodURL},
			{Name: "claude", Dialect: "anthropic", APIURL: "http://127.0.0.1:1"},
		},
		Routes:  []RouteConfig{{Model: "omni-*", Upstream: "chat", TaskUpstreams: map[string]string{"transcription": "busy"}}},
		Gateway: GatewayConfig{FallbackChain: []string{"claude", "good"}},
	})
	rec := doTranscribe(t, s, map[string]string{"model": "omni-2b"}, []byte("audio"))
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if len(chatOnly.forms) != 0 || len(good.forms) != 1 {
		t.Errorf("chat upstream got %d, good got %d calls", len(chatOnly.forms), len(good.forms))
	}
}

func TestSpeech_FormatsAndConversion(t *testing.T) {
	f, url := newFakeAudio(t)
	wav := testWAV(24000, 24000) // 1 s
	f.speechOut = wav
	s := newAudioServer(t, Config{Upstreams: []UpstreamConfig{{
		Name: "llama", Dialect: "openai", APIURL: url,
		Audio: AudioConfig{SpeechFormats: []string{"wav"}, VoiceAliases: map[string]string{"alloy": "female"}, DefaultVoice: "male"},
	}}})

	// Default format falls back to the upstream's first format.
	rec := doJSON(t, s, http.MethodPost, "/v1/audio/speech", map[string]any{"model": "tts", "input": "hi there"})
	if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), wav) || rec.Header().Get("Content-Type") != "audio/wav" {
		t.Fatalf("default: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if f.speech[0]["response_format"] != "wav" || f.speech[0]["voice"] != "male" {
		t.Errorf("upstream request = %v", f.speech[0])
	}
	if got := counterValue(s.metrics.audioSeconds.WithLabelValues("tts", "out")); got != 1 {
		t.Errorf("audio_seconds_total out = %v, want 1", got)
	}
	if got := counterValue(s.metrics.speechCharacters.WithLabelValues("tts")); got != 8 {
		t.Errorf("speech_characters_total = %v, want 8", got)
	}

	// pcm is made by stripping the WAV header; aliases map voices.
	rec = doJSON(t, s, http.MethodPost, "/v1/audio/speech", map[string]any{"model": "tts", "input": "hi", "voice": map[string]string{"id": "alloy"}, "response_format": "pcm"})
	if rec.Code != 200 || len(rec.Body.Bytes()) != 48000 || rec.Header().Get("x-audio-sample-rate") != "24000" {
		t.Fatalf("pcm: %d len=%d rate=%q", rec.Code, rec.Body.Len(), rec.Header().Get("x-audio-sample-rate"))
	}
	if f.speech[1]["response_format"] != "wav" || f.speech[1]["voice"] != "female" {
		t.Errorf("upstream request = %v", f.speech[1])
	}

	// mp3 cannot be made from wav here.
	rec = doJSON(t, s, http.MethodPost, "/v1/audio/speech", map[string]any{"model": "tts", "input": "hi", "response_format": "mp3"})
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "not available") {
		t.Errorf("mp3: %d %s", rec.Code, rec.Body)
	}
}

func TestSpeech_PCMToWAVAndSSEWrap(t *testing.T) {
	f, url := newFakeAudio(t)
	f.speechCT = "application/octet-stream"
	f.speechOut = make([]byte, 40000)
	s := newAudioServer(t, Config{Upstreams: []UpstreamConfig{{
		Name: "llama", Dialect: "openai", APIURL: url,
		Audio: AudioConfig{SpeechFormats: []string{"pcm"}, NativeSampleRate: 16000},
	}}})

	rec := doJSON(t, s, http.MethodPost, "/v1/audio/speech", map[string]any{"model": "tts", "input": "hi", "response_format": "wav"})
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "audio/wav" {
		t.Fatalf("wav: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	info, _, err := readWAVHeader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil || info.SampleRate != 16000 || rec.Body.Len() != 44+40000 {
		t.Fatalf("wav header: %+v %v len=%d", info, err, rec.Body.Len())
	}
	if f.speech[0]["response_format"] != "pcm" {
		t.Errorf("asked upstream for %v", f.speech[0]["response_format"])
	}
	if got := counterValue(s.metrics.audioSeconds.WithLabelValues("tts", "out")); got != 1.25 {
		t.Errorf("audio seconds = %v, want 1.25", got)
	}

	rec = doJSON(t, s, http.MethodPost, "/v1/audio/speech", map[string]any{"model": "tts", "input": "hi", "response_format": "pcm", "stream_format": "sse"})
	if _, ok := f.speech[1]["stream_format"]; ok {
		t.Error("stream_format must not be sent to an upstream without speech_sse")
	}
	evs := sseEvents(t, rec.Body.String())
	var audio []byte
	for _, ev := range evs[:len(evs)-1] {
		if ev["type"] != "speech.audio.delta" {
			t.Fatalf("event %v", ev)
		}
		b, _ := base64.StdEncoding.DecodeString(ev["audio"].(string))
		audio = append(audio, b...)
	}
	if evs[len(evs)-1]["type"] != "speech.audio.done" || len(audio) != 40000 {
		t.Fatalf("done=%v audio=%d", evs[len(evs)-1], len(audio))
	}
}

func TestSpeech_PreRequestHookAndValidation(t *testing.T) {
	f, url := newFakeAudio(t)
	f.speechOut = []byte("mp3data")
	f.speechCT = "audio/mpeg"
	s := newAudioServer(t, Config{Upstreams: []UpstreamConfig{{Name: "oai", Dialect: "openai", APIURL: url}}})
	s.WithHooks(Hooks{PreRequest: []PreRequestHook{func(ctx context.Context, req *HookRequest) (context.Context, error) {
		if req.Task != "speech" {
			t.Errorf("task = %q", req.Task)
		}
		req.Messages[0].Content = strings.ReplaceAll(req.Messages[0].Content, "Alice", "<PERSON>")
		return ctx, nil
	}}})
	rec := doJSON(t, s, http.MethodPost, "/v1/audio/speech", map[string]any{"model": "tts-1", "input": "Call Alice", "voice": "alloy"})
	if rec.Code != 200 || rec.Body.String() != "mp3data" || rec.Header().Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("%d %q %q", rec.Code, rec.Body, rec.Header().Get("Content-Type"))
	}
	if f.speech[0]["input"] != "Call <PERSON>" || f.speech[0]["response_format"] != "mp3" || f.speech[0]["voice"] != "alloy" {
		t.Errorf("upstream request = %v", f.speech[0])
	}

	for name, body := range map[string]map[string]any{
		"no input":      {"model": "m", "input": " "},
		"no model":      {"input": "x"},
		"bad format":    {"model": "m", "input": "x", "response_format": "ogg"},
		"bad stream":    {"model": "m", "input": "x", "stream_format": "ws"},
		"too long":      {"model": "m", "input": strings.Repeat("a", 4097)},
		"bad voice obj": {"model": "m", "input": "x", "voice": map[string]string{"name": "x"}},
	} {
		if rec := doJSON(t, s, http.MethodPost, "/v1/audio/speech", body); rec.Code != 400 {
			t.Errorf("%s: status %d", name, rec.Code)
		}
	}
}

func TestVoices(t *testing.T) {
	_, staticURL := newFakeAudio(t)
	listed, listedURL := newFakeAudio(t)
	listed.voicesRaw = `{"voices":["af_bella",{"id":"am_adam","name":"Adam"}]}`
	s := newAudioServer(t, Config{
		Upstreams: []UpstreamConfig{
			{Name: "llama", Dialect: "openai", APIURL: staticURL, Audio: AudioConfig{Voices: []string{"default"}, VoiceAliases: map[string]string{"alloy": "default"}}},
			{Name: "kokoro", Dialect: "openai", APIURL: listedURL},
			{Name: "claude", Dialect: "anthropic", APIURL: "http://127.0.0.1:1"},
		},
		Routes: []RouteConfig{{Model: "kokoro", Upstream: "kokoro"}, {Model: "lfm*", Upstream: "llama"}},
	})
	rec := doJSON(t, s, http.MethodGet, "/v1/audio/voices?model=lfm3-audio", nil)
	var got struct{ Voices []map[string]string }
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != 200 || len(got.Voices) != 2 || got.Voices[0]["id"] != "default" || got.Voices[1]["id"] != "alloy" || got.Voices[0]["model"] != "lfm3-audio" {
		t.Fatalf("static: %d %s", rec.Code, rec.Body)
	}
	rec = doJSON(t, s, http.MethodGet, "/v1/audio/voices?model=kokoro", nil)
	got.Voices = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if len(got.Voices) != 2 || got.Voices[1]["name"] != "Adam" {
		t.Fatalf("listed: %s", rec.Body)
	}
	// Without a model: every speech upstream, the anthropic one skipped.
	rec = doJSON(t, s, http.MethodGet, "/v1/audio/voices", nil)
	got.Voices = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != 200 || len(got.Voices) != 4 {
		t.Fatalf("all: %s", rec.Body)
	}
}

func TestChatCompletions_InputAudio(t *testing.T) {
	f, url := newFakeAudio(t)
	s := newAudioServer(t, Config{
		Upstreams: []UpstreamConfig{
			{Name: "llama", Dialect: "openai", APIURL: url},
			{Name: "claude", Dialect: "anthropic", APIURL: "http://127.0.0.1:1"},
		},
		Routes: []RouteConfig{{Model: "claude-*", Upstream: "claude"}},
	})
	msg := map[string]any{"role": "user", "content": []map[string]any{
		{"type": "text", "text": "transcribe"},
		{"type": "input_audio", "input_audio": map[string]string{"data": "UklGRg==", "format": "wav"}},
	}}
	rec := doJSON(t, s, http.MethodPost, "/v1/chat/completions", map[string]any{"model": "lfm3-omni", "messages": []any{msg}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "heard it") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	sent, _ := json.Marshal(f.chat[0]["messages"])
	if !strings.Contains(string(sent), `"input_audio":{"data":"UklGRg==","format":"wav"}`) {
		t.Errorf("upstream messages = %s", sent)
	}

	rec = doJSON(t, s, http.MethodPost, "/v1/chat/completions", map[string]any{"model": "claude-sonnet", "messages": []any{msg}})
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "input_audio") {
		t.Errorf("anthropic route: %d %s", rec.Code, rec.Body)
	}
}

func TestModels_CapabilityRecord(t *testing.T) {
	f, url := newFakeAudio(t)
	f.modelsRaw = `{"object":"list","data":[
		{"id":"LFM3-Audio-2B","object":"model","created":0,"owned_by":"llamacpp","architecture":{"input_modalities":["text","audio"],"output_modalities":["text","audio"]}},
		{"id":"qwen3-8b","object":"model","created":0,"owned_by":"llamacpp"},
		{"id":"LFM3-Omni-2B","object":"model","created":0,"owned_by":"llamacpp"}
	]}`
	s := newAudioServer(t, Config{
		Upstreams: []UpstreamConfig{{Name: "llama", Dialect: "openai", APIURL: url}},
		Routes:    []RouteConfig{{Model: "whisper-large", Upstream: "llama", InputModalities: []string{"audio"}, OutputModalities: []string{"text"}}},
	})
	rec := doJSON(t, s, http.MethodGet, "/v1/models", nil)
	var got struct {
		Data []struct {
			ID           string
			Architecture *struct {
				InputModalities  []string `json:"input_modalities"`
				OutputModalities []string `json:"output_modalities"`
			}
			Tasks []string
		}
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	byID := map[string][]string{}
	arch := map[string]bool{}
	for _, m := range got.Data {
		byID[m.ID] = m.Tasks
		arch[m.ID] = m.Architecture != nil
	}
	if strings.Join(byID["LFM3-Audio-2B"], ",") != "chat,realtime,speech,transcription" {
		t.Errorf("reported: %v", byID["LFM3-Audio-2B"])
	}
	if strings.Join(byID["whisper-large"], ",") != "transcription" {
		t.Errorf("route: %v", byID["whisper-large"])
	}
	if strings.Join(byID["LFM3-Omni-2B"], ",") != "chat,realtime,speech,transcription" {
		t.Errorf("name guess: %v", byID["LFM3-Omni-2B"])
	}
	if byID["qwen3-8b"] != nil || arch["qwen3-8b"] {
		t.Errorf("unknown model should declare nothing: %v", byID["qwen3-8b"])
	}
}

func TestWAVHelpers(t *testing.T) {
	wav := testWAV(8000, 4000)
	if got := wavSeconds(wav); got != 0.5 {
		t.Errorf("wavSeconds = %v", got)
	}
	// A streamed header (max size) still counts what is present.
	streamed := append(wavHeader(wavInfo{SampleRate: 8000, Channels: 1, BitsPerSample: 16}, 0, true), make([]byte, 8000)...)
	if got := wavSeconds(streamed); got != 0.5 {
		t.Errorf("streamed wavSeconds = %v", got)
	}
	// Extra chunks before data are skipped.
	var b bytes.Buffer
	b.Write(wav[:12])
	b.WriteString("LIST")
	_ = binary.Write(&b, binary.LittleEndian, uint32(3))
	b.Write([]byte{1, 2, 3, 0})
	b.Write(wav[12:])
	if got := wavSeconds(b.Bytes()); got != 0.5 {
		t.Errorf("wavSeconds with LIST = %v", got)
	}
	if wavSeconds([]byte("ID3 not a wav")) != 0 {
		t.Error("non-wav should give 0")
	}
	if got := subtitleTime(3723.4567, ","); got != "01:02:03,457" {
		t.Errorf("subtitleTime = %q", got)
	}
}

func counterValue(c prometheus.Counter) float64 {
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		return -1
	}
	return m.GetCounter().GetValue()
}
