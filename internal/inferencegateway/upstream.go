package inferencegateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
	"github.com/stanier/stoa/internal/logging"
)

// UpstreamConfig configures one upstream LLM provider.
type UpstreamConfig struct {
	Name             string `yaml:"name"`
	Dialect          string `yaml:"dialect"`            // "openai", "anthropic", or "gemini"
	APIURL           string `yaml:"api_url"`
	APIKey           string `yaml:"api_key"`            // literal key value
	APIKeyEnv        string `yaml:"api_key_env"`        // env var to read the key from
	APIKeyFile       string `yaml:"api_key_file"`       // file path containing the key (e.g. a mounted secret)
	DefaultModel     string `yaml:"default_model"`      // used when request model is empty
	DefaultMaxTokens int    `yaml:"default_max_tokens"` // used when request max_tokens is absent
	TLSSkipVerify    bool   `yaml:"tls_skip_verify"`    // skip TLS certificate verification (for self-signed certs)
	StaticModelsOnly bool   `yaml:"static_models_only"` // when true, skip ListModels — only explicitly configured routes are exposed
	// Audio holds speech settings and backend quirks. Only the openai dialect
	// serves audio; anthropic and gemini upstreams are never picked for it.
	Audio AudioConfig `yaml:"audio"`
}

// AudioConfig describes what an upstream's speech endpoints can do, so the
// gateway can fill the gaps and every caller sees OpenAI's behaviour. The
// zero value suits OpenAI itself; llama.cpp typically wants
//
//	audio:
//	  speech_formats: [wav, pcm]
//	  native_sample_rate: 24000
//	  voices: [default]
type AudioConfig struct {
	// Disabled keeps all audio traffic away from this upstream.
	Disabled bool `yaml:"disabled"`
	// SpeechFormats lists the response_format values the upstream can
	// produce for /audio/speech. Empty means any. The gateway converts
	// between wav and pcm itself; other formats outside the list are refused.
	SpeechFormats []string `yaml:"speech_formats"`
	// SpeechSSE is true when the upstream serves stream_format "sse" itself.
	// When false (the default) the gateway asks for raw audio and wraps it
	// as speech.audio.delta / speech.audio.done events.
	SpeechSSE bool `yaml:"speech_sse"`
	// TranscriptionStream is true when the upstream streams transcriptions
	// (stream=true). When false the gateway transcribes in one call and
	// emits the text as a single delta followed by done.
	TranscriptionStream bool `yaml:"transcription_stream"`
	// NativeSampleRate is the PCM sample rate of the upstream's speech
	// output (llama.cpp speaks at the model's own rate). Needed to wrap pcm
	// as wav and to count seconds of pcm output.
	NativeSampleRate int `yaml:"native_sample_rate"`
	// Voices is a static voice list, used when the upstream has no voice
	// listing endpoint (e.g. llama.cpp).
	Voices []string `yaml:"voices"`
	// VoiceAliases maps requested voice names to upstream ones, e.g.
	// {alloy: default}, so OpenAI clients work against local voices.
	VoiceAliases map[string]string `yaml:"voice_aliases"`
	// DefaultVoice is sent when a request names no voice.
	DefaultVoice string `yaml:"default_voice"`
}

// speechFormatSupported reports whether the upstream can produce format.
func (a AudioConfig) speechFormatSupported(format string) bool {
	if len(a.SpeechFormats) == 0 {
		return true
	}
	for _, f := range a.SpeechFormats {
		if strings.EqualFold(f, format) {
			return true
		}
	}
	return false
}

// mapVoice applies VoiceAliases and DefaultVoice.
func (a AudioConfig) mapVoice(voice string) string {
	if voice == "" {
		return a.DefaultVoice
	}
	if v, ok := a.VoiceAliases[voice]; ok {
		return v
	}
	return voice
}

// buildHTTPClient returns an *http.Client appropriate for this upstream.
// When TLSSkipVerify is false the caller should use http.DefaultClient.
func (c UpstreamConfig) buildHTTPClient() *http.Client {
	if !c.TLSSkipVerify {
		return nil // callers treat nil as "use SDK default"
	}
	logging.Warnf("inferencegateway: WARNING: TLS certificate verification disabled for upstream %q — do not use in production", c.Name)
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		},
	}
}

