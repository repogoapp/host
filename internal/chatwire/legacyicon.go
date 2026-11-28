package chatwire

import "github.com/repogoapp/host/internal/toollabel"

// legacyIcon is Tool.Icon: the SF Symbol a kind draws as in apps that predate
// kinds and read only the icon. A kind added since reads as a wrench. It goes
// when those apps do.
func legacyIcon(kind toollabel.Kind) string {
	if icon, ok := legacyIcons[kind]; ok {
		return icon
	}
	return "wrench.and.screwdriver"
}

var legacyIcons = map[toollabel.Kind]string{
	toollabel.KindShell:    "terminal",
	toollabel.KindCode:     "chevron.left.forwardslash.chevron.right",
	toollabel.KindRead:     "doc.text.magnifyingglass",
	toollabel.KindEdit:     "square.and.pencil",
	toollabel.KindSearch:   "magnifyingglass",
	toollabel.KindWeb:      "globe",
	toollabel.KindFetch:    "arrow.down.circle",
	toollabel.KindBrowser:  "safari",
	toollabel.KindMCP:      "powerplug.fill",
	toollabel.KindSkill:    "arrow.down.doc",
	toollabel.KindTodo:     "checklist",
	toollabel.KindAgent:    "person.2",
	toollabel.KindAgents:   "person.3",
	toollabel.KindMessage:  "arrow.turn.down.right",
	toollabel.KindWatch:    "waveform.path.ecg",
	toollabel.KindWait:     "hourglass",
	toollabel.KindTime:     "clock",
	toollabel.KindSchedule: "alarm",
	toollabel.KindStop:     "stop.circle",
	toollabel.KindGoal:     "flag",
	toollabel.KindNotify:   "bell",
	toollabel.KindImage:    "photo",
	toollabel.KindQuestion: "questionmark.bubble",
	toollabel.KindTool:     "wrench.and.screwdriver",
}
