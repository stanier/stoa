package inferencegateway

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
	"github.com/stanier/stoa/internal/logging"
)

// OpenAI-compatible speech endpoints:
//
//	POST /v1/audio/transcriptions  multipart; json, text, verbose_json, srt, vtt; stream=true for SSE
//	POST /v1/audio/speech          JSON; stream_format audio (chunked) or sse
//	GET  /v1/audio/voices          {voices: [{id, name, model}]}
//
// Keys, rate limits and CORS come from the same middleware as chat. Raw audio
// is held in memory for the call only and never stored; transcripts pass
// through the response-transform and post-response hooks like chat content,
// and text to be spoken passes through the pre-request hooks.

const (
	// maxTranscriptionUpload matches OpenAI's 25 MB file limit, plus room for
	// the other form fields.
	maxTranscriptionUpload = 25<<20 + 1<<20
	// maxSpeechInput matches OpenAI's 4096-character limit.
	maxSpeechInput = 4096
	// speechSSEChunk is how much raw audio goes into one speech.audio.delta.
	speechSSEChunk = 16 << 10
)

var transcriptionFormats = []string{"json", "text", "verbose_json", "srt", "vtt"}

// ─── transcriptions ────────────────────────────────────────────────────────

func (s *Server) handleTranscriptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTranscriptionUpload)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "audio file too large (25 MB max)")
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "expected multipart/form-data: "+err.Error())
		return
	}
	defer r.MultipartForm.RemoveAll() //nolint:errcheck

	model := strings.TrimSpace(r.FormValue("model"))
	if model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "model is required")
		return
	}
	file, fh, err := r.FormFile("file")
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "file is required")
		return
	}
	data, err := io.ReadAll(file)
	file.Close()
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "failed to read file")
		return
	}
	if len(data) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "file is empty")
		return
	}

	format := r.FormValue("response_format")
	if format == "" {
		format = "json"
	}
	if !slices.Contains(transcriptionFormats, format) {
		writeOpenAIError(w, http.StatusBadRequest, "response_format must be one of "+strings.Join(transcriptionFormats, ", "))
		return
	}
	stream := r.FormValue("stream") == "true"
	if stream && format != "json" && format != "text" {
		writeOpenAIError(w, http.StatusBadRequest, "stream is only supported with response_format json or text")
		return
	}

	req := llm.TranscribeRequest{
		Model:                  model,
		Audio:                  llm.AudioInput{Data: data, Filename: fh.Filename, ContentType: fh.Header.Get("Content-Type")},
		Prompt:                 r.FormValue("prompt"),
		Language:               r.FormValue("language"),
		ResponseFormat:         "json",
		TimestampGranularities: r.MultipartForm.Value["timestamp_granularities[]"],
	}
	if format == "verbose_json" || format == "srt" || format == "vtt" {
		req.ResponseFormat = "verbose_json"
	}
	if t := r.FormValue("temperature"); t != "" {
		f, err := strconv.ParseFloat(t, 64)
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "temperature must be a number")
			return
		}
		req.Temperature = &f
	}

	chain := s.router.ResolveTaskChain(model, llm.TaskTranscription, s.cfg.Gateway.FallbackChain)
	if len(chain) == 0 {
		s.countAudio(llm.TaskTranscription, model, "error")
		writeOpenAIError(w, http.StatusBadRequest, "model "+model+" has no upstream that serves transcription")
		return
	}

	ctx, err := s.runPreAudio(r.Context(), &AudioHookRequest{
		RequestID: requestIDFromContext(r.Context()),
		Model:     model,
		Task:      llm.TaskTranscription,
		Upstream:  chain[0].Name(),
		Parts:     []AudioHookPart{{Data: data, Format: audioFormatFromName(fh.Filename)}},
	})
	if err != nil {
		s.countAudio(llm.TaskTranscription, model, "error")
		writeOpenAIError(w, http.StatusBadRequest, "audio hook: "+err.Error())
		return
	}

	// Stream straight through only when the upstream streams and no hook
	// needs to see the whole transcript before the client does.
	if stream && len(s.hooks.ResponseTransform) == 0 {
		s.streamTranscription(ctx, w, chain, req, data)
		return
	}

	var t *llm.Transcript
	_, err = s.tryUpstreams(chain, func(up *Upstream) error {
		var e error
		t, e = up.client.(llm.Transcriber).Transcribe(ctx, req)
		return e
	})
	if err != nil {
		_ = s.finishTranscription(ctx, model, nil, data, err)
		writeOpenAIError(w, http.StatusBadGateway, "upstream error: "+err.Error())
		return
	}
	if err := s.finishTranscription(ctx, model, t, data, nil); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "response transform: "+err.Error())
		return
	}

	if stream {
		writeTranscriptSSE(w, []string{t.Text}, t)
		return
	}
	writeTranscript(w, format, t)
}

