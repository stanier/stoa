# Speech on the inference gateway

The inference gateway serves OpenAI's speech API next to chat, so any
OpenAI client can transcribe and synthesize through stoa with a
`stoa-infgw_*` key. Keys, per-user rate limits, CORS, metrics and the text
hooks (including the PII filter) apply exactly as they do for chat.

| Endpoint | Shape | Streaming |
|---|---|---|
| `POST /v1/audio/transcriptions` | OpenAI multipart: `file`, `model`, `prompt`, `language`, `temperature`, `response_format` (`json`, `text`, `verbose_json`, `srt`, `vtt`) | `stream=true`: SSE `transcript.text.delta` / `transcript.text.done` (json and text only) |
| `POST /v1/audio/speech` | OpenAI JSON: `model`, `input` (4096 chars max), `voice` (name or `{"id"}`), `instructions`, `response_format`, `speed` | `stream_format: "audio"` (chunked) or `"sse"` (`speech.audio.delta` / `speech.audio.done`) |
| `GET /v1/audio/voices[?model=]` | `{"voices": [{"id", "name", "model"}]}` | n/a |
| `POST /v1/chat/completions` | `{"type": "input_audio", "input_audio": {"data", "format"}}` parts in user messages | as chat |

`/v1/audio/translations` is not served (OpenAI is retiring it). The
Anthropic and Gemini dialect endpoints still reject audio.

## Backends

Only `openai`-dialect upstreams serve audio; that covers OpenAI, llama.cpp,
vLLM, LocalAI, Speaches, Kokoro-FastAPI and whisper.cpp. Differences between
them are settings on the upstream, not new dialects:

```yaml
upstreams:
  - name: llama
    dialect: openai
    api_url: http://llama:8080/v1
    audio:
      speech_formats: [wav, pcm]   # formats the backend can produce (empty = any)
      native_sample_rate: 24000    # its PCM rate: needed to wrap pcm as wav and count seconds
      voices: [default]            # static list when the backend has no /audio/voices
      voice_aliases: {alloy: default}
      default_voice: default
      speech_sse: false            # true if the backend serves stream_format "sse" itself
      transcription_stream: false  # true if the backend streams transcriptions
      # disabled: true             # keep all audio away from this upstream
```

What the gateway fills in:

- **wav and pcm.** A backend with only pcm can serve wav (the gateway adds a
  header) and one with only wav can serve pcm (the gateway strips it). The
  response carries `x-audio-sample-rate` when known. pcm is 16-bit mono at
  the backend's rate, not always OpenAI's 24 kHz.
- **Other formats** outside `speech_formats` (mp3, opus, aac, flac) are
  refused with a 400 naming what is available. There is no transcoder yet.
- **SSE.** Without `speech_sse` the gateway asks for raw audio and wraps it
  as `speech.audio.delta` events. Without `transcription_stream` it
  transcribes in one call and sends one delta and the done event.
- **Voices.** `voice_aliases` map OpenAI names to local voices and are
  listed by `/v1/audio/voices` beside the real ones.

## Routing

Routing is the usual model glob. A route can send one task elsewhere with
`task_upstreams`, e.g. transcription to Speaches while speech stays on
llama.cpp. Fallback uses `gateway.fallback_chain`, skipping upstreams that
cannot serve the task (non-openai dialects, `audio.disabled`). Chat with
`input_audio` is never sent to an upstream that would drop the audio: the
request fails with 400 instead.

## Capabilities

`/v1/models` adds a capability record to each model when anything is known:

```json
{"id": "LFM3-Audio-2B",
 "architecture": {"input_modalities": ["audio", "text"], "output_modalities": ["audio", "text"]},
 "tasks": ["chat", "realtime", "speech", "transcription"]}
```

Sources, first match wins: the route's `input_modalities`,
`output_modalities` and `tasks`; then the `architecture` object the upstream
reports (llama.cpp, OpenRouter); then a name guess for LFM*-Omni and
LFM*-Audio. Tasks are derived from the modalities when not set. Models with
nothing known have no `architecture` or `tasks` (unknown is not text-only).
The older `capabilities` list is unchanged.

## Metrics

- `infgw_audio_requests_total{task,model,status}` (task: transcription, speech, voices)
- `infgw_audio_seconds_total{model,direction}`: `in` from the reported
  duration or a WAV upload's length, `out` from WAV or pcm output when the
  rate is known
- `infgw_speech_characters_total{model}`

Upstream request counts and durations land in the existing
`infgw_upstream_*` series.

## Hooks, privacy and retention

- Raw audio is held in memory for the call only and never stored.
  `chat.Message.AudioParts` is excluded from JSON so session saves cannot
  keep it.
- Text to be spoken passes through the pre-request hooks (`task: "speech"`
  in the webhook payload), so the PII filter can anonymize it before it
  reaches the backend.
- Transcripts pass through the response-transform and post-response hooks
  (`task: "transcription"`). With a response-transform hook configured,
  streamed transcripts are buffered and sent once transformed.
- **The audio itself is not filtered.** An audio PII pipeline is a parked
  follow-up. `Hooks.PreAudio` is the seam for it: it sees every piece of
  audio (transcription uploads and chat `input_audio`) and the upstream it
  is going to, and can block the request. Nothing registers one yet.

## Not done yet

- Realtime (`/v1/realtime`) through the gateway; agentd's voice socket still
  dials llama.cpp directly.
- agentd and the web app using these endpoints (dictation, read-aloud,
  voice picker, audio attachments), usage units in agentd's budgets, and
  typed message parts with audio stored as transcripts.
- Reading voices from llama.cpp's `/props`; configure `voices` instead.
- Transcoding to compressed formats.