// resolveAPIKey returns the API key for an upstream config.
// Priority: literal api_key > api_key_file contents > api_key_env value.
func (c UpstreamConfig) resolveAPIKey() string {
	if c.APIKey != "" {
		return c.APIKey
	}
	if c.APIKeyFile != "" {
		if data, err := os.ReadFile(c.APIKeyFile); err == nil {
			return strings.TrimRight(string(data), "\r\n")
		}
	}
	if c.APIKeyEnv != "" {
		return os.Getenv(c.APIKeyEnv)
	}
	return ""
}

// RouteConfig maps a model name (or glob) to an upstream name.
type RouteConfig struct {
	Model        string   `yaml:"model"`         // exact match or glob
	Upstream     string   `yaml:"upstream"`      // upstream name
	StripImages  bool     `yaml:"strip_images"`  // drop image parts before forwarding (for text-only models)
	StripTools   bool     `yaml:"strip_tools"`   // drop tool definitions before forwarding (for models that reject tool use)
	Capabilities []string `yaml:"capabilities"`  // explicit capability list; derived from strip flags when absent
	// InputModalities / OutputModalities / Tasks override what the upstream
	// reports about the model (see llm.ModelCapabilities). Tasks are derived
	// from the modalities when absent.
	InputModalities  []string `yaml:"input_modalities"`
	OutputModalities []string `yaml:"output_modalities"`
	Tasks            []string `yaml:"tasks"`
	// TaskUpstreams sends one task for this model to a different upstream,
	// e.g. {transcription: speaches} while chat and speech stay on llama.cpp.
	TaskUpstreams map[string]string `yaml:"task_upstreams"`
}

// ModelCapabilities returns the route's explicit capability record, or an
// empty record when the route declares no modalities or tasks.
func (r RouteConfig) ModelCapabilities() llm.ModelCapabilities {
	in := llm.NormalizeVocab(r.InputModalities)
	out := llm.NormalizeVocab(r.OutputModalities)
	tasks := llm.NormalizeVocab(r.Tasks)
	if len(in) == 0 && len(out) == 0 && len(tasks) == 0 {
		return llm.ModelCapabilities{}
	}
	if len(tasks) == 0 {
		toolUse := false
		for _, c := range r.EffectiveCapabilities() {
			if c == "tool_use" {
				toolUse = true
			}
		}
		tasks = llm.DeriveTasks(in, out, toolUse)
	}
	return llm.ModelCapabilities{InputModalities: in, OutputModalities: out, Tasks: tasks}
}

// EffectiveCapabilities returns the model's capabilities for this route.
// If Capabilities is explicitly set, those are returned as-is.
// Otherwise the full default set is returned with entries removed for each
// active strip flag, so clients know what the model actually supports.
func (r RouteConfig) EffectiveCapabilities() []string {
	if len(r.Capabilities) > 0 {
		return r.Capabilities
	}
	caps := []string{"vision", "tool_use"}
	if r.StripImages {
		caps = removeString(caps, "vision")
	}
	if r.StripTools {
		caps = removeString(caps, "tool_use")
	}
	return caps
}

func removeString(ss []string, target string) []string {
	out := ss[:0:len(ss)]
	for _, s := range ss {
		if s != target {
			out = append(out, s)
		}
	}
	return out
}

// Upstream wraps an llm.Client with its config.
type Upstream struct {
	cfg    UpstreamConfig
	client llm.Client
}

// NewUpstream creates an Upstream from config by instantiating the appropriate SDK client.
func NewUpstream(cfg UpstreamConfig) (*Upstream, error) {
	maxTokens := cfg.DefaultMaxTokens
	if maxTokens == 0 {
		maxTokens = 4096
	}

	client, err := llm.NewClientFromParams(cfg.Dialect, cfg.resolveAPIKey(), cfg.APIURL, cfg.DefaultModel, maxTokens, cfg.buildHTTPClient())
	if err != nil {
		return nil, fmt.Errorf("upstream %q: %w", cfg.Name, err)
	}
	return &Upstream{cfg: cfg, client: client}, nil
}

// Name returns the upstream's configured name.
func (u *Upstream) Name() string { return u.cfg.Name }

