package webd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stanier/stoa/internal/agentproto"
)

func TestSniffAudio(t *testing.T) {
	for _, tc := range []struct {
		name string
		head []byte
		want string
	}{
		{"a.mp3", []byte("ID3\x04\x00rest"), "audio/mpeg"},
		{"a.mp3", []byte{0xFF, 0xFB, 0x90, 0x00}, "audio/mpeg"},
		{"a.wav", []byte("RIFF\x24\x00\x00\x00WAVEfmt "), "audio/wav"},
		{"a.ogg", []byte("OggS\x00\x02"), "audio/ogg"},
		{"a.flac", []byte("fLaC\x00\x00"), "audio/flac"},
		{"a.webm", []byte{0x1A, 0x45, 0xDF, 0xA3, 0x01}, "audio/webm"},
		{"a.mkv", []byte{0x1A, 0x45, 0xDF, 0xA3, 0x01}, ""}, // EBML only counts as audio by name
		{"a.m4a", []byte("\x00\x00\x00\x20ftypM4A \x00\x00"), "audio/mp4"},
		{"a.mp4", []byte("\x00\x00\x00\x20ftypisom\x00\x00"), ""}, // a video file is not audio
		{"a.txt", []byte("hello"), ""},
	} {
		if got := sniffAudio(tc.head, tc.name); got != tc.want {
			t.Errorf("sniffAudio(%q, %q) = %q, want %q", tc.head, tc.name, got, tc.want)
		}
	}
}

func TestProcessAttachments_AudioForwardedAndUploadDeleted(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WEBD_UPLOAD_DIR", dir)
	path := filepath.Join(dir, "note.mp3")
	if err := os.WriteFile(path, []byte("ID3 audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &Config{AutoEmbedAttachments: true}}
	frame, _ := json.Marshal(agentproto.ClientMessage{
		Type: agentproto.MessageTypeSendMessage,
		SendMessage: &agentproto.SendMessagePayload{
			Content: "listen",
			Attachments: []agentproto.AttachmentRef{
				{Name: "note.mp3", MimeType: "audio/mpeg", Path: path},
				{Name: "gone.wav", MimeType: "audio/wav", Path: filepath.Join(dir, "gone.wav")},
			},
		},
	})

	var out agentproto.ClientMessage
	if err := json.Unmarshal(s.processAttachments(context.Background(), frame), &out); err != nil {
		t.Fatal(err)
	}
	p := out.SendMessage
	if len(p.Audio) != 1 || p.Audio[0].Name != "note.mp3" || p.Audio[0].Data != base64.StdEncoding.EncodeToString([]byte("ID3 audio")) {
		t.Fatalf("audio = %+v", p.Audio)
	}
	if len(p.Attachments) != 0 {
		t.Errorf("attachments not cleared: %+v", p.Attachments)
	}
	if !strings.Contains(p.Content, "gone.wav (an audio file that could not be read)") {
		t.Errorf("content = %q", p.Content)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("audio upload should be deleted once read, stat err = %v", err)
	}
}

func TestDeleteAttachment_RefusesPathOutsideUploadDir(t *testing.T) {
	t.Setenv("WEBD_UPLOAD_DIR", t.TempDir())
	outside := filepath.Join(t.TempDir(), "keep.mp3")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &Config{}}
	s.deleteAttachment(context.Background(), agentproto.AttachmentRef{Name: "keep.mp3", Path: outside})
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("file outside the upload dir was touched: %v", err)
	}
}

func TestSpeechProxy_ForwardsUserKeyAndStreams(t *testing.T) {
	var gotPath, gotAuth, gotKey, gotCT string
	agentd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		gotKey, gotCT = r.Header.Get(agentproto.LLMKeyHeader), r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("X-Internal", "nope")
		_, _ = io.WriteString(w, "audio-bytes")
	}))
	defer agentd.Close()
	s := &Server{cfg: &Config{AgentdURL: agentd.URL}, httpClient: agentd.Client()}

	req := httptest.NewRequest(http.MethodPost, "/api/speech/audio", strings.NewReader(`{"input":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "tok"})
	req.AddCookie(&http.Cookie{Name: llmKeyCookie, Value: "stoa-infgw_u"})
	rec := httptest.NewRecorder()
	s.handleSpeechProxy(rec, req)

	if rec.Code != 200 || rec.Body.String() != "audio-bytes" || rec.Header().Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("code=%d ct=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}
	if rec.Header().Get("X-Internal") != "" {
		t.Error("agentd headers should not all pass through")
	}
	if gotPath != "/speech/audio" || gotAuth != "Bearer tok" || gotKey != "stoa-infgw_u" || gotCT != "application/json" {
		t.Errorf("path=%q auth=%q key=%q ct=%q", gotPath, gotAuth, gotKey, gotCT)
	}

	rec = httptest.NewRecorder()
	s.handleSpeechProxy(rec, httptest.NewRequest(http.MethodGet, "/api/speech/../sessions", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown speech path code=%d", rec.Code)
	}
}
