package git

import (
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// RandomName is two words for a worktree nobody named, "blue-otter": known at
// once, so a start never waits on an agent for one. CreateWorktree numbers a
// name that comes up twice.
func RandomName() string {
	return pick(nameQualities) + "-" + pick(nameThings)
}

// PlaceholderBranch is the RandomName the worktree holding dir was made with,
// or "" when it's no worktree or was named. Read from the folder, which keeps
// its name: the answer is the same for a chat's whole life.
func PlaceholderBranch(dir string) string {
	root := Root(dir)
	if root == "" || !linked(root) {
		return ""
	}
	name := filepath.Base(root)
	words := strings.Split(name, "-")
	if len(words) == 3 { // blue-otter-2
		if _, err := strconv.Atoi(words[2]); err != nil {
			return ""
		}
		words = words[:2]
	}
	if len(words) != 2 || !slices.Contains(nameQualities, words[0]) || !slices.Contains(nameThings, words[1]) {
		return ""
	}
	return name
}

func pick(words []string) string { return words[rand.IntN(len(words))] }

var nameQualities = strings.Fields(`
	amber blue bold bright bronze clear cobalt coral crimson deep fresh frost gold green ivory
	jade lucky north onyx quiet rapid royal scarlet silver soft sunny swift teal violet wild`)

var nameThings = strings.Fields(`
	aspen atlas birch bison boulder canyon cedar clover comet copper delta echo falcon finch harbor
	heron lynx maple marlin maverick mesa moose nimbus nova orbit otter panda pepper pixel puma
	ranger raven river robin rocket scout sparrow summit tango willow wren`)