// Supports reports whether this upstream can serve a speech task. Only
// clients that implement the matching optional llm interface qualify, and
// audio.disabled removes the upstream from all audio traffic.
func (u *Upstream) Supports(task string) bool {
	if u.cfg.Audio.Disabled {
		return task != llm.TaskTranscription && task != llm.TaskSpeech && task != taskChatAudio
	}
	switch task {
	case llm.TaskTranscription:
		_, ok := u.client.(llm.Transcriber)
		return ok
	case llm.TaskSpeech:
		_, ok := u.client.(llm.Synthesizer)
		return ok
	case taskChatAudio:
		return u.cfg.Dialect == "openai"
	}
	return true
}

// taskChatAudio is chat completions carrying input_audio parts.
const taskChatAudio = "chat_audio"

// Stream calls the upstream and returns a StreamChunk channel plus an
// UpstreamHeaders sink. The sink is populated (asynchronously, before the
// first chunk) with the HTTP response headers from the upstream — callers can
// use sink.Wait(ctx) to retrieve rate-limit and retry headers before writing
// their own response body.
func (u *Upstream) Stream(ctx context.Context, messages []chat.Message, tools []llm.Tool, model string, maxTokens *int, temperature, topP *float64, toolChoice json.RawMessage, thinkingEnabled *bool, thinkingBudget *int, anthropicBeta string, responseFormat json.RawMessage, extras *llm.Overrides) (<-chan llm.StreamChunk, *llm.UpstreamHeaders, error) {
	// Resolve model: use upstream default when not specified by the request.
	if model == "" {
		model = u.cfg.DefaultModel
	}

	// Build overrides from per-request parameters so they override the upstream's defaults.
	mt := u.cfg.DefaultMaxTokens
	if mt == 0 {
		mt = 4096
	}
	if maxTokens != nil {
		mt = *maxTokens
	}
	ov := &llm.Overrides{
		Model:                &model,
		MaxTokens:            &mt,
		Temperature:          temperature,
		TopP:                 topP,
		ToolChoice:           toolChoice,
		EnableThinking:       thinkingEnabled,
		ThinkingBudgetTokens: thinkingBudget,
		AnthropicBeta:        anthropicBeta,
		ResponseFormat:       responseFormat,
	}
	if extras != nil {
		if extras.AnthropicUserID != "" {
			ov.AnthropicUserID = extras.AnthropicUserID
		}
		if extras.Seed != nil {
			ov.Seed = extras.Seed
		}
		if extras.User != "" {
			ov.User = extras.User
		}
		if extras.LogitBias != nil {
			ov.LogitBias = extras.LogitBias
		}
		if extras.Logprobs != nil {
			ov.Logprobs = extras.Logprobs
		}
		if extras.TopLogprobs != nil {
			ov.TopLogprobs = extras.TopLogprobs
		}
		if extras.ParallelToolCalls != nil {
			ov.ParallelToolCalls = extras.ParallelToolCalls
		}
	}
	ctx = llm.WithOverrides(ctx, ov)

	// Attach a header sink so the LLM client can populate upstream response headers.
	headerSink := llm.NewUpstreamHeaders()
	ctx = llm.WithUpstreamHeaders(ctx, headerSink)

	ch, err := u.client.StreamMessage(ctx, messages, tools)
	if err != nil {
		return nil, nil, err
	}
	return ch, headerSink, nil
}

// ─── Router ────────────────────────────────────────────────────────────────

// Router maps inbound model names to upstreams.
type Router struct {
	upstreams  map[string]*Upstream
	routes     []RouteConfig
	fallback   *Upstream // first upstream registered
	mu         sync.RWMutex
	modelIndex map[string]string // model ID → upstream name, populated by ListModels
}

// NewRouter creates a Router from the upstream and route configs.
func NewRouter(upstreamCfgs []UpstreamConfig, routes []RouteConfig) (*Router, error) {
	r := &Router{
		upstreams:  make(map[string]*Upstream),
		routes:     routes,
		modelIndex: make(map[string]string),
	}
	for _, uc := range upstreamCfgs {
		up, err := NewUpstream(uc)
		if err != nil {
			return nil, err
		}
		r.upstreams[uc.Name] = up
		if r.fallback == nil {
			r.fallback = up
		}
	}
	if r.fallback == nil {
		return nil, fmt.Errorf("no upstreams configured")
	}
	return r, nil
}

