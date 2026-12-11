package agentd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stanier/stoa/internal/agentdb"
	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
	"github.com/stanier/stoa/internal/logging"
)

// Speech in sessions: audio attachments are transcribed and only the
// transcript is kept; the web app's dictation, read-aloud and voice picker
// call the /speech endpoints. Every call goes through the configured provider
// (normally the inference gateway) with the user's own key, and is counted
// in token_usage under an audio unit and checked against usage_budgets.

const (
	maxSpeechUpload   = 25 << 20 // the gateway's transcription limit
	maxSpeechInput    = 4096     // characters per text-to-speech request
	speechCallTimeout = 2 * time.Minute
)

var (
	errTranscriptionOff = errors.New("transcription is not configured (set speech.transcription_model)")
	errSpeechOff        = errors.New("text-to-speech is not configured (set speech.speech_model)")
	errNoSpeechClient   = errors.New("the speech provider cannot do speech (it must be an OpenAI-compatible provider)")
)

// errOverBudget is returned when a usage budget refuses a speech call.
type errOverBudget struct{ reason string }

func (e errOverBudget) Error() string { return "usage budget exceeded: " + e.reason }

// speechClient returns the provider client used for speech and its name.
func (s *Server) speechClient() (llm.Client, string, error) {
	if s.providerRegistry == nil {
		return nil, "", errNoSpeechClient
	}
	name := "default"
	if s.cfg != nil && s.cfg.Speech.Provider != "" {
		name = s.cfg.Speech.Provider
	}
	c, ok := s.providerRegistry.GetClient(name)
	if !ok || c == nil {
		return nil, "", fmt.Errorf("speech provider %q is not configured", name)
	}
	if pc, ok := s.providerRegistry.ProviderConfig(name); ok {
		name = pc.Name
	}
	return c, name, nil
}

// speechContext attaches the user's gateway key to ctx for an audio call.
func speechContext(ctx context.Context, llmKey string) context.Context {
	if llmKey == "" {
		return ctx
	}
	return llm.WithOverrides(ctx, &llm.Overrides{APIKey: &llmKey})
}

// checkUnitBudget refuses a call when the user's budget for unit is spent.
// Like the token budget it fails open when the database errors.
func (s *Server) checkUnitBudget(ctx context.Context, userID, unit string) error {
	if s.agentDB == nil || userID == "" {
		return nil
	}
	ok, reason, err := s.agentDB.CheckUnitBudget(ctx, userID, unit)
	if err != nil {
		logging.Warnf("agentd: unit budget check: %v", err)
	}
	if !ok {
		return errOverBudget{reason: reason}
	}
	return nil
}

func (s *Server) recordUnit(userID, sessionID, provider, model, unit string, amount float64) {
	if s.agentDB == nil {
		return
	}
	if err := s.agentDB.RecordUsage(context.Background(), userID, sessionID, provider, model, unit, amount); err != nil {
		logging.Warnf("agentd: record %s usage: %v", unit, err)
	}
}

// audioInput is one audio file to transcribe.
type audioInput struct {
	Name     string
	MimeType string
	Data     []byte
}

// transcribe turns one audio file into text and records the seconds used.
func (s *Server) transcribe(ctx context.Context, userID, sessionID, llmKey string, in audioInput, language, prompt string) (*llm.Transcript, error) {
	model := ""
	if s.cfg != nil {
		model = s.cfg.Speech.TranscriptionModel
	}
	if model == "" {
		return nil, errTranscriptionOff
	}
	client, provider, err := s.speechClient()
	if err != nil {
		return nil, err
	}
	tr, ok := client.(llm.Transcriber)
	if !ok {
		return nil, errNoSpeechClient
	}
	if err := s.checkUnitBudget(ctx, userID, agentdb.UnitAudioSecondsIn); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(speechContext(ctx, llmKey), speechCallTimeout)
	defer cancel()
	t, err := tr.Transcribe(ctx, llm.TranscribeRequest{
		Model:          model,
		Audio:          llm.AudioInput{Data: in.Data, Filename: audioFilename(in.Name, in.MimeType), ContentType: in.MimeType},
		Language:       language,
		Prompt:         prompt,
		ResponseFormat: "verbose_json", // for the duration, which usage is counted in
	})
	if err != nil {
		return nil, err
	}
	s.recordUnit(userID, sessionID, provider, model, agentdb.UnitAudioSecondsIn, transcriptSeconds(t))
	return t, nil
}

// transcriptSeconds is the input duration an upstream reported, or 0.
func transcriptSeconds(t *llm.Transcript) float64 {
	if t.Duration > 0 {
		return t.Duration
	}
	if t.Usage != nil && t.Usage.Seconds > 0 {
		return t.Usage.Seconds
	}
	return 0
}

// audioFilename gives the upstream a filename with an extension it can
// sniff the format from.
func audioFilename(name, mime string) string {
	if name != "" && filepath.Ext(name) != "" {
		return name
	}
	ext := map[string]string{
		"audio/mpeg": ".mp3", "audio/wav": ".wav", "audio/x-wav": ".wav", "audio/wave": ".wav",
		"audio/mp4": ".m4a", "audio/ogg": ".ogg", "audio/webm": ".webm", "audio/flac": ".flac",
	}[strings.SplitN(mime, ";", 2)[0]]
	if name == "" {
		name = "audio"
	}
	return name + ext
}

