package config

// SpeechConfig tells agentd which models to use for speech. Calls go through
// the named provider (normally the inference gateway) with the user's own
// stoa-infgw_* key, so the gateway's limits, metrics and hooks apply.
//
//	speech:
//	  provider: inference-gateway
//	  transcription_model: whisper-large-v3
//	  speech_model: kokoro
//	  default_voice: af_heart
type SpeechConfig struct {
	// Provider names an entry in llm.providers; empty means the default one.
	Provider string `mapstructure:"provider"`
	// TranscriptionModel turns audio attachments and dictation into text.
	// Empty disables transcription.
	TranscriptionModel string `mapstructure:"transcription_model"`
	// SpeechModel reads replies aloud. Empty disables text-to-speech.
	SpeechModel string `mapstructure:"speech_model"`
	// DefaultVoice is used when a speech request names none.
	DefaultVoice string `mapstructure:"default_voice"`
	// Voices is a fallback voice list for upstreams with no voice listing.
	Voices []string `mapstructure:"voices"`
}
