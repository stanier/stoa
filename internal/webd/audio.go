package webd

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/artifacts"
	"github.com/stanier/stoa/internal/logging"
)

// audioExtensions are the file extensions treated as audio attachments.
var audioExtensions = map[string]string{
	".mp3":  "audio/mpeg",
	".wav":  "audio/wav",
	".m4a":  "audio/mp4",
	".ogg":  "audio/ogg",
	".oga":  "audio/ogg",
	".opus": "audio/ogg",
	".webm": "audio/webm",
	".flac": "audio/flac",
}

// sniffAudio returns the audio MIME type of a file from its first bytes, or
// "" when it is not one of the accepted audio formats. http.DetectContentType
// misses FLAC and raw MP3 frames and calls M4A and WebM video.
func sniffAudio(b []byte, name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch {
	case bytes.HasPrefix(b, []byte("ID3")),
		len(b) >= 2 && b[0] == 0xFF && b[1]&0xE0 == 0xE0 && b[1]&0x06 != 0:
		return "audio/mpeg"
	case len(b) >= 12 && bytes.Equal(b[0:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WAVE")):
		return "audio/wav"
	case bytes.HasPrefix(b, []byte("OggS")):
		return "audio/ogg"
	case bytes.HasPrefix(b, []byte("fLaC")):
		return "audio/flac"
	case bytes.HasPrefix(b, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		// Matroska/WebM: a browser voice recording. Only as audio by name.
		if ext == ".webm" || ext == ".weba" {
			return "audio/webm"
		}
	case len(b) >= 12 && bytes.Equal(b[4:8], []byte("ftyp")):
		brand := string(b[8:12])
		if brand == "M4A " || brand == "M4B " || ext == ".m4a" {
			return "audio/mp4"
		}
	}
	return ""
}

// isAudioAttachment reports whether an attachment ref is an audio file.
func isAudioAttachment(ref agentproto.AttachmentRef) bool {
	if strings.HasPrefix(ref.MimeType, "audio/") {
		return true
	}
	_, ok := audioExtensions[strings.ToLower(filepath.Ext(ref.Name))]
	return ok
}

// deleteAttachment removes an upload after it has been read. Used for audio,
// of which stoa keeps only the transcript.
func (s *Server) deleteAttachment(ctx context.Context, ref agentproto.AttachmentRef) {
	switch {
	case ref.AttachmentID != "" && s.s3 != nil:
		key, err := artifacts.ParseID(s.cfg.AttachmentSecret, ref.AttachmentID)
		if err != nil {
			return
		}
		if _, err := s.s3.client.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(s.s3.cfg.Bucket),
			Key:    aws.String(key),
		}); err != nil {
			logging.Warnf("webd: delete audio upload %q: %v", ref.Name, err)
		}
	case ref.Path != "":
		path, err := localUploadPath(ref.Path)
		if err != nil {
			return
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			logging.Warnf("webd: delete audio upload %q: %v", ref.Name, err)
		}
	}
}

// maxSpeechProxyBody bounds a dictation upload passed through to agentd.
const maxSpeechProxyBody = 26 << 20

// handleSpeechProxy forwards /api/speech and /api/speech/* to agentd's
// /speech endpoints, with the user's own LLM key so dictation and read-aloud
// count against their quota. Audio streams back as it arrives; nothing is
// stored here.
func (s *Server) handleSpeechProxy(w http.ResponseWriter, r *http.Request) {
	tail := strings.TrimPrefix(r.URL.Path, "/api/speech")
	switch tail {
	case "", "/", "/transcriptions", "/audio", "/voices":
	default:
		http.NotFound(w, r)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, s.cfg.AgentdURL+"/speech"+tail,
		http.MaxBytesReader(w, r.Body, maxSpeechProxyBody))
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	req.Header.Set("Authorization", "Bearer "+s.tokenFromCookie(r))
	if key := s.llmKeyFromCookie(r); key != "" {
		req.Header.Set(agentproto.LLMKeyHeader, key)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		logging.Errorf("webd: speech proxy: %v", err)
		http.Error(w, "agent unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "Cache-Control"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	fl, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
		}
		if rerr != nil {
			return
		}
	}
}