// streamTranscription forwards transcript deltas as SSE. Upstreams without
// transcription_stream are called once and their text sent as one delta.
func (s *Server) streamTranscription(ctx context.Context, w http.ResponseWriter, chain []*Upstream, req llm.TranscribeRequest, data []byte) {
	var ch <-chan llm.TranscriptChunk
	_, err := s.tryUpstreams(chain, func(up *Upstream) error {
		tr := up.client.(llm.Transcriber)
		if up.cfg.Audio.TranscriptionStream {
			var e error
			ch, e = tr.TranscribeStream(ctx, req)
			return e
		}
		t, e := tr.Transcribe(ctx, req)
		if e != nil {
			return e
		}
		c := make(chan llm.TranscriptChunk, 2)
		if t.Text != "" {
			c <- llm.TranscriptChunk{Delta: t.Text}
		}
		c <- llm.TranscriptChunk{Done: true, Transcript: t}
		close(c)
		ch = c
		return nil
	})
	if err != nil {
		_ = s.finishTranscription(ctx, req.Model, nil, data, err)
		writeOpenAIError(w, http.StatusBadGateway, "upstream error: "+err.Error())
		return
	}
	setSSEHeaders(w)
	var sb strings.Builder
	var final *llm.Transcript
	var streamErr error
	for c := range ch {
		if c.Err != nil {
			streamErr = c.Err
			break
		}
		if c.Delta != "" {
			sb.WriteString(c.Delta)
			writeSSE(w, "data: ", map[string]any{"type": "transcript.text.delta", "delta": c.Delta})
			flush(w)
		}
		if c.Done {
			final = c.Transcript
		}
	}
	if streamErr != nil {
		logging.Warnf("infgw: transcription stream error: %v", streamErr)
		writeSSE(w, "data: ", map[string]any{"type": "error", "error": map[string]any{"message": streamErr.Error(), "type": "api_error"}})
		flush(w)
		_ = s.finishTranscription(ctx, req.Model, nil, data, streamErr)
		return
	}
	if final == nil {
		final = &llm.Transcript{}
	}
	if final.Text == "" {
		final.Text = sb.String()
	}
	_ = s.finishTranscription(ctx, req.Model, final, data, nil)
	done := map[string]any{"type": "transcript.text.done", "text": final.Text}
	if final.Usage != nil {
		done["usage"] = final.Usage
	}
	writeSSE(w, "data: ", done)
	flush(w)
}

// finishTranscription records metrics and runs the response hooks. With
// t != nil it may rewrite t.Text (response transforms) and returns their error.
func (s *Server) finishTranscription(ctx context.Context, model string, t *llm.Transcript, input []byte, callErr error) error {
	resp := &HookResponse{
		RequestID: requestIDFromContext(ctx),
		Model:     model,
		Task:      llm.TaskTranscription,
		Err:       callErr,
	}
	if t != nil {
		resp.Content = t.Text
		if err := s.runResponseTransform(ctx, resp); err != nil {
			resp.Err = err
			s.countAudio(llm.TaskTranscription, model, "error")
			s.runPostResponse(ctx, resp)
			return err
		}
		t.Text = resp.Content
		if t.Usage != nil {
			resp.InputTokens, resp.OutputTokens = t.Usage.InputTokens, t.Usage.OutputTokens
		}
		if sec := transcriptSeconds(t, input); sec > 0 {
			s.metrics.audioSeconds.WithLabelValues(model, "in").Add(sec)
		}
	}
	status := "success"
	if resp.Err != nil {
		status = "error"
	}
	s.countAudio(llm.TaskTranscription, model, status)
	s.runPostResponse(ctx, resp)
	return nil
}

// transcriptSeconds is the input duration: what the upstream reported, or
// the length of a WAV upload.
func transcriptSeconds(t *llm.Transcript, input []byte) float64 {
	if t.Duration > 0 {
		return t.Duration
	}
	if t.Usage != nil && t.Usage.Seconds > 0 {
		return t.Usage.Seconds
	}
	return wavSeconds(input)
}

