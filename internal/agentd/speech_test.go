package agentd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stanier/stoa/internal/agentdb"
	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/config"
	"github.com/stanier/stoa/internal/llm"
)

// fakeSpeechUpstream is an OpenAI-compatible audio upstream that records
// the key each call used.
type fakeSpeechUpstream struct {
	mu       sync.Mutex
	keys     []string
	voice    string
	noVoices bool // answer 404 on the voice listing
	srv      *httptest.Server
}

func newFakeSpeechUpstream(t *testing.T) *fakeSpeechUpstream {
	t.Helper()
	f := &fakeSpeechUpstream{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.keys = append(f.keys, r.Header.Get("Authorization"))
		f.mu.Unlock()
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			if r.FormValue("model") != "whisper-test" || r.FormValue("response_format") != "verbose_json" {
				http.Error(w, "unexpected form", 400)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"text":" hello there ","language":"en","duration":3.5}`)
		case "/v1/audio/speech":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.voice, _ = body["voice"].(string)
			f.mu.Unlock()
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = io.WriteString(w, "ID3fake-audio")
		case "/v1/audio/voices":
			f.mu.Lock()
			none := f.noVoices
			f.mu.Unlock()
			if none {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"voices":[{"id":"af_heart","name":"Heart"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSpeechUpstream) lastKey() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.keys) == 0 {
		return ""
	}
	return f.keys[len(f.keys)-1]
}

func newSpeechServer(t *testing.T, up *fakeSpeechUpstream) *Server {
	t.Helper()
	s := newTestServer(t)
	s.cfg = &config.Config{
		LLM: config.LLMConfig{Providers: []config.LLMProviderConfig{
			{Name: "gateway", Type: "openai", APIURL: up.srv.URL + "/v1", APIKey: "service-key", Model: "chat"},
		}},
		Speech: config.SpeechConfig{
			Provider:           "gateway",
			TranscriptionModel: "whisper-test",
			SpeechModel:        "tts-test",
			DefaultVoice:       "af_bella",
			Voices:             []string{"af_bella", "am_adam"},
		},
	}
	s.providerRegistry = llm.NewProviderRegistry(s.cfg)
	return s
}

func TestTranscribeTurnAudio_KeepsTranscriptOnly(t *testing.T) {
	up := newFakeSpeechUpstream(t)
	s := newSpeechServer(t, up)
	sess := newSession("sp1", "default", "web", "u1", "stoa-infgw_user", nil)

	turn := userTurn{
		Content: "what did I say?",
		Audio: []agentproto.AudioAttachment{
			{Name: "note.mp3", MimeType: "audio/mpeg", Data: base64.StdEncoding.EncodeToString([]byte("ID3 bytes"))},
			{Name: "broken.wav", MimeType: "audio/wav", Data: "%%% not base64"},
		},
	}
	content, transcripts := s.transcribeTurnAudio(context.Background(), sess, turn)

	if !strings.Contains(content, "[Transcript of audio file note.mp3]\nhello there") {
		t.Errorf("content lacks transcript: %q", content)
	}
	if !strings.Contains(content, "broken.wav could not be transcribed") {
		t.Errorf("content lacks failure note: %q", content)
	}
	if !strings.HasSuffix(content, "what did I say?") {
		t.Errorf("typed text should come last: %q", content)
	}
	if len(transcripts) != 1 || transcripts[0].Transcript != "hello there" || transcripts[0].Seconds != 3.5 {
		t.Fatalf("transcripts = %+v", transcripts)
	}
	if got := up.lastKey(); got != "Bearer stoa-infgw_user" {
		t.Errorf("upstream key = %q, want the session user's key", got)
	}

	// Nothing of the audio survives into what is stored.
	msg := chat.NewUserMessage(content)
	msg.Transcripts = transcripts
	b, _ := json.Marshal(chat.PartsForStorage(msg))
	if strings.Contains(string(b), base64.StdEncoding.EncodeToString([]byte("ID3 bytes"))) {
		t.Errorf("stored parts contain audio bytes: %s", b)
	}
}

func TestTranscribeTurnAudio_NotConfigured(t *testing.T) {
	s := newTestServer(t)
	sess := newSession("sp2", "default", "web", "u1", "", nil)
	content, transcripts := s.transcribeTurnAudio(context.Background(), sess, userTurn{
		Audio: []agentproto.AudioAttachment{{Name: "a.mp3", Data: base64.StdEncoding.EncodeToString([]byte("x"))}},
	})
	if len(transcripts) != 0 || !strings.Contains(content, "transcription is not configured") {
		t.Fatalf("content=%q transcripts=%+v", content, transcripts)
	}
}

func TestUserTurn_AudioOnlyIsNotEmpty(t *testing.T) {
	turn := userTurnFromPayload(&agentproto.SendMessagePayload{
		Audio:      []agentproto.AudioAttachment{{Name: "a.mp3"}},
		ImageParts: []agentproto.ImagePart{{URL: "data:image/png;base64,AA==", AttachmentID: "ab.cd", Name: "p.png", MimeType: "image/png"}},
	})
	if turn.empty() {
		t.Fatal("audio-only turn reported empty")
	}
	if turn.Images[0].AttachmentID != "ab.cd" || turn.Images[0].Name != "p.png" {
		t.Errorf("image ref lost: %+v", turn.Images[0])
	}
	if !(userTurn{}).empty() {
		t.Error("zero turn should be empty")
	}
}

func TestSpeechEndpoints(t *testing.T) {
	up := newFakeSpeechUpstream(t)
	s := newSpeechServer(t, up)
	h := s.Router()

	t.Run("status", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/speech", nil))
		var st speechStatus
		_ = json.Unmarshal(rec.Body.Bytes(), &st)
		if rec.Code != 200 || !st.Transcription || !st.Speech || st.DefaultVoice != "af_bella" {
			t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
		}
	})

	t.Run("transcriptions", func(t *testing.T) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", "dictation.webm")
		_, _ = fw.Write([]byte("webm bytes"))
		_ = mw.WriteField("language", "en")
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/speech/transcriptions", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set(agentproto.LLMKeyHeader, "stoa-infgw_dictate")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, asUser(req, "u1"))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"text":"hello there"`) {
			t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
		}
		if got := up.lastKey(); got != "Bearer stoa-infgw_dictate" {
			t.Errorf("upstream key = %q", got)
		}
	})

	t.Run("audio", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/speech/audio", strings.NewReader(`{"input":"Read this aloud."}`))
		req.Header.Set(agentproto.LLMKeyHeader, "stoa-infgw_read")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, asUser(req, "u1"))
		if rec.Code != 200 || rec.Body.String() != "ID3fake-audio" || rec.Header().Get("Content-Type") != "audio/mpeg" {
			t.Fatalf("code=%d ct=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
		}
		up.mu.Lock()
		voice := up.voice
		up.mu.Unlock()
		if voice != "af_bella" {
			t.Errorf("voice = %q, want the default", voice)
		}
		if got := up.lastKey(); got != "Bearer stoa-infgw_read" {
			t.Errorf("upstream key = %q", got)
		}
	})

	t.Run("audio rejects empty and odd formats", func(t *testing.T) {
		for _, body := range []string{`{"input":"  "}`, `{"input":"hi","format":"exe"}`, `not json`} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/speech/audio", strings.NewReader(body)))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s: code=%d", body, rec.Code)
			}
		}
	})

	t.Run("service caller does not forward a key", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/speech/audio", strings.NewReader(`{"input":"hi"}`))
		req.Header.Set(agentproto.LLMKeyHeader, "stoa-infgw_someone")
		req = asService(req, "svc")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := up.lastKey(); got != "Bearer service-key" {
			t.Errorf("upstream key = %q, want the provider's own", got)
		}
	})

	t.Run("voices", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/speech/voices", nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"af_heart"`) {
			t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
		}
	})

	t.Run("unknown path", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/speech/nope", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("code=%d", rec.Code)
		}
	})
}

