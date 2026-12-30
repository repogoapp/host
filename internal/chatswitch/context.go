package chatswitch

type Input struct {
	Ranges []Range
	Resume string
	Mask   func(string) string
}

type Handoff struct {
	Text, Lookup                string
	Ranges, Available, Included int
	Truncated                   bool
}

// BuildContext only sees native events within the chat's cuts. A return
// to the same provider with a new session still needs the full history.
func BuildContext(in Input) (Handoff, error) {
	ranges, err := missed(in.Ranges, in.Resume)
	if err != nil {
		return Handoff{}, err
	}
	lines := history(ranges)
	out := Handoff{Ranges: len(ranges), Available: len(lines)}
	if len(ranges) > 0 {
		out.Lookup = lookupPrompt(lines, in.Mask, len(ranges) < len(in.Ranges))
	}
	if len(lines) == 0 {
		return out, nil
	}
	body, n, short := selectLines(lines, in.Mask)
	out.Included, out.Truncated = n, short
	out.Text = header
	if short {
		out.Text += partial
	}
	out.Text += body + footer
	return out, nil
}
