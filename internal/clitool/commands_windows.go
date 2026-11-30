package clitool

import "context"

// FixCommands does nothing on Windows, which has no ~/.local/bin or login
// shell profile; see commands_unix.go.
func (in *Inventory) FixCommands(context.Context) {}
