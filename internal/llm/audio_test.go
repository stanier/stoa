package llm

import (
	"strings"
	"testing"
)

func TestParseVoiceList(t *testing.T) {
	cases := map[string][]string{
		`{"voices":["af_bella","am_adam"]}`:                       {"af_bella", "am_adam"},
		`{"voices":[{"id":"v1","name":"One"},{"voice_id":"v2"}]}`: {"v1", "v2"},
		`["a",{"name":"b"}]`:                                      {"a", "b"},
		`{"data":[{"id":"x","model":"tts"}]}`:                     {"x"},
		`{"voices":[]}`:                                           {},
	}
	for in, want := range cases {
		got, err := ParseVoiceList([]byte(in))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		ids := make([]string, len(got))
		for i, v := range got {
			ids[i] = v.ID
		}
		if strings.Join(ids, ",") != strings.Join(want, ",") {
			t.Errorf("%s: got %v want %v", in, ids, want)
		}
	}
	if _, err := ParseVoiceList([]byte(`"nope"`)); err == nil {
		t.Error("expected error for a bare string")
	}
}

func TestReadSSE(t *testing.T) {
	in := "event: x\ndata: {\"a\":1}\n\ndata: line1\ndata: line2\n\ndata: [DONE]\n\ndata: after\n\n"
	var got []string
	if err := readSSE(strings.NewReader(in), func(d []byte) bool { got = append(got, string(d)); return true }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != `{"a":1}` || got[1] != "line1\nline2" {
		t.Fatalf("got %q", got)
	}
}

func TestModalitiesFromModelJSON(t *testing.T) {
	in, out := modalitiesFromModelJSON(`{"id":"m","architecture":{"input_modalities":["text","audio"],"output_modalities":["audio"]}}`)
	if strings.Join(in, ",") != "text,audio" || strings.Join(out, ",") != "audio" {
		t.Errorf("got %v %v", in, out)
	}
	if in, out := modalitiesFromModelJSON(`{"id":"m"}`); in != nil || out != nil {
		t.Errorf("expected nil, got %v %v", in, out)
	}
}

func TestDeriveTasks(t *testing.T) {
	cases := []struct {
		in, out []string
		tool    bool
		want    string
	}{
		{[]string{"text", "image"}, []string{"text"}, true, "chat,tool_use"},
		{[]string{"audio"}, []string{"text"}, true, "transcription"},
		{[]string{"text"}, []string{"audio"}, false, "speech"},
		{[]string{"text", "audio"}, []string{"text", "audio"}, false, "chat,realtime,speech,transcription"},
		{nil, []string{"text"}, false, "chat"},
		{[]string{"text"}, []string{"image"}, false, "image_generation"},
	}
	for _, c := range cases {
		if got := strings.Join(DeriveTasks(c.in, c.out, c.tool), ","); got != c.want {
			t.Errorf("DeriveTasks(%v, %v) = %q, want %q", c.in, c.out, got, c.want)
		}
	}
	if g := GuessCapabilities("LFM3-Omni-2B-GGUF"); !g.HasTask(TaskRealtime) {
		t.Errorf("guess for LFM3-Omni = %+v", g)
	}
	if !GuessCapabilities("gpt-4o").Empty() {
		t.Error("unknown model should guess nothing")
	}
}

func TestAudioHTTPErrorRetryable(t *testing.T) {
	err := &AudioHTTPError{StatusCode: 503, Body: `{"error":{"message":"loading model"}}`}
	if err.Error() != "upstream status 503: loading model" {
		t.Errorf("message = %q", err.Error())
	}
	if !IsRetryable(err) {
		t.Error("503 should be retryable")
	}
	if IsRetryable(&AudioHTTPError{StatusCode: 400, Body: "bad"}) {
		t.Error("400 should not be retryable")
	}
}
