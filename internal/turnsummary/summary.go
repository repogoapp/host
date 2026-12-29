// Package turnsummary takes a turn's summary for chat lists, voice and alerts
// from its final message: the opening paragraph agents are asked to start
// with. A transcript may hold a <recap> tag instead, which is the summary where
// it is found; Strip and Visible keep it out of the text the chat draws.
package turnsummary

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// MaxChars caps a summary, ellipsis included: room for a short recap, while
// a list row clips it at its own width.
const MaxChars = 600

// minOpening is the shortest opening that stands alone: "Done." takes the
// paragraph after it too.
const minOpening = 40

const (
	openTag  = "<recap>"
	closeTag = "</recap>"
)

// Text is the summary of an agent's final message: its recap when it has one,
// else its opening paragraph. Plain text on one line; "" for a message with no
// prose.
func Text(message string) string {
	if _, recap, ok := Split(message); ok {
		return plain(strings.Split(recap, "\n"))
	}
	if text := opening(message); text != "" {
		return text
	}
	return Prose(message)
}

// opening is the message's first paragraph, and the next ones while it is
// shorter than minOpening. Headings are passed over, and a table ends it.
func opening(message string) string {
	var lines []string
	for _, b := range parse(message) {
		if b.kind == fence {
			continue
		}
		for _, line := range b.lines {
			if tableRow.MatchString(line) {
				return plain(lines)
			}
			if !heading.MatchString(line) {
				lines = append(lines, line)
			}
		}
		if text := plain(lines); utf8.RuneCountInString(text) >= minOpening {
			return text
		}
	}
	return plain(lines)
}

// Prose is all of a message's text outside code fences, as Text writes it: for
// a message that isn't a turn's final one, so has no opening to rely on.
func Prose(message string) string {
	var prose []string
	for _, b := range parse(message) {
		if b.kind != fence {
			prose = append(prose, b.lines...)
		}
	}
	return plain(prose)
}

// Split takes the recap off an agent's message: a <recap> line outside code
// through </recap>, keeping what follows. One left open runs to the next fence
// or the end and counts only with ui fences after it. Failing that, a recap
// closing the last prose line counts (splitInline). Returns rest and recap.
func Split(message string) (rest, recap string, ok bool) {
	start := recapLine(message)
	if start < 0 {
		return splitInline(message)
	}
	body := message[start+strings.Index(message[start:], openTag)+len(openTag):]
	after := ""
	if loc := closeLine.FindStringIndex(body); loc != nil {
		body, after = body[:loc[1]-len(closeTag)], body[loc[1]:]
	} else {
		if loc := fenceLine.FindStringIndex(body); loc != nil {
			body, after = body[:loc[0]], body[loc[0]:]
		}
		for _, b := range parse(after) {
			if b.kind != fence || b.info != "ui" {
				return message, "", false
			}
		}
	}
	rest = strings.TrimRight(message[:start], " \t\n")
	if after = strings.TrimSpace(after); after != "" {
		rest = strings.TrimLeft(rest+"\n\n"+after, "\n")
	}
	return rest, strings.TrimSpace(body), true
}

// Strip is message without its recap, for the chat to draw.
func Strip(message string) string {
	rest, _, _ := Split(message)
	return rest
}

// Visible is a streaming turn's text as the chat draws it: mid-turn it stops
// before a recap line, or a last line that may become one, until the turn ends
// and Strip decides. It only grows within a turn, as deltas need.
func Visible(text string, done bool) string {
	if done {
		return Strip(text)
	}
	if start := recapLine(text); start >= 0 {
		return text[:start]
	}
	if start := inlineHold(text); start >= 0 {
		return text[:start]
	}
	return text
}

// splitInline takes off a recap some models write at the end of their last
// line instead of on its own ("Done. <recap>Fixed it.</recap>"): the last
// prose line outside code ends in </recap>, with only ui fences after it.
func splitInline(message string) (rest, recap string, ok bool) {
	last, end := -1, -1
	eachLine(message, func(at, next int, line string, inFence bool) bool {
		if !inFence && strings.TrimSpace(line) != "" {
			last, end = at, at+len(line)
		}
		return true
	})
	if last < 0 {
		return message, "", false
	}
	line := strings.TrimRight(message[last:end], " \t\r")
	if !strings.HasSuffix(line, closeTag) {
		return message, "", false
	}
	open := tagOutsideCode(line[:len(line)-len(closeTag)])
	if open < 0 {
		return message, "", false
	}
	after := message[end:]
	for _, b := range parse(after) {
		if b.kind != fence || b.info != "ui" {
			return message, "", false
		}
	}
	rest = strings.TrimRight(message[:last+open], " \t\n")
	if after = strings.TrimSpace(after); after != "" {
		rest = strings.TrimLeft(rest+"\n\n"+after, "\n")
	}
	return rest, strings.TrimSpace(line[open+len(openTag) : len(line)-len(closeTag)]), true
}

// inlineHold is where a streaming turn stops for a recap that may end a line
// rather than start one: the first <recap> outside code, or the end of an
// unfinished last line that may still become one; -1 for none. A tag that
// turns out not to be the recap shows when the turn ends.
func inlineHold(text string) int {
	hold := -1
	eachLine(text, func(at, next int, line string, inFence bool) bool {
		if inFence {
			return true
		}
		if i := tagOutsideCode(line); i >= 0 {
			hold = at + i
			return false
		}
		if next == len(text) && !strings.HasSuffix(text, "\n") {
			if i := partialTag(line); i >= 0 {
				hold = at + i
			}
		}
		return true
	})
	return hold
}

