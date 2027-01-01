package agent

import (
	"bytes"
	"log/slog"
	"reflect"
	"strings"
	"testing"
)

func TestTimeStream(t *testing.T) {
	got := timeStream([]Event{
		{Kind: EventTurnStarted, At: 1000},
		{Kind: EventReasoning, At: 1200, Text: "hmm"},
		{Kind: EventText, At: 1500, Text: "Hello "},
		{Kind: EventText, At: 1510, Text: "wörld"},
		{Kind: EventText, At: 2010, Text: "again"},
		{Kind: EventToolCall, At: 2100},
		{Kind: EventText, At: 9000, Text: "done"},
		{Kind: EventTurnFinished, At: 9100},
	})
	want := streamTiming{
		Chunks: [][3]int64{{200, 3, 1}, {500, 6, 0}, {510, 5, 0}, {1010, 5, 0}, {8000, 4, 0}},
		Chars:  20, FirstMs: 500, MostAtOnce: 11, LongestPauseMs: 500,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("timeStream = %+v, want %+v", got, want)
	}
}

func TestStreamTimingIsLoggedAtDebugOnlyAndNeverTheText(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo} {
		var out bytes.Buffer
		m := NewManager(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: level})), Hooks{})
		ended := &turn{ctx: t.Context(), status: TurnStatus{TurnID: "t1"}}
		ended.events = []Event{{Kind: EventTurnStarted, At: 1}, {Kind: EventText, At: 5, Text: "a private reply"}}
		m.logStream(ended)
		if logged := strings.Contains(out.String(), "turn timing"); logged != (level == slog.LevelDebug) {
			t.Errorf("at %v logged = %v", level, logged)
		}
		if strings.Contains(out.String(), "private") {
			t.Errorf("the log holds the reply: %s", out.String())
		}
	}
}
