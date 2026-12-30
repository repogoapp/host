package chatswitch

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/repogoapp/host/internal/agent"
)

// Range is a visit to a native transcript. Only the final visit may be open.
type Range struct {
	Session string
	Agent   agent.Kind
	Start   int
	End     *int
	Events  []agent.Event
}

var ErrRange = errors.New("invalid handoff range")

func missed(ranges []Range, resume string) ([]Range, error) {
	start := 0
	for i, r := range ranges {
		end := len(r.Events)
		if r.End != nil {
			end = *r.End
		}
		if r.Start < 0 || end < r.Start || end > len(r.Events) || (r.End == nil && i != len(ranges)-1) {
			return nil, ErrRange
		}
		if resume != "" && r.Session == resume && end > r.Start {
			start = i + 1
		}
	}
	return ranges[start:], nil
}

type line struct {
	label, text string
	user        bool
}

var testCommand = regexp.MustCompile("(^|[;&|[:space:]])(go test|swift test|bun test|npm test|pytest|cargo test|gradlew test)([[:space:]]|$)")

// Only structured outcomes and the basename of an edited file cross the
// boundary. A command, patch, tool response or failure string may hold secrets.
func activity(tool *agent.ToolCall) string {
	if tool == nil || len(tool.Input) > 64<<10 {
		return ""
	}
	var params struct {
		File    string `json:"file_path"`
		Path    string `json:"path"`
		Command string `json:"command"`
		Cmd     string `json:"cmd"`
	}
	if json.Unmarshal(tool.Input, &params) != nil {
		return ""
	}
	switch strings.ToLower(tool.Name) {
	case "edit", "write", "multiedit", "write_file", "edit_file":
		path := params.File
		if path == "" {
			path = params.Path
		}
		if path != "" {
			return "file edit " + filepath.Base(path)
		}
	case "bash", "shell", "exec_command", "shell_command":
		if testCommand.MatchString(params.Command) || testCommand.MatchString(params.Cmd) {
			return "test command"
		}
	}
	return ""
}

func outcome(e agent.Event, calls map[string]string) string {
	t := e.Tool
	if t == nil {
		return ""
	}
	name := calls[t.CallID]
	if name == "" {
		return ""
	}
	delete(calls, t.CallID)
	if t.IsError {
		return name + " failed"
	}
	if r := t.Result; r != nil {
		if r.TimedOut || r.Interrupted {
			return name + " interrupted"
		}
		if r.ExitCode != nil {
			if *r.ExitCode != 0 {
				return name + " failed"
			}
			return name + " exited successfully"
		}
	}
	return name + " attempted"
}

func history(ranges []Range) []line {
	var lines []line
	for _, r := range ranges {
		end := len(r.Events)
		if r.End != nil {
			end = *r.End
		}
		calls := map[string]string{}
		for _, e := range r.Events[r.Start:end] {
			label, text := string(r.Agent), ""
			switch e.Kind {
			case agent.EventUserMessage:
				label, text = "user", e.Text
			case agent.EventText:
				text = e.Text
			case agent.EventTurnFailed:
				text = "[turn failed or stopped]"
			case agent.EventToolCall:
				if e.Tool != nil && e.Tool.CallID != "" {
					if name := activity(e.Tool); name != "" {
						calls[e.Tool.CallID] = name
					}
				}
			case agent.EventToolResult:
				text = outcome(e, calls)
			}
			if text = strings.TrimSpace(text); text != "" {
				lines = append(lines, line{label, text, e.Kind == agent.EventUserMessage})
			}
		}
	}
	return lines
}