// userTurn is one user message as it arrives from a client.
type userTurn struct {
	Content string
	Images  []chat.ImagePart
	Audio   []agentproto.AudioAttachment
}

// userTurnFromPayload converts a send_message payload.
func userTurnFromPayload(p *agentproto.SendMessagePayload) userTurn {
	t := userTurn{Content: p.Content, Audio: p.Audio}
	for _, ip := range p.ImageParts {
		t.Images = append(t.Images, chat.ImagePart{
			URL:          ip.URL,
			Detail:       ip.Detail,
			AttachmentID: ip.AttachmentID,
			Name:         ip.Name,
			MimeType:     ip.MimeType,
		})
	}
	return t
}

// empty reports whether the turn carries nothing to act on.
func (t userTurn) empty() bool {
	return t.Content == "" && len(t.Images) == 0 && len(t.Audio) == 0
}

// transcribeTurnAudio transcribes the turn's audio attachments. Each
// transcript is put in front of the text so every model can read it, and is
// recorded on the message; the audio itself is dropped. A file that cannot
// be transcribed leaves a note saying so instead.
func (s *Server) transcribeTurnAudio(ctx context.Context, sess *Session, turn userTurn) (string, []chat.AudioTranscript) {
	if len(turn.Audio) == 0 {
		return turn.Content, nil
	}
	sess.mu.Lock()
	userID, llmKey := sess.userID, sess.llmKey
	sess.mu.Unlock()

	var blocks []string
	var transcripts []chat.AudioTranscript
	for _, a := range turn.Audio {
		name := a.Name
		if name == "" {
			name = "audio"
		}
		data, err := base64.StdEncoding.DecodeString(a.Data)
		if err == nil && len(data) > maxSpeechUpload {
			err = fmt.Errorf("larger than %d MB", maxSpeechUpload>>20)
		}
		var t *llm.Transcript
		if err == nil {
			t, err = s.transcribe(ctx, userID, sess.id, llmKey, audioInput{Name: a.Name, MimeType: a.MimeType, Data: data}, "", "")
		}
		if err != nil {
			logging.Warnf("agentd: transcribe %q (session %s): %v", name, sess.id, err)
			blocks = append(blocks, fmt.Sprintf("[Audio file %s could not be transcribed: %v]", name, err))
			continue
		}
		text := strings.TrimSpace(t.Text)
		transcripts = append(transcripts, chat.AudioTranscript{
			Name:       a.Name,
			MimeType:   a.MimeType,
			Seconds:    transcriptSeconds(t),
			Transcript: text,
		})
		blocks = append(blocks, fmt.Sprintf("[Transcript of audio file %s]\n%s", name, text))
	}
	content := strings.Join(blocks, "\n\n")
	if turn.Content != "" {
		content += "\n\n" + turn.Content
	}
	return content, transcripts
}

// --- HTTP endpoints used by the web app ---

// speechStatus is the body of GET /speech.
type speechStatus struct {
	Transcription bool   `json:"transcription"`
	Speech        bool   `json:"speech"`
	DefaultVoice  string `json:"default_voice,omitempty"`
}

// handleSpeech dispatches /speech and /speech/{transcriptions,audio,voices}.
func (s *Server) handleSpeech(w http.ResponseWriter, r *http.Request) {
	switch strings.TrimPrefix(r.URL.Path, "/speech") {
	case "", "/":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		st := speechStatus{}
		if s.cfg != nil {
			st.Transcription = s.cfg.Speech.TranscriptionModel != ""
			st.Speech = s.cfg.Speech.SpeechModel != ""
			st.DefaultVoice = s.cfg.Speech.DefaultVoice
		}
		writeJSON(w, st)
	case "/transcriptions":
		s.handleSpeechTranscriptions(w, r)
	case "/audio":
		s.handleSpeechAudio(w, r)
	case "/voices":
		s.handleSpeechVoices(w, r)
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// speechCaller returns the authenticated user and their gateway key, which
// webd passes in the X-Stoa-LLM-Key header.
func speechCaller(r *http.Request) (userID, llmKey string) {
	userID, _ = UserIDFromContext(r.Context())
	if IsServiceFromContext(r.Context()) {
		return userID, "" // a service caller spends the provider's own key
	}
	return userID, r.Header.Get(agentproto.LLMKeyHeader)
}

// speechError writes err with a status that fits it.
func speechError(w http.ResponseWriter, err error) {
	var budget errOverBudget
	var upstream *llm.AudioHTTPError
	switch {
	case errors.Is(err, errTranscriptionOff), errors.Is(err, errSpeechOff):
		http.Error(w, err.Error(), http.StatusNotImplemented)
	case errors.As(err, &budget):
		http.Error(w, err.Error(), http.StatusTooManyRequests)
	case errors.As(err, &upstream) && upstream.StatusCode >= 400 && upstream.StatusCode < 500:
		http.Error(w, err.Error(), upstream.StatusCode)
	default:
		http.Error(w, err.Error(), http.StatusBadGateway)
	}
}

// handleSpeechTranscriptions handles POST /speech/transcriptions: a multipart
// form with "file" (and optional "language" and "prompt"), used for
// dictation. It answers {"text", "language", "duration"}; nothing is stored.
func (s *Server) handleSpeechTranscriptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSpeechUpload+1<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		http.Error(w, "file too large or invalid form", http.StatusRequestEntityTooLarge)
		return
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()
	f, hdr, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "missing file field", http.StatusBadRequest)
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSpeechUpload+1))
	if err != nil || len(data) == 0 || len(data) > maxSpeechUpload {
		http.Error(w, "empty or oversized audio", http.StatusBadRequest)
		return
	}
	userID, llmKey := speechCaller(r)
	t, err := s.transcribe(r.Context(), userID, "", llmKey,
		audioInput{Name: hdr.Filename, MimeType: hdr.Header.Get("Content-Type"), Data: data},
		r.FormValue("language"), r.FormValue("prompt"))
	if err != nil {
		speechError(w, err)
		return
	}
	writeJSON(w, map[string]any{
		"text":     strings.TrimSpace(t.Text),
		"language": t.Language,
		"duration": transcriptSeconds(t),
	})
}