func writeTranscript(w http.ResponseWriter, format string, t *llm.Transcript) {
	switch format {
	case "text":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, t.Text)
	case "srt", "vtt":
		cues := make([]subtitleCue, 0, len(t.Segments))
		for _, seg := range t.Segments {
			cues = append(cues, subtitleCue{Start: seg.Start, End: seg.End, Text: seg.Text})
		}
		if len(cues) == 0 {
			cues = []subtitleCue{{Start: 0, End: t.Duration, Text: t.Text}}
		}
		if format == "srt" {
			w.Header().Set("Content-Type", "application/x-subrip; charset=utf-8")
			_, _ = io.WriteString(w, formatSRT(cues))
		} else {
			w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
			_, _ = io.WriteString(w, formatVTT(cues))
		}
	case "verbose_json":
		out := map[string]any{"task": "transcribe", "text": t.Text, "segments": t.Segments}
		if t.Language != "" {
			out["language"] = t.Language
		}
		if t.Duration > 0 {
			out["duration"] = t.Duration
		}
		if t.Segments == nil {
			out["segments"] = []llm.TranscriptSegment{}
		}
		if t.Usage != nil {
			out["usage"] = t.Usage
		}
		writeJSON(w, http.StatusOK, out)
	default:
		out := map[string]any{"text": t.Text}
		if t.Usage != nil {
			out["usage"] = t.Usage
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func writeTranscriptSSE(w http.ResponseWriter, deltas []string, t *llm.Transcript) {
	setSSEHeaders(w)
	for _, d := range deltas {
		if d != "" {
			writeSSE(w, "data: ", map[string]any{"type": "transcript.text.delta", "delta": d})
		}
	}
	done := map[string]any{"type": "transcript.text.done", "text": t.Text}
	if t.Usage != nil {
		done["usage"] = t.Usage
	}
	writeSSE(w, "data: ", done)
	flush(w)
}

// ─── speech ────────────────────────────────────────────────────────────────

type speechRequestBody struct {
	Model          string          `json:"model"`
	Input          string          `json:"input"`
	Voice          json.RawMessage `json:"voice"`
	Instructions   string          `json:"instructions"`
	ResponseFormat string          `json:"response_format"`
	Speed          *float64        `json:"speed"`
	StreamFormat   string          `json:"stream_format"`
}

// voiceName accepts OpenAI's voice as a name or as {"id": "..."}.
func voiceName(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var obj struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.ID != "" {
		return obj.ID, nil
	}
	return "", fmt.Errorf("voice must be a name or an object with an id")
}

// speechPlan is how one upstream will produce the requested format.
type speechPlan struct {
	ask     string // response_format sent upstream
	convert string // "", "pcm2wav" or "wav2pcm"
	sse     bool   // upstream produces the SSE stream itself
}

// planSpeech works out what to ask of an upstream for the client's format,
// converting between wav and pcm where the upstream lacks one of them.
func planSpeech(a AudioConfig, format string, wantSSE bool) (speechPlan, error) {
	p := speechPlan{ask: format}
	switch {
	case a.speechFormatSupported(format):
	case format == "wav" && a.speechFormatSupported("pcm") && a.NativeSampleRate > 0:
		p = speechPlan{ask: "pcm", convert: "pcm2wav"}
	case format == "pcm" && a.speechFormatSupported("wav"):
		p = speechPlan{ask: "wav", convert: "wav2pcm"}
	default:
		return p, fmt.Errorf("response_format %q is not available for this model (available: %s)", format, strings.Join(a.SpeechFormats, ", "))
	}
	p.sse = wantSSE && a.SpeechSSE && p.convert == ""
	return p, nil
}

var speechFormats = []string{"mp3", "opus", "aac", "flac", "wav", "pcm"}

func (s *Server) handleSpeech(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body speechRequestBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	model := strings.TrimSpace(body.Model)
	if model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "model is required")
		return
	}
	if strings.TrimSpace(body.Input) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "input is required")
		return
	}
	if utf8.RuneCountInString(body.Input) > maxSpeechInput {
		writeOpenAIError(w, http.StatusBadRequest, fmt.Sprintf("input is longer than %d characters", maxSpeechInput))
		return
	}
	voice, err := voiceName(body.Voice)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, err.Error())
		return
	}
	format := strings.ToLower(body.ResponseFormat)
	if format != "" && !slices.Contains(speechFormats, format) {
		writeOpenAIError(w, http.StatusBadRequest, "response_format must be one of "+strings.Join(speechFormats, ", "))
		return
	}
	switch body.StreamFormat {
	case "", "audio", "sse":
	default:
		writeOpenAIError(w, http.StatusBadRequest, `stream_format must be "audio" or "sse"`)
		return
	}
	wantSSE := body.StreamFormat == "sse"

	chain := s.router.ResolveTaskChain(model, llm.TaskSpeech, s.cfg.Gateway.FallbackChain)
	if len(chain) == 0 {
		s.countAudio(llm.TaskSpeech, model, "error")
		writeOpenAIError(w, http.StatusBadRequest, "model "+model+" has no upstream that serves speech")
		return
	}

	// Text hooks (e.g. the PII filter) see the text before it is spoken.
	hookReq := &HookRequest{
		RequestID: requestIDFromContext(r.Context()),
		Model:     model,
		Task:      llm.TaskSpeech,
		Messages:  []chat.Message{chat.NewUserMessage(body.Input)},
	}
	ctx, err := s.runPreRequest(r.Context(), hookReq)
	if err != nil {
		s.countAudio(llm.TaskSpeech, model, "error")
		writeOpenAIError(w, http.StatusBadRequest, "pre-request hook: "+err.Error())
		return
	}
	input := body.Input
	if len(hookReq.Messages) > 0 {
		input = hookReq.Messages[0].Content
	}

	var (
		resp    *llm.SpeechResponse
		plan    speechPlan
		usedUp  *Upstream
		outFmt  = format
		planErr error
	)
	usedUp, err = s.tryUpstreams(chain, func(up *Upstream) error {
		f := format
		if f == "" {
			// OpenAI's default is mp3; use the upstream's first format
			// when it cannot produce mp3.
			f = "mp3"
			if !up.cfg.Audio.speechFormatSupported(f) && len(up.cfg.Audio.SpeechFormats) > 0 {
				f = strings.ToLower(up.cfg.Audio.SpeechFormats[0])
			}
		}
		p, e := planSpeech(up.cfg.Audio, f, wantSSE)
		if e != nil {
			planErr = e
			return errSkipUpstream
		}
		sreq := llm.SpeechRequest{
			Model:          model,
			Input:          input,
			Voice:          up.cfg.Audio.mapVoice(voice),
			Instructions:   body.Instructions,
			ResponseFormat: p.ask,
			Speed:          body.Speed,
		}
		if p.sse {
			sreq.StreamFormat = "sse"
		}
		rsp, e := up.client.(llm.Synthesizer).Speak(ctx, sreq)
		if e != nil {
			return e
		}
		resp, plan, outFmt = rsp, p, f
		return nil
	})
	if err != nil {
		s.finishSpeech(ctx, model, input, 0, err)
		if errors.Is(err, errSkipUpstream) && planErr != nil {
			writeOpenAIError(w, http.StatusBadRequest, planErr.Error())
			return
		}
		writeOpenAIError(w, http.StatusBadGateway, "upstream error: "+err.Error())
		return
	}
	defer resp.Body.Close()

	if plan.sse && resp.SSE {
		// The upstream speaks OpenAI's SSE itself: pass it through.
		setSSEHeaders(w)
		n, copyErr := copyFlushing(w, resp.Body)
		logging.Debugf("infgw: speech SSE passthrough %d bytes", n)
		s.finishSpeech(ctx, model, input, 0, copyErr)
		return
	}

	src, info, err := convertSpeech(resp.Body, plan.convert, usedUp.cfg.Audio.NativeSampleRate)
	if err != nil {
		s.finishSpeech(ctx, model, input, 0, err)
		writeOpenAIError(w, http.StatusBadGateway, "upstream audio: "+err.Error())
		return
	}
	if info.SampleRate > 0 {
		w.Header().Set("x-audio-sample-rate", strconv.Itoa(info.SampleRate))
	}

	if wantSSE {
		setSSEHeaders(w)
		n, streamErr := writeSpeechSSE(w, src.reader)
		s.finishSpeech(ctx, model, input, src.seconds(n, outFmt, info), streamErr)
		return
	}

	ct := speechMIME[outFmt]
	if plan.convert == "" && resp.ContentType != "" && !strings.HasPrefix(resp.ContentType, "application/octet-stream") {
		ct = resp.ContentType
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	n, copyErr := copyFlushing(w, src.reader)
	s.finishSpeech(ctx, model, input, src.seconds(n, outFmt, info), copyErr)
}

