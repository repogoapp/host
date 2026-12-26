package approvals

import (
	"encoding/xml"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
)

// field is one value a card collects and what the host accepts for it. The
// phone checks the same attributes as the user types; this check decides.
type field struct {
	name     string
	required bool
	// number is a value that must parse as one, within min and max when set.
	number   bool
	min, max *float64
	// choices are the only values a picker, radio, tabs or toggle can hold.
	choices []string
	// on is a required toggle: it must be switched on, as a required check
	// box must be ticked.
	on bool
}

const (
	// maxValue is the longest value one field may come back with.
	maxValue = 4096
	// The phones' own limits on a card: one past them draws nothing there.
	maxElements = 512
	maxDepth    = 32
)

// shown are the elements a question's card may hold: text, layout and the
// controls that collect a value. Everything else is refused, so nothing
// loads, sends, opens or leaves the card: no images or Markdown, whose
// addresses could carry what the user typed off the phone.
var shown = []string{
	"text", "badge", "icon", "divider", "spacer", "progress",
	"col", "row", "grid", "list", "section", "item", "button",
	"if", "elseif", "else",
	"state", "input", "textarea", "select", "radio", "tabs", "toggle", "slider",
}

// leaves are the elements the phones give no children: one put inside is
// never drawn, so a field there would be asked for and not shown.
var leaves = []string{
	"text", "badge", "icon", "divider", "spacer", "progress",
	"state", "input", "textarea", "select", "radio", "tabs", "toggle", "slider",
}

// reaching are attributes that name something outside the card.
var reaching = []string{"image", "site", "file", "url", "src", "href", "page", "method", "sheet", "target"}

// cardFields reads the fields a card collects, in the card's order. It
// takes only what `shown` lists, as the phones read it (names in any case),
// and refuses a card that asks for a secret or requires a field the user may
// not be able to see or change.
func cardFields(card string) ([]field, error) {
	// The phones and this decoder end a declaration, a comment and CDATA in
	// different places, so what one skips the other could read as elements.
	if strings.Contains(card, "<?") || strings.Contains(card, "<!") {
		return nil, ErrInvalid.Errorf("a question's card holds only elements and text")
	}
	var fields []field
	// open is the tags around where the decoder is, the added root first.
	var open []string
	// Cards have no single root; one is added so the decoder takes it whole.
	dec := xml.NewDecoder(strings.NewReader("<card>" + card + "</card>"))
	// hidden is, per open element, whether it or one around it may not show.
	hidden := []bool{false}
	elements := 0
	// closed is set once the added root ends: nothing may follow it, or a card
	// that closed the root itself would put elements where none are checked.
	rooted, closed := false, false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return fields, nil
		}
		if err != nil {
			return nil, ErrInvalid.Errorf("the card isn't well-formed: %v", err)
		}
		switch el := tok.(type) {
		case xml.EndElement:
			hidden, open = hidden[:len(hidden)-1], open[:len(open)-1]
			closed = len(open) == 0
		case xml.StartElement:
			if closed {
				return nil, ErrInvalid.Errorf("the card closes a tag it didn't open")
			}
			// A name with a colon is one the phones drop.
			if el.Name.Space != "" || slices.ContainsFunc(el.Attr, func(a xml.Attr) bool { return a.Name.Space != "" }) {
				return nil, ErrInvalid.Errorf("<%s> has a name with a colon", el.Name.Local)
			}
			tag := strings.ToLower(el.Name.Local)
			attrs, err := attributes(el)
			if err != nil {
				return nil, err
			}
			_, conditional := attrs["show"]
			hidden = append(hidden, hidden[len(hidden)-1] || conditional || isBranch(tag))
			open = append(open, tag)
			if !rooted {
				// The root added above, and only it.
				rooted = true
				continue
			}
			if parent := open[len(open)-2]; slices.Contains(leaves, parent) {
				return nil, ErrInvalid.Errorf("<%s> takes nothing inside it", parent)
			}
			if elements++; elements > maxElements || len(hidden)-2 > maxDepth {
				return nil, ErrInvalid.Errorf("the card is over %d elements or %d deep", maxElements, maxDepth)
			}
			if !slices.Contains(shown, tag) {
				return nil, ErrInvalid.Errorf("a question's card can't hold <%s>", el.Name.Local)
			}
			for name, v := range attrs {
				if slices.Contains(reaching, name) || ((name == "action" || name == "then") && !staysInCard(v)) {
					return nil, ErrInvalid.Errorf("a question's card can't have %s=%q", name, v)
				}
			}
			// The phones drop an Item with no label, and what is inside it.
			if tag == "item" && strings.TrimSpace(attrs["label"]) == "" {
				return nil, ErrInvalid.Errorf("an <Item> needs a label")
			}
			f, ok, err := fieldOf(tag, attrs)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			// A button's children are its label: a field there collects nothing.
			if tag != "state" && slices.Contains(open, "button") {
				return nil, ErrInvalid.Errorf("the field %s is inside a button", f.name)
			}
			if looksSecret(f.name) {
				return nil, ErrInvalid.Errorf("a question never asks for a secret (%s)", f.name)
			}
			_, disabled := attrs["enabled"]
			if f.required && (hidden[len(hidden)-1] || disabled || tag == "state") {
				return nil, ErrInvalid.Errorf("the required field %s may be hidden or off", f.name)
			}
			if slices.ContainsFunc(fields, func(o field) bool { return o.name == f.name }) {
				return nil, ErrInvalid.Errorf("two fields are named %s", f.name)
			}
			fields = append(fields, f)
		}
	}
}

