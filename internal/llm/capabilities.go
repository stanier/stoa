package llm

import (
	"slices"
	"sort"
	"strings"

	"github.com/stanier/stoa/internal/config"
)

// Modalities and tasks form stoa's one capability vocabulary. The shape
// matches the "architecture" object llama.cpp and OpenRouter return from
// /v1/models, plus task flags for what a model can be asked to do.
const (
	ModalityText  = "text"
	ModalityImage = "image"
	ModalityAudio = "audio"
	ModalityVideo = "video"

	TaskChat            = "chat"
	TaskTranscription   = "transcription"
	TaskSpeech          = "speech"
	TaskRealtime        = "realtime"
	TaskImageGeneration = "image_generation"
	TaskImageEdit       = "image_edit"
	TaskToolUse         = "tool_use"
)

// ModelCapabilities is the capability record for one model.
type ModelCapabilities struct {
	InputModalities  []string `json:"input_modalities,omitempty"`
	OutputModalities []string `json:"output_modalities,omitempty"`
	Tasks            []string `json:"tasks,omitempty"`
}

// Empty reports whether nothing is known about the model.
func (c ModelCapabilities) Empty() bool {
	return len(c.InputModalities) == 0 && len(c.OutputModalities) == 0 && len(c.Tasks) == 0
}

// HasTask reports whether the record lists task.
func (c ModelCapabilities) HasTask(task string) bool {
	return slices.Contains(c.Tasks, task)
}

// DeriveTasks works out tasks from modalities: text in (or unknown input)
// and text out means chat, audio in with text out means transcription, audio out means speech, audio both ways
// means realtime, image out means image generation. toolUse adds tool_use.
func DeriveTasks(in, out []string, toolUse bool) []string {
	var tasks []string
	hasIn := func(m string) bool { return slices.Contains(in, m) }
	hasOut := func(m string) bool { return slices.Contains(out, m) }
	chat := hasOut(ModalityText) && (len(in) == 0 || hasIn(ModalityText))
	if chat {
		tasks = append(tasks, TaskChat)
	}
	if hasIn(ModalityAudio) && hasOut(ModalityText) {
		tasks = append(tasks, TaskTranscription)
	}
	if hasOut(ModalityAudio) {
		tasks = append(tasks, TaskSpeech)
	}
	if hasIn(ModalityAudio) && hasOut(ModalityAudio) {
		tasks = append(tasks, TaskRealtime)
	}
	if hasOut(ModalityImage) {
		tasks = append(tasks, TaskImageGeneration)
	}
	if toolUse && chat {
		tasks = append(tasks, TaskToolUse)
	}
	return NormalizeVocab(tasks)
}

// GuessCapabilities is the last-resort, name-based guess. It only knows the
// published audio models (see config.IsAudioModelName) and returns an empty
// record for everything else: unknown is not the same as text-only.
func GuessCapabilities(model string) ModelCapabilities {
	if !config.IsAudioModelName(model) {
		return ModelCapabilities{}
	}
	in := []string{ModalityAudio, ModalityText}
	out := []string{ModalityAudio, ModalityText}
	return ModelCapabilities{InputModalities: in, OutputModalities: out, Tasks: DeriveTasks(in, out, false)}
}

// NormalizeVocab lower-cases, trims, dedupes and sorts a vocabulary list.
func NormalizeVocab(vs []string) []string {
	if len(vs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(vs))
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		v = strings.ToLower(strings.TrimSpace(v))
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}
