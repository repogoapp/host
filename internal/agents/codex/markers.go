package codex

import "strings"

// Codex writes remark directives that only its own app draws: whole lines
// such as `::browser-complete{title="…"}` or `::inbox-item{…}`, and inline
// `:codex-followup[label]{prompt="…"}` suggestions. The chat drops the lines
// and keeps a follow-up's label as text. `:codex-file-citation{…}` stays: the
// apps draw it as a file link.

const (
	followUpOpening = ":codex-followup["
	// markerHoldLimit caps how much text waits on a marker that never closes.
	markerHoldLimit = 4096
)

// cleanCodexText is a whole message without Codex's markers.
func cleanCodexText(text string) string {
	var f markerFilter
	return strings.TrimSpace(f.push(text) + f.flush())
}

// markerFilter removes Codex's markers from one message as it streams. It
// holds back only what might still become a marker: a line that so far
// reads as one, or an unfinished follow-up.
type markerFilter struct {
	pending string // unsent text, all within the current line
	plain   bool   // the current line is sent as it comes: it isn't a marker line
	head    string // the current line's start, to find code fences
	fenced  bool   // inside a ``` or ~~~ code block, where markers are text
}

// push takes the next delta and answers the text that can be shown now.
func (f *markerFilter) push(delta string) string {
	// The heads of the lines this delta ends, in order.
	parts := strings.Split(delta, "\n")
	f.head = lineHead(f.head + parts[0])
	heads := make([]string, 0, len(parts)-1)
	for _, part := range parts[1:] {
		heads = append(heads, f.head)
		f.head = lineHead(part)
	}

	f.pending += delta
	var out strings.Builder
	for _, head := range heads {
		nl := strings.IndexByte(f.pending, '\n')
		line := f.pending[:nl]
		f.pending = f.pending[nl+1:]
		if f.plain || f.fenced || !isCodexDirective(strings.TrimSpace(line)) {
			f.writeLine(&out, line, true)
			out.WriteByte('\n')
		}
		f.endLine(head)
	}
	if f.pending == "" {
		return out.String()
	}
	if !f.plain {
		if !f.fenced && mayBeDirectiveLine(f.pending) {
			return out.String()
		}
		f.plain = true
	}
	f.pending = f.writeLine(&out, f.pending, false)
	return out.String()
}

// flush ends the message: whatever is held is either a marker or text.
func (f *markerFilter) flush() string {
	rest := f.pending
	f.pending = ""
	if rest == "" || (!f.plain && !f.fenced && isCodexDirective(strings.TrimSpace(rest))) {
		return ""
	}
	var out strings.Builder
	f.writeLine(&out, rest, true)
	return out.String()
}

// writeLine sends a line's text with its follow-ups as labels, answering
// what of an unfinished line must wait: an unfinished follow-up.
func (f *markerFilter) writeLine(out *strings.Builder, text string, final bool) (held string) {
	if f.fenced {
		out.WriteString(text)
		return ""
	}
	shown, held := replaceFollowUps(text, final)
	out.WriteString(shown)
	return held
}

// lineHead keeps a line's first characters, enough to see a code fence.
func lineHead(text string) string {
	text = strings.TrimLeft(text, " \t")
	return text[:min(len(text), 3)]
}

// endLine closes a line that began with head.
func (f *markerFilter) endLine(head string) {
	if head == "```" || head == "~~~" {
		f.fenced = !f.fenced
	}
	f.plain = false
}

// mayBeDirectiveLine reports an unfinished line that could still end as a
// whole `::name{…}` line.
func mayBeDirectiveLine(line string) bool {
	if len(line) > markerHoldLimit {
		return false
	}
	text := strings.TrimLeft(line, " \t")
	if text == "" || text == ":" {
		return true
	}
	rest, ok := strings.CutPrefix(text, "::")
	if !ok {
		return false
	}
	name, _, braced := strings.Cut(rest, "{")
	if braced && name == "" {
		return false
	}
	return isDirectiveName(name)
}

// isCodexDirective reports a line that is one whole `::name{…}` directive.
func isCodexDirective(line string) bool {
	rest, ok := strings.CutPrefix(line, "::")
	if !ok || !strings.HasSuffix(line, "}") {
		return false
	}
	name, _, ok := strings.Cut(rest, "{")
	return ok && name != "" && isDirectiveName(name)
}

func isDirectiveName(name string) bool {
	for _, r := range name {
		if (r < 'a' || r > 'z') && r != '-' {
			return false
		}
	}
	return true
}

// replaceFollowUps swaps each `:codex-followup[label]{…}` for its label. An
// unfinished one at the end, or the start of one, comes back as held unless
// the text is final.
func replaceFollowUps(text string, final bool) (shown, held string) {
	var out strings.Builder
	for {
		at := strings.Index(text, followUpOpening)
		if at < 0 {
			if !final {
				if cut := partialOpening(text); cut >= 0 {
					out.WriteString(text[:cut])
					return out.String(), text[cut:]
				}
			}
			out.WriteString(text)
			return out.String(), ""
		}
		out.WriteString(text[:at])
		label, end, state := parseFollowUp(text[at:])
		switch {
		case state == followUpDone:
			out.WriteString(label)
			text = text[at+end:]
		case state == followUpOpen && !final && len(text)-at <= markerHoldLimit:
			return out.String(), text[at:]
		default:
			out.WriteByte(':')
			text = text[at+1:]
		}
	}
}

// partialOpening is where text ends with the start of a follow-up's opening,
// or -1.
func partialOpening(text string) int {
	for n := min(len(followUpOpening)-1, len(text)); n > 0; n-- {
		if strings.HasSuffix(text, followUpOpening[:n]) {
			return len(text) - n
		}
	}
	return -1
}

type followUpState int

const (
	followUpBad followUpState = iota
	followUpOpen
	followUpDone
)

// parseFollowUp reads `:codex-followup[label]{attrs}` at the start of text:
// its label and length, or that it's unfinished or not one.
func parseFollowUp(text string) (label string, end int, state followUpState) {
	i := len(followUpOpening)
	escaped := false
	for ; i < len(text); i++ {
		c := text[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
		} else if c == '\n' {
			return "", 0, followUpBad
		} else if c == ']' {
			break
		}
	}
	if i >= len(text) {
		return "", 0, followUpOpen
	}
	label = text[len(followUpOpening):i]
	i++
	if i >= len(text) {
		return "", 0, followUpOpen
	}
	if text[i] != '{' || strings.TrimSpace(label) == "" {
		return "", 0, followUpBad
	}
	quoted, escaped := false, false
	for i++; i < len(text); i++ {
		c := text[i]
		switch {
		case escaped:
			escaped = false
		case quoted && c == '\\':
			escaped = true
		case c == '"':
			quoted = !quoted
		case c == '\n' && !quoted:
			return "", 0, followUpBad
		case c == '}' && !quoted:
			return label, i + 1, followUpDone
		}
	}
	return "", 0, followUpOpen
}
