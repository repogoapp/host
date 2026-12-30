package main

import (
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
)

func BenchmarkHandoff(b *testing.B) {
	var in chatswitch.Input
	for i := 0; i < 10; i++ {
		r := chatswitch.Range{Agent: agent.KindCodex, Session: "a"}
		for j := 0; j < 50; j++ {
			r.Events = append(r.Events, agent.Event{Kind: agent.EventUserMessage, Text: "Please check the failing test."}, agent.Event{Kind: agent.EventText, Text: strings.Repeat("An example reply. ", 40)})
		}
		n := len(r.Events)
		r.End = &n
		if i == 9 {
			r.Session = "b"
		}
		in.Ranges = append(in.Ranges, r)
	}
	for _, mode := range []string{"fresh", "resume"} {
		if mode == "resume" {
			in.Resume = "a"
		}
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := chatswitch.BuildContext(in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
