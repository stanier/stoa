package llm

import (
	"context"
	"io"
)

// Speech (audio) support is optional: a Client that can transcribe or speak
// also implements Transcriber, Synthesizer or VoiceLister, and callers find
// them by type assertion. The OpenAI client implements all three, which
// covers OpenAI itself and the OpenAI-compatible local servers (llama.cpp,
// vLLM, LocalAI, Speaches, Kokoro-FastAPI, whisper.cpp).

// AudioInput is one audio file sent for transcription. Data is held in memory
// for the duration of the call only; stoa never stores raw audio.
type AudioInput struct {
	Data        []byte
	Filename    string // e.g. "speech.wav"; servers often sniff the format from it
	ContentType string // e.g. "audio/wav"; optional
}

// TranscribeRequest is a speech-to-text request in OpenAI's shape.
type TranscribeRequest struct {
	Model    string
	Audio    AudioInput
	Prompt   string
	Language string
	// ResponseFormat is the format asked of the upstream: "json" (default)
	// or "verbose_json" (adds language, duration and segments).
	ResponseFormat         string
	Temperature            *float64
	TimestampGranularities []string
	// Extra holds any other multipart form fields to pass through unchanged.
	Extra map[string]string
}

// Transcript is the result of a transcription.
type Transcript struct {
	Text     string              `json:"text"`
	Language string              `json:"language,omitempty"`
	Duration float64             `json:"duration,omitempty"` // seconds of input audio, when the upstream reports it
	Segments []TranscriptSegment `json:"segments,omitempty"`
	Usage    *AudioUsage         `json:"usage,omitempty"`
}

// TranscriptSegment is one timed span of a verbose transcript.
type TranscriptSegment struct {
	ID    int     `json:"id"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Text  string  `json:"text"`
}

// AudioUsage is what an upstream reports for an audio call. OpenAI reports
// tokens for its gpt-4o models and seconds ("type":"duration") for whisper.
type AudioUsage struct {
	Type         string  `json:"type,omitempty"` // "tokens" or "duration"
	InputTokens  int     `json:"input_tokens,omitempty"`
	OutputTokens int     `json:"output_tokens,omitempty"`
	TotalTokens  int     `json:"total_tokens,omitempty"`
	Seconds      float64 `json:"seconds,omitempty"`
}

// TranscriptChunk is one event of a streamed transcription. Delta carries new
// text; the final chunk has Done set and Transcript holding the full result.
type TranscriptChunk struct {
	Delta      string
	Done       bool
	Transcript *Transcript
	Err        error
}

// Transcriber turns audio into text.
type Transcriber interface {
	Transcribe(ctx context.Context, req TranscribeRequest) (*Transcript, error)
	// TranscribeStream asks the upstream for an SSE stream
	// (transcript.text.delta / transcript.text.done). Upstreams that do not
	// stream may answer with plain JSON; implementations then emit the whole
	// text as one delta followed by Done.
	TranscribeStream(ctx context.Context, req TranscribeRequest) (<-chan TranscriptChunk, error)
}

// SpeechRequest is a text-to-speech request in OpenAI's shape.
type SpeechRequest struct {
	Model          string
	Input          string
	Voice          string
	Instructions   string
	ResponseFormat string // mp3, opus, aac, flac, wav, pcm; "" lets the upstream choose
	Speed          *float64
	// StreamFormat is "sse" to ask the upstream for OpenAI's SSE stream
	// (speech.audio.delta / speech.audio.done); "" or "audio" for raw audio.
	StreamFormat string
}

// SpeechResponse is the upstream's answer to a SpeechRequest. The caller must
// close Body. When SSE is true, Body is the upstream's SSE stream.
type SpeechResponse struct {
	ContentType string
	Body        io.ReadCloser
	SSE         bool
}

// Synthesizer turns text into audio.
type Synthesizer interface {
	Speak(ctx context.Context, req SpeechRequest) (*SpeechResponse, error)
}

// Voice is one voice a speech model offers.
type Voice struct {
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"`
	Model string `json:"model,omitempty"`
}

// VoiceLister lists the voices an upstream offers. It returns an error when
// the upstream has no voice listing; callers then fall back to configuration.
type VoiceLister interface {
	Voices(ctx context.Context, model string) ([]Voice, error)
}
