package store

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/repogoapp/host/internal/agent"
)

func TestOutlineListsEveryPromptWithItsReplysEnd(t *testing.T) {
	db := newStore(t)
	syncChat(t, db, "a", "Release notes",
		reply("Before any prompt."),
		prompt("**Rename**\nthe drawer"), reply("Looking."),
		agent.Event{Kind: agent.EventToolCall, Tool: &agent.ToolCall{CallID: "c1", Name: "Bash"}},
		reply("Renamed it.\n\n<recap>The drawer is renamed.</recap>"),
		prompt("[@a.png](file:///tmp/a.png)"), reply("A screenshot."),
		prompt("thanks"))

	outline, err := db.Outline("claude:a")
	if err != nil {
		t.Fatal(err)
	}
	want := []OutlinePrompt{
		{Index: 1, Prompt: "Rename the drawer", Reply: "The drawer is renamed."},
		{Index: 5, Prompt: "", Reply: "A screenshot."},
		{Index: 7, Prompt: "thanks", Reply: ""},
	}
	if !slices.Equal(outline.Prompts, want) {
		t.Errorf("prompts = %+v, want %+v", outline.Prompts, want)
	}
	if page, err := db.Tail("claude:a", 1); err != nil || outline.Generation != page.Generation {
		t.Errorf("generation = %d, want the page's %d (%v)", outline.Generation, page.Generation, err)
	}
}

func TestOutlineKeepsEachPreviewShort(t *testing.T) {
	db := newStore(t)
	long := strings.Repeat("é🙂 ", 400)
	syncChat(t, db, "a", "Long", prompt(long), reply(long))

	outline, err := db.Outline("claude:a")
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{outline.Prompts[0].Prompt, outline.Prompts[0].Reply} {
		if n := utf8.RuneCountInString(text); n > outlineMaxChars+1 || !strings.HasSuffix(text, "…") {
			t.Errorf("%d characters, want at most %d and an ellipsis: %q", n, outlineMaxChars, text)
		}
	}
}

func TestOutlineOfAChatWithNoPromptsOrNoChat(t *testing.T) {
	db := newStore(t)
	syncChat(t, db, "a", "Empty")
	if outline, err := db.Outline("claude:a"); err != nil || outline.Prompts == nil || len(outline.Prompts) != 0 {
		t.Errorf("outline = %+v, %v; want an empty list", outline, err)
	}
	if _, err := db.Outline("claude:missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing chat: %v, want ErrNotFound", err)
	}
}