// tagOutsideCode is the index of the first <recap> in line that isn't inside
// inline code, or -1.
func tagOutsideCode(line string) int {
	for from := 0; ; {
		i := strings.Index(line[from:], openTag)
		if i < 0 {
			return -1
		}
		if i += from; strings.Count(line[:i], "`")%2 == 0 {
			return i
		}
		from = i + len(openTag)
	}
}

// partialTag is where line ends in the start of a <recap> not yet complete
// ("…done. <rec"), outside inline code, or -1.
func partialTag(line string) int {
	for n := len(openTag) - 1; n > 0; n-- {
		if i := len(line) - n; i >= 0 && strings.HasSuffix(line, openTag[:n]) && strings.Count(line[:i], "`")%2 == 0 {
			return i
		}
	}
	return -1
}

// eachLine calls fn with each line of text, where it starts and the next
// begins, and whether it sits in a code fence (its fence lines count as in);
// fn returning false stops it.
func eachLine(text string, fn func(at, next int, line string, inFence bool) bool) {
	closing := ""
	for at := 0; at < len(text); {
		line := text[at:]
		next := len(text)
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line, next = line[:i], at+i+1
		}
		inFence := closing != ""
		switch {
		case inFence:
			if t := strings.TrimSpace(line); strings.HasPrefix(t, closing) && strings.Trim(t, closing[:1]) == "" {
				closing = ""
			}
		case fenceOpen.MatchString(line):
			closing, inFence = fenceOpen.FindStringSubmatch(line)[1], true
		}
		if !fn(at, next, line, inFence) {
			return
		}
		at = next
	}
}

// recapLine finds where the first <recap> line outside a code fence starts,
// or the unfinished last line when it is still a prefix of one; -1 for none.
func recapLine(text string) int {
	start := -1
	eachLine(text, func(at, next int, line string, inFence bool) bool {
		trimmed := strings.TrimLeft(line, " ")
		switch {
		case inFence:
		case len(line)-len(trimmed) <= 3 && strings.HasPrefix(trimmed, openTag):
			start = at
		case next == len(text) && !strings.HasSuffix(text, "\n") && trimmed != "" &&
			len(line)-len(trimmed) <= 3 && strings.HasPrefix(openTag, trimmed):
			start = at
		}
		return start < 0
	})
	return start
}

type blockKind int

const (
	paragraph blockKind = iota
	fence
)

// block is a run of prose lines, or one code fence and its info string.
type block struct {
	kind  blockKind
	info  string
	lines []string
}

var (
	fenceOpen = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})\\s*(\\S*)")
	fenceLine = regexp.MustCompile("(?m)^ {0,3}(`{3,}|~{3,})")
	// closeLine is a </recap> that ends its line, so one quoted in inline
	// code (`</recap>`) mid-recap doesn't close it.
	closeLine = regexp.MustCompile(`(?m)</recap>[ \t]*$`)
)

// parse splits markdown into prose and code fences.
func parse(text string) []block {
	var blocks []block
	var open *block
	closing := ""
	for line := range strings.SplitSeq(text, "\n") {
		if closing != "" {
			if t := strings.TrimSpace(line); strings.HasPrefix(t, closing) && strings.Trim(t, closing[:1]) == "" {
				closing, open = "", nil
			}
			continue
		}
		if m := fenceOpen.FindStringSubmatch(line); m != nil {
			closing = m[1]
			blocks = append(blocks, block{kind: fence, info: m[2]})
			open = nil
			continue
		}
		if strings.TrimSpace(line) == "" {
			open = nil
			continue
		}
		if open == nil {
			blocks = append(blocks, block{kind: paragraph})
			open = &blocks[len(blocks)-1]
		}
		open.lines = append(open.lines, line)
	}
	return blocks
}

var (
	tableRow = regexp.MustCompile(`^ {0,3}\|`)
	// heading is a heading, or a rule.
	heading = regexp.MustCompile(`^ {0,3}(#{1,6}\s|([-*_][ \t]*){3,}$)`)
)

var (
	image      = regexp.MustCompile(`!\[([^\]]*)\]\([^)]*\)`)
	link       = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	lineMarker = regexp.MustCompile(`^\s*(#{1,6}\s+|>\s?|[-*+•]\s+|\d+[.)]\s+)+`)
	marks      = strings.NewReplacer("**", "", "__", "", "`", "")
)

// plain is lines as one line of prose: link labels kept, emphasis and code
// marks and each line's heading, list or quote marker dropped, then capped.
func plain(lines []string) string {
	words := make([]string, 0, len(lines))
	for _, line := range lines {
		line = lineMarker.ReplaceAllString(line, "")
		line = image.ReplaceAllString(line, "$1")
		line = link.ReplaceAllString(line, "$1")
		words = append(words, marks.Replace(line))
	}
	out := strings.Join(strings.Fields(strings.Join(words, " ")), " ")
	if runes := []rune(out); len(runes) > MaxChars {
		out = strings.TrimRight(string(runes[:MaxChars-1]), " ") + "…"
	}
	return out
}
