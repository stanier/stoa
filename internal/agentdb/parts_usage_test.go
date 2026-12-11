package agentdb

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/stanier/stoa/internal/chat"
)

// openTestDB opens and migrates the database named by STOA_TEST_AGENTDB_URL.
func openTestDB(t *testing.T) *DB {
	t.Helper()
	dsn := os.Getenv("STOA_TEST_AGENTDB_URL")
	if dsn == "" {
		t.Skip("STOA_TEST_AGENTDB_URL not set; skipping Postgres-backed test")
	}
	ctx := context.Background()
	if err := Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := CheckSchemaVersion(ctx, dsn); err != nil {
		t.Fatalf("schema version: %v", err)
	}
	db, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}

func TestMessages_PartsRoundTrip(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	id := "parts-" + uuid.NewString()
	if err := db.CreateSession(ctx, id, "u1", "", "test", ToolLimits{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteSession(ctx, id) })

	user := chat.NewUserMessage("what is this?")
	user.ImageParts = []chat.ImagePart{
		{URL: "data:image/png;base64,AAAA", AttachmentID: "abc.def", Name: "cat.png", MimeType: "image/png", Detail: "high"},
		{URL: "https://example.com/dog.jpg"},
		{URL: "data:image/jpeg;base64,BBBB", Name: "pasted.jpg"},
	}
	user.Transcripts = []chat.AudioTranscript{{Name: "note.m4a", MimeType: "audio/mp4", Seconds: 3.5, Transcript: "hello there"}}
	user.AudioParts = []chat.AudioPart{{Data: "UklGRg==", Format: "wav"}}
	msgs := []chat.Message{user, chat.NewAssistantMessage("a cat")}
	if err := db.InsertMessages(ctx, id, msgs, 0); err != nil {
		t.Fatal(err)
	}

	var raw string
	if err := db.pool.QueryRow(ctx, `SELECT parts::text FROM agentd_messages WHERE session_id=$1 AND seq=0`, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"base64", "AAAA", "BBBB", "UklGRg"} {
		if strings.Contains(raw, banned) {
			t.Fatalf("parts column holds inline data (%q): %s", banned, raw)
		}
	}

	got, err := db.GetMessages(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d messages", len(got))
	}
	ips := got[0].ImageParts
	if len(ips) != 3 {
		t.Fatalf("image parts: %+v", ips)
	}
	if ips[0].AttachmentID != "abc.def" || ips[0].URL != "" || ips[0].Name != "cat.png" || ips[0].Detail != "high" {
		t.Fatalf("upload ref: %+v", ips[0])
	}
	if ips[1].URL != "https://example.com/dog.jpg" {
		t.Fatalf("https image: %+v", ips[1])
	}
	if ips[2].URL != "" || ips[2].AttachmentID != "" || ips[2].Name != "pasted.jpg" {
		t.Fatalf("unkept image: %+v", ips[2])
	}
	if len(got[0].Transcripts) != 1 || got[0].Transcripts[0].Transcript != "hello there" || got[0].Transcripts[0].Seconds != 3.5 {
		t.Fatalf("transcripts: %+v", got[0].Transcripts)
	}
	if len(got[0].AudioParts) != 0 {
		t.Fatal("audio data came back from the database")
	}
	if len(got[1].ImageParts) != 0 || len(got[1].Transcripts) != 0 {
		t.Fatalf("assistant message gained parts: %+v", got[1])
	}
}

func TestUsageUnits_RecordBudgetAndSummary(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	user := "units-" + uuid.NewString()
	t.Cleanup(func() {
		_, _ = db.pool.Exec(ctx, `DELETE FROM token_usage WHERE user_id=$1`, user)
		_, _ = db.pool.Exec(ctx, `DELETE FROM usage_budgets WHERE user_id=$1`, user)
	})

	if ok, _, err := db.CheckUnitBudget(ctx, user, UnitAudioSecondsIn); !ok || err != nil {
		t.Fatalf("no budget should allow: %v %v", ok, err)
	}
	if err := db.RecordUsage(ctx, user, "s1", "gw", "whisper", UnitAudioSecondsIn, 40); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordUsage(ctx, user, "s1", "gw", "tts", UnitSpeechCharacters, 120); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordTokens(ctx, user, "s1", "gw", "m", 10, 5); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordUsage(ctx, user, "s1", "gw", "m", UnitTokens, 1); err == nil {
		t.Fatal("RecordUsage accepted tokens")
	}

	daily := 60.0
	if err := db.SetUnitBudget(ctx, user, UnitAudioSecondsIn, &daily, nil); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := db.CheckUnitBudget(ctx, user, UnitAudioSecondsIn); !ok || err != nil {
		t.Fatalf("40 of 60 should allow: %v %v", ok, err)
	}
	if err := db.RecordUsage(ctx, user, "s1", "gw", "whisper", UnitAudioSecondsIn, 25); err != nil {
		t.Fatal(err)
	}
	ok, reason, err := db.CheckUnitBudget(ctx, user, UnitAudioSecondsIn)
	if ok || err != nil || !strings.Contains(reason, "daily audio_seconds_in limit exceeded") {
		t.Fatalf("65 of 60 should refuse: %v %q %v", ok, reason, err)
	}
	if err := db.SetUnitBudget(ctx, user, "bogus", &daily, nil); err == nil {
		t.Fatal("unknown unit accepted")
	}

	sum, err := db.GetUsageSummary(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if sum.TodayInputTokens != 10 || sum.TodayOutputTokens != 5 {
		t.Fatalf("token sums changed by unit rows: %+v", sum)
	}
	if len(sum.Units) != 2 {
		t.Fatalf("units: %+v", sum.Units)
	}
	for _, u := range sum.Units {
		switch u.Unit {
		case UnitAudioSecondsIn:
			if u.Today != 65 || u.Month != 65 || u.DailyLimit == nil || *u.DailyLimit != 60 {
				t.Fatalf("audio in: %+v", u)
			}
		case UnitSpeechCharacters:
			if u.Today != 120 || u.DailyLimit != nil {
				t.Fatalf("speech chars: %+v", u)
			}
		default:
			t.Fatalf("unexpected unit %q", u.Unit)
		}
	}

	// Removing the limits removes the row.
	if err := db.SetUnitBudget(ctx, user, UnitAudioSecondsIn, nil, nil); err != nil {
		t.Fatal(err)
	}
	if ok, _, _ := db.CheckUnitBudget(ctx, user, UnitAudioSecondsIn); !ok {
		t.Fatal("budget still enforced after removal")
	}
}

// TestMigrations_DownAndUp rolls the last two migrations back and forward.
// It changes the schema under any other test using the same database, so it
// also needs STOA_TEST_AGENTDB_DOWN=1 (run it on its own).
func TestMigrations_DownAndUp(t *testing.T) {
	dsn := os.Getenv("STOA_TEST_AGENTDB_URL")
	if dsn == "" || os.Getenv("STOA_TEST_AGENTDB_DOWN") != "1" {
		t.Skip("set STOA_TEST_AGENTDB_URL and STOA_TEST_AGENTDB_DOWN=1 to run")
	}
	ctx := context.Background()
	if err := Migrate(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := MigrateDown(ctx, dsn); err != nil {
			t.Fatalf("down: %v", err)
		}
	}
	if err := Migrate(ctx, dsn); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if err := CheckSchemaVersion(ctx, dsn); err != nil {
		t.Fatal(err)
	}
}
