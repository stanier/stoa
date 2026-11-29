package inferencegateway

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strings"

	"github.com/stanier/stoa/internal/chat"
)

// Small audio helpers: enough WAV handling to convert between wav and pcm
// and to count seconds, without pulling in an audio library. Transcoding to
// compressed formats (mp3, opus, ...) is not done here.

// speechMIME maps an OpenAI speech response_format to its Content-Type.
var speechMIME = map[string]string{
	"mp3":  "audio/mpeg",
	"opus": "audio/ogg",
	"aac":  "audio/aac",
	"flac": "audio/flac",
	"wav":  "audio/wav",
	"pcm":  "audio/pcm",
}

// wavInfo is the format of a PCM WAV stream.
type wavInfo struct {
	SampleRate    int
	Channels      int
	BitsPerSample int
}

func (w wavInfo) bytesPerSecond() int {
	return w.SampleRate * w.Channels * w.BitsPerSample / 8
}

// seconds converts a byte count of PCM data to seconds; 0 when unknown.
func (w wavInfo) seconds(n int64) float64 {
	bps := w.bytesPerSecond()
	if bps <= 0 {
		return 0
	}
	return float64(n) / float64(bps)
}

// wavHeader returns a 44-byte PCM WAV header. With streaming true the size
// fields are set to the maximum, which players treat as "until the stream ends".
func wavHeader(info wavInfo, dataLen uint32, streaming bool) []byte {
	if streaming {
		dataLen = math.MaxUint32 - 36
	}
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, dataLen+36)
	b.WriteString("WAVEfmt ")
	_ = binary.Write(&b, binary.LittleEndian, uint32(16))
	_ = binary.Write(&b, binary.LittleEndian, uint16(1)) // PCM
	_ = binary.Write(&b, binary.LittleEndian, uint16(info.Channels))
	_ = binary.Write(&b, binary.LittleEndian, uint32(info.SampleRate))
	_ = binary.Write(&b, binary.LittleEndian, uint32(info.bytesPerSecond()))
	_ = binary.Write(&b, binary.LittleEndian, uint16(info.Channels*info.BitsPerSample/8))
	_ = binary.Write(&b, binary.LittleEndian, uint16(info.BitsPerSample))
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, dataLen)
	return b.Bytes()
}

// readWAVHeader reads RIFF chunks from r up to the start of the "data"
// chunk and returns the format and the declared data length (which may be
// a placeholder for streamed WAV). r is left positioned at the first sample.
func readWAVHeader(r io.Reader) (wavInfo, uint32, error) {
	var hdr [12]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return wavInfo{}, 0, fmt.Errorf("wav: %w", err)
	}
	if string(hdr[0:4]) != "RIFF" || string(hdr[8:12]) != "WAVE" {
		return wavInfo{}, 0, fmt.Errorf("wav: not a RIFF/WAVE stream")
	}
	var info wavInfo
	for range 64 {
		var ch [8]byte
		if _, err := io.ReadFull(r, ch[:]); err != nil {
			return wavInfo{}, 0, fmt.Errorf("wav: %w", err)
		}
		id := string(ch[0:4])
		size := binary.LittleEndian.Uint32(ch[4:8])
		switch id {
		case "fmt ":
			if size < 16 || size > 1<<16 {
				return wavInfo{}, 0, fmt.Errorf("wav: bad fmt chunk")
			}
			buf := make([]byte, size+size%2)
			if _, err := io.ReadFull(r, buf); err != nil {
				return wavInfo{}, 0, fmt.Errorf("wav: %w", err)
			}
			info.Channels = int(binary.LittleEndian.Uint16(buf[2:4]))
			info.SampleRate = int(binary.LittleEndian.Uint32(buf[4:8]))
			info.BitsPerSample = int(binary.LittleEndian.Uint16(buf[14:16]))
		case "data":
			if info.SampleRate == 0 {
				return wavInfo{}, 0, fmt.Errorf("wav: data before fmt")
			}
			return info, size, nil
		default:
			if size > 1<<20 {
				return wavInfo{}, 0, fmt.Errorf("wav: oversized %q chunk", id)
			}
			if _, err := io.CopyN(io.Discard, r, int64(size+size%2)); err != nil {
				return wavInfo{}, 0, fmt.Errorf("wav: %w", err)
			}
		}
	}
	return wavInfo{}, 0, fmt.Errorf("wav: no data chunk")
}

// wavSeconds returns the duration of a complete in-memory WAV file, or 0.
func wavSeconds(data []byte) float64 {
	r := bytes.NewReader(data)
	info, n, err := readWAVHeader(r)
	if err != nil {
		return 0
	}
	avail := int64(r.Len()) // bytes after the data chunk header
	if int64(n) > avail || n == 0 {
		return info.seconds(avail)
	}
	return info.seconds(int64(n))
}

// audioFormatFromName guesses a format ("wav", "mp3", ...) from a filename.
func audioFormatFromName(name string) string {
	return strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
}

// audioHookParts decodes the input_audio parts of messages for PreAudio hooks.
func audioHookParts(messages []chat.Message) []AudioHookPart {
	var parts []AudioHookPart
	for _, m := range messages {
		for _, ap := range m.AudioParts {
			data, err := base64.StdEncoding.DecodeString(ap.Data)
			if err != nil {
				continue
			}
			parts = append(parts, AudioHookPart{Data: data, Format: ap.Format})
		}
	}
	return parts
}

// formatSRT and formatVTT render transcript segments as subtitles. With no
// segments the whole text becomes one cue spanning duration.
type subtitleCue struct {
	Start, End float64
	Text       string
}

func subtitleTime(sec float64, sep string) string {
	if sec < 0 {
		sec = 0
	}
	ms := int64(math.Round(sec * 1000))
	h := ms / 3600000
	m := (ms / 60000) % 60
	s := (ms / 1000) % 60
	return fmt.Sprintf("%02d:%02d:%02d%s%03d", h, m, s, sep, ms%1000)
}

func formatSRT(cues []subtitleCue) string {
	var b strings.Builder
	for i, c := range cues {
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n\n", i+1, subtitleTime(c.Start, ","), subtitleTime(c.End, ","), strings.TrimSpace(c.Text))
	}
	return b.String()
}

func formatVTT(cues []subtitleCue) string {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	for _, c := range cues {
		fmt.Fprintf(&b, "%s --> %s\n%s\n\n", subtitleTime(c.Start, "."), subtitleTime(c.End, "."), strings.TrimSpace(c.Text))
	}
	return b.String()
}