func TestSpeechEndpoints_NotConfigured(t *testing.T) {
	s := newTestServer(t)
	h := s.Router()
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/speech/audio", `{"input":"hi"}`},
		{http.MethodGet, "/speech/voices", ""},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if rec.Code != http.StatusNotImplemented {
			t.Errorf("%s %s: code=%d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestVoicesFallBackToConfig(t *testing.T) {
	up := newFakeSpeechUpstream(t)
	s := newSpeechServer(t, up)
	up.mu.Lock()
	up.noVoices = true
	up.mu.Unlock()
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/speech/voices", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"am_adam"`) {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
}

func TestResolveSessionImages(t *testing.T) {
	s := newTestServer(t) // no attachment store: images become notes
	sess := newSession("img1", "default", "web", "u1", "", nil)
	live := chat.NewUserMessage("look")
	live.ImageParts = []chat.ImagePart{{URL: "data:image/png;base64,AA=="}}
	restored := chat.NewUserMessage("and this")
	restored.ImageParts = []chat.ImagePart{{AttachmentID: "ab.cd", Name: "cat.png", MimeType: "image/png"}}
	sess.messages = append(sess.messages, live, restored)

	s.resolveSessionImages(context.Background(), sess)

	if len(sess.messages[0].ImageParts) != 1 {
		t.Error("live image dropped")
	}
	got := sess.messages[1]
	if len(got.ImageParts) != 0 || !strings.Contains(got.Content, "cat.png is no longer available") || !strings.HasSuffix(got.Content, "and this") {
		t.Fatalf("restored message = %+v", got)
	}
}

// TestSpeechBudget checks that an audio budget refuses calls (Postgres).
func TestSpeechBudget(t *testing.T) {
	s := newGraphDBServer(t)
	up := newFakeSpeechUpstream(t)
	sp := newSpeechServer(t, up)
	sp.agentDB = s.agentDB
	ctx := context.Background()
	user := fmt.Sprintf("budget-speech-%d", time.Now().UnixNano()) // fresh: usage rows are kept
	limit := 10.0
	if err := sp.agentDB.SetUnitBudget(ctx, user, agentdb.UnitSpeechCharacters, &limit, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sp.agentDB.SetUnitBudget(ctx, user, agentdb.UnitSpeechCharacters, nil, nil) })

	call := func() int {
		req := httptest.NewRequest(http.MethodPost, "/speech/audio", strings.NewReader(`{"input":"twelve chars"}`))
		rec := httptest.NewRecorder()
		sp.Router().ServeHTTP(rec, asUser(req, user))
		return rec.Code
	}
	if code := call(); code != 200 {
		t.Fatalf("first call code=%d", code)
	}
	if code := call(); code != http.StatusTooManyRequests {
		t.Fatalf("second call code=%d, want 429 once 12 > 10 characters used", code)
	}
}
