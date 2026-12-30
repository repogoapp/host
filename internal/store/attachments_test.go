package store

import (
	"errors"
	"slices"
	"testing"

	"github.com/repogoapp/host/internal/agent"
)

func TestAttachmentsListsBothSidesNewestFirst(t *testing.T) {
	db := newStore(t)
	first := prompt("look [@a.png](file:///tmp/1/a.png)\n[@notes.pdf](file:///tmp/1/notes.pdf)")
	first.At = 1000
	syncChat(t, db, "a", "Gallery",
		first, reply("See [@b.png](file:///tmp/b.png).\n\n![Before](shots/before.png)\n![](clip.mp4)"),
		prompt("![not mine](x.png) [docs](https://x.dev)"), reply("Right."),
		prompt("[@photo (1).png](file:///tmp/2/photo (1).png) [@Image 1](https://x.dev/v1.png)"))

	got, err := db.Attachments("claude:a")
	if err != nil {
		t.Fatal(err)
	}
	user, agentSide := AttachmentFromUser, AttachmentFromAgent
	want := []ChatAttachment{
		{Index: 4, From: user, Kind: AttachmentImage, Name: "photo (1).png", Path: "/tmp/2/photo (1).png"},
		{Index: 4, From: user, Kind: AttachmentImage, Name: "Image 1", Path: "https://x.dev/v1.png"},
		{Index: 1, From: agentSide, Kind: AttachmentImage, Name: "Before", Path: "shots/before.png"},
		{Index: 1, From: agentSide, Kind: AttachmentVideo, Name: "clip.mp4", Path: "clip.mp4"},
		{Index: 0, From: user, Kind: AttachmentImage, Name: "a.png", Path: "/tmp/1/a.png", At: 1000},
		{Index: 0, From: user, Kind: AttachmentFile, Name: "notes.pdf", Path: "/tmp/1/notes.pdf", At: 1000},
	}
	if !slices.Equal(got.Files, want) {
		t.Errorf("files = %+v, want %+v", got.Files, want)
	}
	if page, err := db.Tail("claude:a", 1); err != nil || got.Generation != page.Generation {
		t.Errorf("generation = %d, want the page's %d (%v)", got.Generation, page.Generation, err)
	}
}

func TestReplyMediaReadsWhatAReplyDraws(t *testing.T) {
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"![a](one.png) then ![b](two.jpg)", []string{"one.png", "two.jpg"}},
		{"![a](<my shots/one.png>) ![b](shot%20two.png)", []string{"my shots/one.png", "shot two.png"}},
		{`![a](one.png "A title") ![b](shot(1).png)`, []string{"one.png", "shot(1).png"}},
		{"![a](file:///tmp/one.png) ![b](https://x.dev/two.png?v=1)", []string{"/tmp/one.png", "https://x.dev/two.png?v=1"}},
		{"Write `![a](no.png)` or ``![`a`](no.png)`` but ` ![b](yes.png)", []string{"yes.png"}},
		{"```md\n![a](no.png)\n```\n![b](yes.png)", []string{"yes.png"}},
		{"````\n```\n![a](no.png)\n```\n````\n![b](yes.png)", []string{"yes.png"}},
		{"Done! [a](no.png) ![b](notes.txt) ![c](data:image/png;base64,AA) ![d](cut.png", nil},
	} {
		var got []string
		for _, l := range replyMedia(tc.text) {
			got = append(got, l.path)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%q: %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestAttachmentsOfAChatWithNoneOrNoChat(t *testing.T) {
	db := newStore(t)
	syncChat(t, db, "a", "Words", agent.Event{Kind: agent.EventUserMessage, Text: "hi"})
	if got, err := db.Attachments("claude:a"); err != nil || got.Files == nil || len(got.Files) != 0 {
		t.Errorf("attachments = %+v, %v; want an empty list", got, err)
	}
	if _, err := db.Attachments("claude:missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing chat: %v, want ErrNotFound", err)
	}
}