// Resolve returns the upstream for the given model name.
// Checks explicit routes first, then the dynamic model index built from
// ListModels responses, then falls back to the first upstream.
func (r *Router) Resolve(model string) *Upstream {
	for _, route := range r.routes {
		matched, err := filepath.Match(route.Model, model)
		if err != nil {
			continue // malformed pattern — skip
		}
		if matched {
			if up, ok := r.upstreams[route.Upstream]; ok {
				logging.Infof("infgw: route model=%q → upstream=%q (explicit route)", model, up.Name())
				return up
			}
			logging.Warnf("infgw: route pattern %q matched model %q but upstream %q not registered", route.Model, model, route.Upstream)
		}
	}
	r.mu.RLock()
	upstreamName := r.modelIndex[model]
	r.mu.RUnlock()
	if upstreamName != "" {
		if up, ok := r.upstreams[upstreamName]; ok {
			logging.Infof("infgw: route model=%q → upstream=%q (model index)", model, up.Name())
			return up
		}
	}
	logging.Infof("infgw: route model=%q → upstream=%q (fallback)", model, r.fallback.Name())
	return r.fallback
}

// RouteFor returns the RouteConfig that matched model and true, or a zero
// RouteConfig and false if no explicit route matched (fallback upstream applies).
func (r *Router) RouteFor(model string) (RouteConfig, bool) {
	for _, route := range r.routes {
		matched, err := filepath.Match(route.Model, model)
		if err != nil {
			continue
		}
		if matched {
			return route, true
		}
	}
	return RouteConfig{}, false
}

// upstreamNames returns the registered upstream names, sorted.
func (r *Router) upstreamNames() []string {
	names := make([]string, 0, len(r.upstreams))
	for name := range r.upstreams {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// IndexModels records model → upstreamName mappings discovered via ListModels.
// Existing explicit route entries are not overwritten at resolution time.
func (r *Router) IndexModels(upstreamName string, models []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range models {
		r.modelIndex[m] = upstreamName
	}
}

// ResolveTask returns the upstream for one task of a model: the route's
// task_upstreams entry when present, otherwise the usual resolution.
func (r *Router) ResolveTask(model, task string) *Upstream {
	if route, ok := r.RouteFor(model); ok {
		if name := route.TaskUpstreams[task]; name != "" {
			if up, ok := r.upstreams[name]; ok {
				logging.Infof("infgw: route model=%q task=%q → upstream=%q (task route)", model, task, name)
				return up
			}
			logging.Warnf("infgw: task route %q for model %q names unknown upstream %q", task, model, name)
		}
	}
	return r.Resolve(model)
}

// ResolveTaskChain is ResolveChain for one task: the task's primary upstream,
// then the fallback chain, keeping only upstreams that support the task.
func (r *Router) ResolveTaskChain(model, task string, fallbackChain []string) []*Upstream {
	primary := r.ResolveTask(model, task)
	seen := map[string]bool{}
	var chain []*Upstream
	add := func(up *Upstream) {
		if up == nil || seen[up.cfg.Name] {
			return
		}
		seen[up.cfg.Name] = true
		if up.Supports(task) {
			chain = append(chain, up)
		}
	}
	add(primary)
	for _, name := range fallbackChain {
		add(r.upstreams[name])
	}
	return chain
}

// ResolveChain returns the primary upstream for model followed by any additional
// upstreams named in fallbackChain (in order, deduped). When fallbackChain is
// empty only the primary upstream is returned.
func (r *Router) ResolveChain(model string, fallbackChain []string) []*Upstream {
	primary := r.Resolve(model)
	if len(fallbackChain) == 0 {
		return []*Upstream{primary}
	}
	seen := map[string]bool{primary.cfg.Name: true}
	chain := []*Upstream{primary}
	for _, name := range fallbackChain {
		if seen[name] {
			continue
		}
		if up, ok := r.upstreams[name]; ok {
			chain = append(chain, up)
			seen[name] = true
		}
	}
	return chain
}
