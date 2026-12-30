package chat_test

import (
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testhost"
)

func TestAttachmentsKeepsWhatIsThereOnce(t *testing.T) {
	h := testhost.New(t)
	shot := filepath.Join(h.Root, "web", "shot.png")
	if err := os.MkdirAll(filepath.Dir(shot), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(shot)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, image.NewGray(image.Rect(0, 0, 30, 20))); err != nil {
		t.Fatal(err)
	}
	f.Close()
	readme := filepath.Join(h.Root, "readme.txt")
	for id, cwd := range map[string]string{"here": h.Root, "gone": filepath.Join(h.Root, "gone")} {
		if err := h.ChatDeps.Cache.Sync(session.Meta{Agent: agent.KindClaude, ID: id, Cwd: cwd, UpdatedAt: time.UnixMilli(1000), SizeBytes: 1}, []agent.Event{
			{Kind: agent.EventUserMessage, Text: "[@readme.txt](file://" + readme + ") [@old.png](file:///tmp/gone/old.png)"},
			{Kind: agent.EventText, Text: "![First](web/shot.png) ![Lost](lost.png)"},
			{Kind: agent.EventText, Text: "![Again](./web/shot.png)"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	names := func(id string) (out []string) {
		got, err := h.Config.Chats.Attachments(t.Context(), store.ChatID("claude:"+id), chat.AttachmentsQuery{Limit: 30})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range got.Files {
			out = append(out, f.Name)
			if f.Name == "Again" {
				read, err := h.Config.Files.Read(f.Thumb)
				if err != nil || len(read.Content) == 0 {
					t.Errorf("thumb %q reads %d bytes: %v", f.Thumb, len(read.Content), err)
				}
			}
			if f.Name == "Again" && (f.Width != 30 || f.Height != 20 || f.Size == 0 || filepath.Base(f.Path) != "shot.png" || !filepath.IsAbs(f.Path)) {
				t.Errorf("shot = %+v, want its size and full path", f)
			}
		}
		return out
	}
	if got := names("here"); !slices.Equal(got, []string{"Again", "readme.txt"}) {
		t.Errorf("files = %q", got)
	}
	if got := names("gone"); !slices.Equal(got, []string{"readme.txt"}) {
		t.Errorf("files with the project gone = %q", got)
	}
}

func TestAttachmentsPages(t *testing.T) {
	h := testhost.New(t)
	link := func(n int) string {
		path := filepath.Join(h.Root, fmt.Sprintf("%d.txt", n))
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("[@%d.txt](file://%s)", n, path)
	}
	user := func(text string) agent.Event { return agent.Event{Kind: agent.EventUserMessage, Text: text} }
	if err := h.ChatDeps.Cache.Sync(session.Meta{Agent: agent.KindClaude, ID: "a", Cwd: h.Root, UpdatedAt: time.UnixMilli(1000), SizeBytes: 1}, []agent.Event{
		user(link(1)),
		{Kind: agent.EventText, Text: "![Web](https://example.com/w.png)"},
		user(link(2) + link(3) + link(4)),
		user(link(5)),
		user(link(1) + link(6)), // 1 again: listed here, not with the first message
	}); err != nil {
		t.Fatal(err)
	}
	read := func(q chat.AttachmentsQuery) (pages [][]string, total int) {
		for {
			page, err := h.Config.Chats.Attachments(t.Context(), "claude:a", q)
			if err != nil {
				t.Fatal(err)
			}
			names := []string{}
			for _, f := range page.Files {
				names = append(names, f.Name)
			}
			pages = append(pages, names)
			if q.Before = page.Next; q.Before == 0 {
				return pages, page.Total
			}
		}
	}
	for _, c := range []struct {
		query chat.AttachmentsQuery
		want  string
		total int
	}{
		{chat.AttachmentsQuery{Limit: 30}, "[[1.txt 6.txt 5.txt 2.txt 3.txt 4.txt Web]]", 7},
		{chat.AttachmentsQuery{Limit: 2}, "[[1.txt 6.txt] [5.txt 2.txt 3.txt 4.txt] [Web]]", 7},
		{chat.AttachmentsQuery{Limit: 6, From: store.AttachmentFromUser}, "[[1.txt 6.txt 5.txt 2.txt 3.txt 4.txt]]", 6},
		{chat.AttachmentsQuery{Limit: 1, From: store.AttachmentFromAgent}, "[[Web]]", 1},
	} {
		pages, total := read(c.query)
		if got := fmt.Sprint(pages); got != c.want || total != c.total {
			t.Errorf("%+v = %s of %d, want %s of %d", c.query, got, total, c.want, c.total)
		}
	}
	if _, err := h.Config.Chats.Attachments(t.Context(), "claude:a", chat.AttachmentsQuery{From: "me", Limit: 1}); !errors.Is(err, errkind.ErrInvalid) {
		t.Errorf("from me = %v", err)
	}
}
