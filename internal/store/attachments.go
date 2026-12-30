package store

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/files"
)

// Attachments is every file one chat names: those the user sent, and the
// images and videos the agent's replies show. Newest message first, in the
// order each message names them.
type Attachments struct {
	Files []ChatAttachment
	// Cwd is the folder a relative path starts from.
	Cwd        string
	Generation int64
}

// AttachmentFrom is who put a file in a chat.
type AttachmentFrom string

const (
	AttachmentFromUser  AttachmentFrom = "user"
	AttachmentFromAgent AttachmentFrom = "agent"
)

// AttachmentKind is how a gallery draws a file.
type AttachmentKind string

const (
	AttachmentImage AttachmentKind = "image"
	AttachmentVideo AttachmentKind = "video"
	AttachmentFile  AttachmentKind = "file"
)

// ChatAttachment is one file in a chat.
type ChatAttachment struct {
	// Index is the message it is in, to jump to.
	Index int            `json:"index"`
	From  AttachmentFrom `json:"from"`
	Kind  AttachmentKind `json:"kind"`
	// Name is the file's name as sent, or the reply's words for the picture.
	Name string `json:"name"`
	// Path is absolute on the environment, or an https URL.
	Path string `json:"path"`
	// Thumb is a small picture of it on the environment, absent when there is none.
	Thumb string `json:"thumb,omitempty"`
	// At is the message's time in Unix milliseconds, absent when unknown.
	At int64 `json:"at,omitempty"`
	// Size is in bytes, Width and Height in pixels as drawn; absent when unknown.
	Size   int64 `json:"size,omitempty"`
	Width  int   `json:"width,omitempty"`
	Height int   `json:"height,omitempty"`
}

// Web is a file on the web rather than on the environment.
func (a ChatAttachment) Web() bool { return strings.HasPrefix(a.Path, "https://") }

// Attachments reads each path as the chat wrote it, there or not.
func (s *Store) Attachments(id ChatID) (out Attachments, err error) {
	err = s.inRead(func(r reader) error {
		page, sid, err := header(r, id)
		if err != nil {
			return err
		}
		out = Attachments{Files: []ChatAttachment{}, Cwd: page.Cwd, Generation: page.Generation}
		rows, err := r.Query(`SELECT idx, kind, text, COALESCE(at, 0) FROM events
			WHERE sid = ? AND (kind = ? AND instr(text, '[@') > 0 OR kind = ? AND instr(text, '![') > 0)
			ORDER BY idx DESC`,
			sid, string(agent.EventUserMessage), string(agent.EventText))
		if err != nil {
			return fmt.Errorf("store: attachments: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var idx int
			var kind, text string
			var at int64
			if err := rows.Scan(&idx, &kind, &text, &at); err != nil {
				return fmt.Errorf("store: attachments: %w", err)
			}
			from, links := AttachmentFromAgent, []attachmentLink(nil)
			if kind == string(agent.EventUserMessage) {
				from = AttachmentFromUser
				_, links = splitAttachments(text)
			} else {
				links = replyMedia(text)
			}
			for _, l := range links {
				out.Files = append(out.Files, ChatAttachment{
					Index: idx, From: from, Kind: attachmentKind(l.path), Name: l.name, Path: l.path, At: at})
			}
		}
		return rows.Err()
	})
	return out, err
}

func attachmentKind(path string) AttachmentKind {
	if u, err := url.Parse(path); err == nil && u.Scheme == "https" {
		path = u.Path
	}
	switch {
	case files.IsImage(path):
		return AttachmentImage
	case files.IsVideo(path):
		return AttachmentVideo
	}
	return AttachmentFile
}

// replyMedia is the images and videos a reply shows as `![alt](path)`, which
// one inside code only writes about.
func replyMedia(text string) []attachmentLink {
	var out []attachmentLink
	fence := ""
	for line := range strings.Lines(text) {
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fence = trimmed[:len(trimmed)-len(strings.TrimLeft(trimmed, trimmed[:1]))]
			continue
		}
		for rest := line; ; {
			i := strings.IndexAny(rest, "`!")
			if i < 0 {
				break
			}
			rest = rest[i:]
			if rest[0] == '`' {
				rest = afterCodeSpan(rest)
				continue
			}
			alt, after, ok := strings.Cut(rest, "](")
			if !strings.HasPrefix(rest, "![") || !ok || strings.Contains(alt[2:], "![") {
				rest = rest[1:]
				continue
			}
			var path string
			path, rest = imageTarget(after)
			if attachmentKind(path) == AttachmentFile || strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "data:") {
				continue
			}
			name := strings.TrimSpace(alt[2:])
			if name == "" {
				name = filepath.Base(path)
			}
			out = append(out, attachmentLink{name: name, path: path})
		}
	}
	return out
}

// afterCodeSpan is what follows the code span s opens with, or its backticks
// when nothing closes them.
func afterCodeSpan(s string) string {
	body := strings.TrimLeft(s, "`")
	ticks := s[:len(s)-len(body)]
	for rest := body; ; {
		i := strings.Index(rest, ticks)
		if i < 0 {
			return body
		}
		after := strings.TrimLeft(rest[i:], "`")
		if len(rest)-i-len(after) == len(ticks) {
			return after
		}
		rest = after
	}
}

// imageTarget is the path an image's parentheses hold, without its title, and
// what follows them. `<…>` wraps a path with spaces.
func imageTarget(s string) (path, rest string) {
	if inner, ok := strings.CutPrefix(s, "<"); ok {
		if path, rest, ok = strings.Cut(inner, ">"); !ok {
			return "", s
		}
	} else {
		depth := 0
		end := strings.IndexFunc(s, func(r rune) bool {
			switch r {
			case '(':
				depth++
			case ')':
				depth--
			}
			return depth < 0 || r == ' ' || r == '\n'
		})
		if end < 0 {
			return "", ""
		}
		path, rest = s[:end], s[end:]
	}
	if strings.HasPrefix(path, "https://") {
		return path, rest
	}
	path = strings.TrimPrefix(path, "file://")
	if plain, err := url.PathUnescape(path); err == nil {
		path = plain
	}
	return path, rest
}