// convertedAudio is the client-facing audio stream after any wav/pcm change.
type convertedAudio struct {
	reader   io.Reader
	headerLn int64 // bytes of WAV header at the start of reader
}

// seconds estimates the duration of n bytes of output, 0 when unknown.
func (c convertedAudio) seconds(n int64, format string, info wavInfo) float64 {
	if info.SampleRate == 0 {
		return 0
	}
	switch format {
	case "pcm":
		return info.seconds(n)
	case "wav":
		return info.seconds(max(n-c.headerLn, 0))
	}
	return 0
}

// convertSpeech applies a speech plan's conversion to the upstream body and
// reports the PCM format when it is known.
func convertSpeech(body io.Reader, convert string, nativeRate int) (convertedAudio, wavInfo, error) {
	native := wavInfo{SampleRate: nativeRate, Channels: 1, BitsPerSample: 16}
	switch convert {
	case "pcm2wav":
		hdr := wavHeader(native, 0, true)
		return convertedAudio{reader: io.MultiReader(strings.NewReader(string(hdr)), body), headerLn: int64(len(hdr))}, native, nil
	case "wav2pcm":
		br := bufio.NewReaderSize(body, 4096)
		info, _, err := readWAVHeader(br)
		if err != nil {
			return convertedAudio{}, wavInfo{}, err
		}
		return convertedAudio{reader: br}, info, nil
	}
	// No conversion. Peek at a WAV header to learn the format for counting;
	// raw pcm uses the configured native rate.
	br := bufio.NewReaderSize(body, 4096)
	if head, err := br.Peek(12); err == nil && string(head[0:4]) == "RIFF" && string(head[8:12]) == "WAVE" {
		if peek, err := br.Peek(min(br.Buffered(), 4096)); err == nil {
			cr := &countingReader{r: strings.NewReader(string(peek))}
			if info, _, err := readWAVHeader(cr); err == nil {
				return convertedAudio{reader: br, headerLn: cr.n}, info, nil
			}
		}
	}
	if nativeRate > 0 {
		return convertedAudio{reader: br}, native, nil
	}
	return convertedAudio{reader: br}, wavInfo{}, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// writeSpeechSSE wraps raw audio as speech.audio.delta events followed by
// speech.audio.done, and returns the number of audio bytes sent.
func writeSpeechSSE(w http.ResponseWriter, r io.Reader) (int64, error) {
	buf := make([]byte, speechSSEChunk)
	var total int64
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			total += int64(n)
			writeSSE(w, "data: ", map[string]any{"type": "speech.audio.delta", "audio": base64.StdEncoding.EncodeToString(buf[:n])})
			flush(w)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			writeSSE(w, "data: ", map[string]any{"type": "error", "error": map[string]any{"message": err.Error(), "type": "api_error"}})
			flush(w)
			return total, err
		}
	}
	writeSSE(w, "data: ", map[string]any{"type": "speech.audio.done"})
	flush(w)
	return total, nil
}