func isBranch(tag string) bool { return tag == "if" || tag == "elseif" || tag == "else" }

// staysInCard reports whether an action only changes the card's own state.
func staysInCard(action string) bool {
	return strings.HasPrefix(action, "set:") || strings.HasPrefix(action, "toggle:")
}

func looksSecret(name string) bool {
	name = strings.ToLower(name)
	return slices.ContainsFunc([]string{"password", "passcode", "secret", "token", "apikey", "api_key"},
		func(word string) bool { return strings.Contains(name, word) })
}

// attributes are el's, by lowercase name, as the phones read them. A name
// given twice makes the phones drop the tag, so it is refused.
func attributes(el xml.StartElement) (map[string]string, error) {
	out := make(map[string]string, len(el.Attr))
	for _, a := range el.Attr {
		name := strings.ToLower(a.Name.Local)
		if _, twice := out[name]; twice {
			return nil, ErrInvalid.Errorf("<%s> has %s twice", el.Name.Local, name)
		}
		out[name] = a.Value
	}
	return out, nil
}

// fieldOf is the field a control declares; ok is false for an element that
// collects nothing. A control the phones would not draw is refused, so the
// host and the phone never disagree about which fields a card has.
func fieldOf(tag string, attrs map[string]string) (f field, ok bool, err error) {
	f = field{name: attrs["name"], required: attrs["required"] == "true"}
	switch tag {
	case "input":
		if f.number = strings.EqualFold(attrs["type"], "number"); f.number {
			f.min, f.max, err = bounds(attrs)
		}
	case "textarea", "state":
	case "slider":
		// A slider with no range runs from 0 to 1, as the phones draw it.
		f.number = true
		if f.min, f.max, err = bounds(attrs); err == nil {
			if f.min == nil {
				f.min = new(float64)
			}
			if f.max == nil {
				one := 1.0
				f.max = &one
			}
		}
	case "select", "radio", "tabs":
		if f.choices = choices(attrs["options"]); len(f.choices) < 2 {
			err = ErrInvalid.Errorf("<%s name=%q> needs two options or more", tag, f.name)
		}
	case "toggle":
		if _, acts := attrs["action"]; acts || strings.TrimSpace(attrs["label"]) == "" {
			err = ErrInvalid.Errorf("a question's <toggle> has a label and no action")
		}
		f.choices, f.on = []string{"true", "false"}, f.required
	default:
		return field{}, false, nil
	}
	if err == nil && !isName(f.name) {
		err = ErrInvalid.Errorf("a <%s> needs a name: a letter, then letters, digits, _ or -", tag)
	}
	// A slider from a number to itself is one the phones don't draw.
	if err == nil && f.min != nil && f.max != nil && (*f.min > *f.max || (tag == "slider" && *f.min == *f.max)) {
		err = ErrInvalid.Errorf("%s needs its min under its max", f.name)
	}
	return f, err == nil, err
}

// isName reports whether s names a state as the phones read one.
func isName(s string) bool {
	for i, r := range s {
		letter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !letter && (i == 0 || !((r >= '0' && r <= '9') || r == '_' || r == '-')) {
			return false
		}
	}
	return s != ""
}

// choices are a picker's options as the phones keep them: trimmed, without
// blanks or repeats.
func choices(options string) []string {
	var out []string
	for _, o := range strings.Split(options, "|") {
		if o = strings.TrimSpace(o); o != "" && !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	return out
}

func bounds(attrs map[string]string) (lo, hi *float64, err error) {
	for name, into := range map[string]**float64{"min": &lo, "max": &hi} {
		v, ok := attrs[name]
		if !ok {
			continue
		}
		n, bad := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if bad != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, nil, ErrInvalid.Errorf("%s=%q isn't a number", name, v)
		}
		*into = &n
	}
	return lo, hi, nil
}

// accepted is state as the asker gets it, each value trimmed, and what is
// wrong with it as a message per field name: none when every value is one its
// field takes. A name the card never declared is a problem too.
func accepted(fields []field, state map[string]string) (clean, wrong map[string]string) {
	clean, wrong = make(map[string]string, len(state)), map[string]string{}
	for name, value := range state {
		switch {
		case !slices.ContainsFunc(fields, func(f field) bool { return f.name == name }):
			wrong[name] = "Not a field of this question"
		case len(value) > maxValue:
			wrong[name] = "Too long"
		default:
			clean[name] = strings.TrimSpace(value)
		}
	}
	for _, f := range fields {
		if _, bad := wrong[f.name]; bad {
			continue
		}
		if msg := f.problem(clean[f.name]); msg != "" {
			wrong[f.name] = msg
		}
	}
	return clean, wrong
}

// problem is what is wrong with value for f, or "".
func (f field) problem(value string) string {
	switch {
	case value == "" && f.required:
		return "Required"
	case value == "":
		return ""
	case f.on && value != "true":
		return "Must be on"
	case f.choices != nil && !slices.Contains(f.choices, value):
		return "Not one of the choices"
	case !f.number:
		return ""
	}
	n, err := strconv.ParseFloat(value, 64)
	switch {
	case err != nil || math.IsNaN(n) || math.IsInf(n, 0):
		return "Must be a number"
	case f.min != nil && n < *f.min:
		return "At least " + strconv.FormatFloat(*f.min, 'f', -1, 64)
	case f.max != nil && n > *f.max:
		return "At most " + strconv.FormatFloat(*f.max, 'f', -1, 64)
	}
	return ""
}
