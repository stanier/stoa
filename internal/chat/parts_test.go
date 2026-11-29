package chat

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestPartsForStorage_NoInlineData(t *testing.T) {
	m := NewUserMessage("hi")
	m.ImageParts = []ImagePart{
		{URL: "data:image/png;base64,SECRETBYTES", AttachmentID: "ab.cd", Name: "a.png", MimeType: "image/png"},
		{URL: "https://example.com/b.png", Detail: "low"},
	}
	m.AudioParts = []AudioPart{{Data: "AUDIOBYTES", Format: "wav"}}
	m.Transcripts = []AudioTranscript{{Name: "n.mp3", Seconds: 2, Transcript: "hello"}}

	parts := PartsForStorage(m)
	b, _ := json.Marshal(parts)
	if strings.Contains(string(b), "SECRETBYTES") || strings.Contains(string(b), "AUDIOBYTES") {
		t.Fatalf("stored parts carry inline data: %s", b)
	}

	var back Message
	ApplyStoredParts(&back, parts)
	if len(back.ImageParts) != 2 || back.ImageParts[0].URL != "" || back.ImageParts[0].AttachmentID != "ab.cd" ||
		back.ImageParts[1].URL != "https://example.com/b.png" {
		t.Errorf("images = %+v", back.ImageParts)
	}
	if len(back.Transcripts) != 1 || back.Transcripts[0].Transcript != "hello" {
		t.Errorf("transcripts = %+v", back.Transcripts)
	}
}

func TestResolveImageParts(t *testing.T) {
	shared := []ImagePart{
		{AttachmentID: "ok.1", MimeType: "image/png"},
		{AttachmentID: "gone.2", Name: "old.png"},
		{Name: "pasted.png"},
	}
	msgs := []Message{{Role: "user", Content: "look", ImageParts: shared}}
	original := append([]ImagePart(nil), shared...)

	missing := ResolveImageParts(msgs, func(id, mime string) (string, error) {
		if id == "ok.1" {
			return "data:" + mime + ";base64,AA==", nil
		}
		return "", errors.New("not found")
	})
	if missing != 2 {
		t.Fatalf("missing = %d, want 2", missing)
	}
	if len(msgs[0].ImageParts) != 1 || msgs[0].ImageParts[0].URL != "data:image/png;base64,AA==" {
		t.Errorf("images = %+v", msgs[0].ImageParts)
	}
	c := msgs[0].Content
	if !strings.Contains(c, "old.png is no longer available") || !strings.Contains(c, "pasted.png was not kept") || !strings.HasSuffix(c, "look") {
		t.Errorf("content = %q", c)
	}
	for i := range shared {
		if shared[i] != original[i] {
			t.Fatal("ResolveImageParts changed the caller's slice")
		}
	}
}
