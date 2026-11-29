package inferencegateway

import (
	"github.com/prometheus/client_golang/prometheus"
)

// gwMetrics holds Prometheus metric descriptors for inference-gateway.
type gwMetrics struct {
	completionsTotal   *prometheus.CounterVec
	inputTokens        *prometheus.CounterVec
	outputTokens       *prometheus.CounterVec
	upstreamTotal      *prometheus.CounterVec
	upstreamDuration   *prometheus.HistogramVec
	audioRequests      *prometheus.CounterVec
	audioSeconds       *prometheus.CounterVec
	speechCharacters   *prometheus.CounterVec
}

func newGWMetrics(reg prometheus.Registerer) *gwMetrics {
	m := &gwMetrics{
		completionsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "infgw",
			Name:      "completions_total",
			Help:      "Total LLM completion requests, by model and outcome.",
		}, []string{"model", "status"}),

		inputTokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "infgw",
			Name:      "input_tokens_total",
			Help:      "Cumulative input tokens consumed, by model.",
		}, []string{"model"}),

		outputTokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "infgw",
			Name:      "output_tokens_total",
			Help:      "Cumulative output tokens generated, by model.",
		}, []string{"model"}),

		upstreamTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "infgw",
			Name:      "upstream_requests_total",
			Help:      "Total requests forwarded to each upstream provider.",
		}, []string{"upstream", "status"}),

		upstreamDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "infgw",
			Name:      "upstream_duration_seconds",
			Help:      "Time from first upstream request to stream close, by upstream.",
			Buckets:   []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120},
		}, []string{"upstream"}),

		audioRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "infgw",
			Name:      "audio_requests_total",
			Help:      "Total speech requests, by task (transcription, speech, voices), model and outcome.",
		}, []string{"task", "model", "status"}),

		audioSeconds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "infgw",
			Name:      "audio_seconds_total",
			Help:      "Seconds of audio processed, by model and direction (in = transcribed, out = synthesized). Counted only when the duration is known.",
		}, []string{"model", "direction"}),

		speechCharacters: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "infgw",
			Name:      "speech_characters_total",
			Help:      "Characters of text sent for speech synthesis, by model.",
		}, []string{"model"}),
	}
	reg.MustRegister(
		m.completionsTotal,
		m.inputTokens,
		m.outputTokens,
		m.upstreamTotal,
		m.upstreamDuration,
		m.audioRequests,
		m.audioSeconds,
		m.speechCharacters,
	)
	return m
}
