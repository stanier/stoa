package chat

import "time"

// Role represents the sender of a message
type Role string

// ImagePart carries a single vision content part from a multimodal message.
// URL may be an https:// URL or a data: URI (base64-encoded image).
type ImagePart struct {
	URL    string // https:// URL or data: URI
	Detail string // "" | "auto" | "low" | "high"
	// AttachmentID is the signed upload ref the image came from, when it came
	// from an upload. Persisted messages keep the ref, never the base64 data.
	AttachmentID string `json:"attachment_id,omitempty"`
	Name         string `json:"name,omitempty"`
	MimeType     string `json:"mime_type,omitempty"`
}

// AudioTranscript records an audio attachment that was transcribed. Stoa
// keeps the transcript only; the audio itself is used in flight and dropped.
type AudioTranscript struct {
	Name       string  `json:"name,omitempty"`
	MimeType   string  `json:"mime_type,omitempty"`
	Seconds    float64 `json:"seconds,omitempty"`
	Transcript string  `json:"transcript"`
}

// AudioPart carries one audio content part of a user message (OpenAI's
// input_audio). Data is base64 encoded audio; Format is "wav", "mp3", etc.
// Audio parts are forwarded in flight only: stoa keeps transcripts, never raw
// audio, so nothing that persists messages should store them.
type AudioPart struct {
	Data   string `json:"data"`
	Format string `json:"format"`
}

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleSystem    Role = "system"
	RoleSummary   Role = "summary"
	RoleTool      Role = "tool"
	RoleNote      Role = "note"
)

// Message represents a single chat message
type Message struct {
	Role      Role
	Content   string
	Thinking  string    `json:"thinking,omitempty"`
	Timestamp time.Time `json:"CreatedAt,omitempty"`
	// ToolCalls are the tool calls the model made in this turn (assistant
	// messages only). Each call is answered by a RoleTool message whose
	// ToolUseID matches the call's ID.
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// Tool-specific metadata
	ToolName    string // Name of the tool (for RoleTool messages)
	ToolUseID   string // Tool use ID (for RoleTool messages)
	ToolSuccess bool   // Whether tool execution succeeded
	// Vision content parts (user messages only). When non-nil the message
	// carries multimodal content; Content holds any accompanying text.
	ImageParts []ImagePart `json:"image_parts,omitempty"`
	// Audio content parts (user messages only), forwarded in flight and
	// never persisted (json:"-" keeps them out of file-mode session saves).
	AudioParts []AudioPart `json:"-"`
	// Transcripts of audio attachments on this message (user messages only).
	// The transcript text is also in Content so every model can read it.
	Transcripts []AudioTranscript `json:"transcripts,omitempty"`
}

func NewMessage(role Role, content string) Message {
	return Message{
		Role:      role,
		Content:   content,
		Timestamp: time.Now(),
	}
}

func NewUserMessage(content string) Message {
	return NewMessage(RoleUser, content)
}

func NewAssistantMessage(content string) Message {
	return NewMessage(RoleAssistant, content)
}

func NewSystemMessage(content string) Message {
	return NewMessage(RoleSystem, content)
}

func NewSummaryMessage(content string) Message {
	return NewMessage(RoleSummary, content)
}

func NewNoteMessage(content string) Message {
	return NewMessage(RoleNote, content)
}

func NewToolResultMessage(toolName, toolUseID, content string, success bool) Message {
	msg := NewMessage(RoleTool, content)
	msg.ToolName = toolName
	msg.ToolUseID = toolUseID
	msg.ToolSuccess = success
	return msg
}
