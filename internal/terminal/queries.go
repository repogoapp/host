package terminal

import (
	"regexp"
	"strings"
)

// queries is every sequence a program sends to ask the terminal something. One
// cut off at the end doesn't match and stays: its rest is still to come, so it
// is a question nobody has answered.
var queries = regexp.MustCompile(strings.Join([]string{
	`\x1b\[[>=]?[0-9;]*c`, // what are you (DA1, DA2, DA3)
	`\x1b\[\??[0-9;]*n`,   // status, cursor position (DSR)
	`\x1b\[\??[0-9;]*\$p`, // is this mode on (DECRQM)
	`\x1b\[>[0-9;]*q`,     // name and version (XTVERSION)
	`\x1b\[\?u`,           // keyboard protocol (kitty)
	`\x1b\[[01]?x`,        // terminal parameters (DECREQTPARM)
	`\x1b\[(?:1[1345689]|2[01])(?:;[0-9]*)*t`, // window size and title
	// Colours (4, 5, 10-19, 21) and the clipboard (52), asked with a "?".
	`\x1b\](?:4|5|1[0-9]|21|52);(?:[^\x07\x1b]*[;=])?\?(?:;[^\x07\x1b]*)?(?:\x07|\x1b\\)`,
	`\x1bP[$+]q[^\x1b]*\x1b\\`,         // settings, terminfo (DECRQSS, XTGETTCAP)
	`\x1b_G[^\x1b;]*a=q[^\x1b]*\x1b\\`, // image support (kitty)
}, "|"))

func withoutQueries(output []byte) []byte { return queries.ReplaceAll(output, nil) }