// finishSpeech records metrics and runs post-response hooks.
func (s *Server) finishSpeech(ctx context.Context, model, input string, seconds float64, callErr error) {
	status := "success"
	if callErr != nil {
		status = "error"
	} else {
		s.metrics.speechCharacters.WithLabelValues(model).Add(float64(utf8.RuneCountInString(input)))
		if seconds > 0 {
			s.metrics.audioSeconds.WithLabelValues(model, "out").Add(seconds)
		}
	}
	s.countAudio(llm.TaskSpeech, model, status)
	s.runPostResponse(ctx, &HookResponse{
		RequestID: requestIDFromContext(ctx),
		Model:     model,
		Task:      llm.TaskSpeech,
		Content:   input,
		Err:       callErr,
	})
}

// ─── voices ────────────────────────────────────────────────────────────────

func (s *Server) handleVoices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	model := strings.TrimSpace(r.URL.Query().Get("model"))

	var upstreams []*Upstream
	if model != "" {
		if chain := s.router.ResolveTaskChain(model, llm.TaskSpeech, nil); len(chain) > 0 {
			upstreams = chain[:1]
		} else {
			s.countAudio("voices", model, "error")
			writeOpenAIError(w, http.StatusBadRequest, "model "+model+" has no upstream that serves speech")
			return
		}
	} else {
		for _, name := range s.router.upstreamNames() {
			if up := s.router.upstreams[name]; up.Supports(llm.TaskSpeech) {
				upstreams = append(upstreams, up)
			}
		}
	}

	voices := []llm.Voice{}
	seen := map[string]bool{}
	var lastErr error
	for _, up := range upstreams {
		vs, err := upstreamVoices(ctx, up, model)
		if err != nil {
			lastErr = err
			logging.Warnf("infgw: voices from %q: %v", up.Name(), err)
			continue
		}
		for _, v := range vs {
			key := v.Model + "\x00" + v.ID
			if !seen[key] {
				seen[key] = true
				voices = append(voices, v)
			}
		}
	}
	if model != "" && len(voices) == 0 && lastErr != nil {
		s.countAudio("voices", model, "error")
		writeOpenAIError(w, http.StatusBadGateway, "upstream has no voice listing; set audio.voices for it ("+lastErr.Error()+")")
		return
	}
	s.countAudio("voices", model, "success")
	writeJSON(w, http.StatusOK, map[string]any{"voices": voices})
}

