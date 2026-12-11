package chat

import "testing"

func TestForModel(t *testing.T) {
	sum, ok := ForModel(NewSummaryMessage("we fixed the parser"))
	if !ok || sum.Role != RoleUser || sum.Content != SummaryPrefix+"we fixed the parser" {
		t.Fatalf("summary: got %v %q %q", ok, sum.Role, sum.Content)
	}
	for _, notice := range []string{CompactedAutoNotice, CompactedManualNotice, CompactedTUINotice, ""} {
		if _, ok := ForModel(NewSummaryMessage(notice)); ok {
			t.Errorf("notice %q should not be sent", notice)
		}
	}
	if _, ok := ForModel(NewNoteMessage("fyi")); ok {
		t.Error("notes should not be sent")
	}
	user := NewUserMessage("hi")
	if got, ok := ForModel(user); !ok || got.Role != RoleUser || got.Content != "hi" {
		t.Errorf("user message changed: %v %+v", ok, got)
	}
}
