package terminal

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
)

func TestWithoutQueries(t *testing.T) {
	for _, query := range []string{
		"\x1b[c", "\x1b[0c", "\x1b[>c", "\x1b[>0c", "\x1b[=c",
		"\x1b[5n", "\x1b[6n", "\x1b[?6n", "\x1b[?996n",
		"\x1b[?2026$p", "\x1b[4$p", "\x1b[>q", "\x1b[>0q", "\x1b[?u", "\x1b[x",
		"\x1b[14t", "\x1b[14;2t", "\x1b[18t", "\x1b[21t",
		"\x1b]10;?\x07", "\x1b]11;?\x1b\\", "\x1b]10;?;?\x07", "\x1b]4;1;?\x07",
		"\x1b]52;c;?\x07", "\x1b]21;foreground=?\x1b\\",
		"\x1bP$qm\x1b\\", "\x1bP+q544e\x1b\\", "\x1b_Gi=31,s=1,v=1,a=q,t=d;AAAA\x1b\\",
	} {
		if got := string(withoutQueries([]byte("a" + query + "b"))); got != "ab" {
			t.Errorf("%q left %q", query, got)
		}
	}
	for _, kept := range []string{
		"\x1b[31mred\x1b[0m", "\x1b[2J\x1b[H", "\x1b[?2004h", "\x1b[?25l", "\x1b[!p", "\x1b[2 q",
		"\x1b[>1u", "\x1b[<u", "\x1b[>4;2m", "\x1b[>4n", "\x1b[22;0t", "\x1b[8;24;80t",
		"\x1b]133;A\x07", "\x1b]0;ready?\x07", "\x1b]2;what;?\x07", "\x1b]8;;https://a.dev/?q=1\x07",
		"\x1b]11;#1e1e1e\x07", "\x1b]52;c;aGk=\x07", "\x1b_Ga=T,f=100;AAAA\x1b\\",
		"really? 6n [c", "h\xc3\xa9llo \xff\xfe",
		// Cut off: the live output brings the rest.
		"\x1b", "\x1b[", "\x1b[6", "\x1b]11;?",
	} {
		if got := string(withoutQueries([]byte(kept))); got != kept {
			t.Errorf("%q became %q", kept, got)
		}
	}
}

// A full scrollback of output that looks like the start of a query stays quick.
func TestWithoutQueriesIsLinear(t *testing.T) {
	for _, unit := range []string{"\x1b]4;", "\x1b[1;", "\x1b_G", ";"} {
		began := time.Now()
		withoutQueries([]byte("\x1b]4;" + strings.Repeat(unit, scrollbackMax/len(unit))))
		if took := time.Since(began); took > time.Second {
			t.Errorf("%q took %v", unit, took)
		}
	}
}

func TestAttachLeavesQueriesOutOfTheScrollback(t *testing.T) {
	raw := []byte("$ gh\x1b]11;?\x07\x1b[6n ok \x1b[")
	pending := []byte("6n")
	s := &session{id: "s", watchers: map[device.ID]struct{}{}, scrollback: append(bytes.Clone(raw), pending...), pending: pending}
	m := &Manager{sessions: map[string]*session{"s": s}}
	got, err := m.Attach("phone", "s")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "$ gh ok \x1b[" {
		t.Fatalf("snapshot = %q", got)
	}
	if want := string(raw) + "6n"; string(s.scrollback) != want {
		t.Fatalf("scrollback changed to %q", s.scrollback)
	}
}