// upstreamVoices returns the configured static voices, otherwise asks the
// upstream. Voice aliases are listed too so OpenAI clients can pick them.
func upstreamVoices(ctx context.Context, up *Upstream, model string) ([]llm.Voice, error) {
	var vs []llm.Voice
	if len(up.cfg.Audio.Voices) > 0 {
		for _, id := range up.cfg.Audio.Voices {
			vs = append(vs, llm.Voice{ID: id, Name: id, Model: model})
		}
	} else {
		lister, ok := up.client.(llm.VoiceLister)
		if !ok {
			return nil, fmt.Errorf("no voice listing")
		}
		var err error
		vs, err = lister.Voices(ctx, model)
		if err != nil {
			return nil, err
		}
		for i := range vs {
			if vs[i].Model == "" {
				vs[i].Model = model
			}
		}
	}
	aliases := make([]string, 0, len(up.cfg.Audio.VoiceAliases))
	for alias := range up.cfg.Audio.VoiceAliases {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)
	for _, alias := range aliases {
		vs = append(vs, llm.Voice{ID: alias, Name: alias + " (" + up.cfg.Audio.VoiceAliases[alias] + ")", Model: model})
	}
	return vs, nil
}

// ─── shared ────────────────────────────────────────────────────────────────

// errSkipUpstream tells tryUpstreams to move on without counting an
// upstream failure (the upstream cannot serve this request's options).
var errSkipUpstream = errors.New("no upstream can serve this request")

// tryUpstreams calls fn for each upstream in order, moving on after a
// retryable error or errSkipUpstream, and records upstream stats and
// metrics like resolveAndStream does for chat. It returns the upstream that
// succeeded.
func (s *Server) tryUpstreams(chain []*Upstream, fn func(up *Upstream) error) (*Upstream, error) {
	var lastErr error
	skipped := false
	for _, up := range chain {
		start := time.Now()
		err := fn(up)
		if errors.Is(err, errSkipUpstream) {
			skipped = true
			continue
		}
		elapsed := time.Since(start)
		status := "success"
		if err != nil {
			status = "error"
		}
		s.statsReg.Get(up.Name()).Record(elapsed.Milliseconds(), err != nil)
		s.metrics.upstreamTotal.WithLabelValues(up.Name(), status).Inc()
		s.metrics.upstreamDuration.WithLabelValues(up.Name()).Observe(elapsed.Seconds())
		if err == nil {
			return up, nil
		}
		if llm.IsRetryable(err) {
			logging.Warnf("infgw: upstream %q retryable error, trying next: %v", up.Name(), err)
			lastErr = err
			continue
		}
		return nil, err
	}
	if lastErr != nil {
		return nil, fmt.Errorf("all upstreams failed: %w", lastErr)
	}
	if skipped {
		return nil, errSkipUpstream
	}
	return nil, fmt.Errorf("no upstream available")
}

func (s *Server) countAudio(task, model, status string) {
	s.metrics.audioRequests.WithLabelValues(task, model, status).Inc()
}

func setSSEHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
}

func flush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// copyFlushing copies src to w, flushing after every read so audio plays as
// it arrives.
func copyFlushing(w http.ResponseWriter, src io.Reader) (int64, error) {
	buf := make([]byte, 32<<10)
	var total int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return total, werr
			}
			total += int64(n)
			flush(w)
		}
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}