// speechAudioRequest is the body of POST /speech/audio.
type speechAudioRequest struct {
	Input        string   `json:"input"`
	Voice        string   `json:"voice"`
	Format       string   `json:"format"` // mp3 (default), opus, aac, flac, wav, pcm
	Speed        *float64 `json:"speed"`
	Instructions string   `json:"instructions"`
}

// handleSpeechAudio handles POST /speech/audio, used to read a reply aloud.
// The audio streams straight back to the caller and is not stored.
func (s *Server) handleSpeechAudio(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req speechAudioRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	req.Input = strings.TrimSpace(req.Input)
	n := utf8.RuneCountInString(req.Input)
	if n == 0 || n > maxSpeechInput {
		http.Error(w, fmt.Sprintf("input must be 1 to %d characters", maxSpeechInput), http.StatusBadRequest)
		return
	}
	switch req.Format {
	case "":
		req.Format = "mp3"
	case "mp3", "opus", "aac", "flac", "wav", "pcm":
	default:
		http.Error(w, "unsupported format", http.StatusBadRequest)
		return
	}
	model, voice := "", req.Voice
	if s.cfg != nil {
		model = s.cfg.Speech.SpeechModel
		if voice == "" {
			voice = s.cfg.Speech.DefaultVoice
		}
	}
	if model == "" {
		speechError(w, errSpeechOff)
		return
	}
	client, provider, err := s.speechClient()
	if err != nil {
		speechError(w, err)
		return
	}
	syn, ok := client.(llm.Synthesizer)
	if !ok {
		speechError(w, errNoSpeechClient)
		return
	}
	userID, llmKey := speechCaller(r)
	if err := s.checkUnitBudget(r.Context(), userID, agentdb.UnitSpeechCharacters); err != nil {
		speechError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(speechContext(r.Context(), llmKey), speechCallTimeout)
	defer cancel()
	resp, err := syn.Speak(ctx, llm.SpeechRequest{
		Model:          model,
		Input:          req.Input,
		Voice:          voice,
		Instructions:   req.Instructions,
		ResponseFormat: req.Format,
		Speed:          req.Speed,
	})
	if err != nil {
		speechError(w, err)
		return
	}
	defer resp.Body.Close()
	s.recordUnit(userID, "", provider, model, agentdb.UnitSpeechCharacters, float64(n))
	ct := resp.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	fl, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		k, rerr := resp.Body.Read(buf)
		if k > 0 {
			if _, werr := w.Write(buf[:k]); werr != nil {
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

// handleSpeechVoices handles GET /speech/voices: the speech model's voices,
// from the upstream's listing or else from speech.voices.
func (s *Server) handleSpeechVoices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.cfg == nil || s.cfg.Speech.SpeechModel == "" {
		speechError(w, errSpeechOff)
		return
	}
	out := struct {
		Voices       []llm.Voice `json:"voices"`
		DefaultVoice string      `json:"default_voice,omitempty"`
	}{Voices: []llm.Voice{}, DefaultVoice: s.cfg.Speech.DefaultVoice}

	if client, _, err := s.speechClient(); err == nil {
		if vl, ok := client.(llm.VoiceLister); ok {
			_, llmKey := speechCaller(r)
			ctx, cancel := context.WithTimeout(speechContext(r.Context(), llmKey), 15*time.Second)
			voices, err := vl.Voices(ctx, s.cfg.Speech.SpeechModel)
			cancel()
			if err == nil && len(voices) > 0 {
				out.Voices = voices
			} else if err != nil {
				logging.Debugf("agentd: voice listing: %v", err)
			}
		}
	}
	if len(out.Voices) == 0 {
		for _, v := range s.cfg.Speech.Voices {
			out.Voices = append(out.Voices, llm.Voice{ID: v, Name: v})
		}
	}
	writeJSON(w, out)
}
