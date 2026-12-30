package chatswitch

import (
	"strings"
	"unicode/utf8"
)

// One byte per token is a conservative upper bound for byte-based
// tokenizers. Keep the same ceiling even for code, emoji and long ids.
const MaxBytes = 16_000

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const gap = " …[shortened]… "
	left := (n - len(gap)) / 2
	right := len(s) - left
	for left > 0 && !utf8.RuneStart(s[left]) {
		left--
	}
	for right < len(s) && !utf8.RuneStart(s[right]) {
		right++
	}
	return s[:left] + gap + s[right:]
}

// Keep the original request and the most recent exchange first. Spend the
// rest on user corrections before older assistant replies, then restore order.
func selectLines(lines []line, mask func(string) string) (string, int, bool) {
	left := MaxBytes - len(header) - len(footer) - len(partial)
	selected := make([]string, len(lines))
	// Short conversations need no per-message cuts, even for a long spec.
	size := 0
	for _, l := range lines {
		size += len(l.label) + len(l.text) + 4
	}
	if size <= left {
		for i, l := range lines {
			selected[i] = quote(l, mask)
		}
		if all := strings.Join(selected, ""); len(all) <= left {
			return all, len(lines), false
		}
		clear(selected)
	}
	count, shortened := 0, false
	take := func(i int, limit int) {
		if i < 0 || selected[i] != "" || left < 96 {
			return
		}
		s := quote(lines[i], mask)
		v := clip(s, min(limit, left))
		shortened = shortened || len(v) < len(s)
		selected[i] = v
		left -= len(v)
		count++
	}
	first, last, reply := -1, -1, -1
	for i, l := range lines {
		if l.user {
			if first < 0 {
				first = i
			}
			last = i
		} else {
			reply = i
		}
	}
	take(last, 5000)
	take(first, 2300)
	take(reply, 4000)
	// Keep an early restriction even if a long run of later prompts fills the note.
	for i, l := range lines {
		if !l.user || selected[i] != "" {
			continue
		}
		t := strings.ToLower(l.text)
		if strings.Contains(t, "don't ") || strings.Contains(t, "never ") || strings.Contains(t, "do not ") || strings.Contains(t, "don’t ") {
			take(i, 1400)
			break
		}
	}
	for i := len(lines) - 1; i >= 0 && left >= 96; i-- {
		if lines[i].user {
			take(i, 2200)
		}
	}
	for i := len(lines) - 1; i >= 0 && left >= 96; i-- {
		take(i, 2600)
	}
	return strings.Join(selected, ""), count, shortened || count < len(lines)
}
