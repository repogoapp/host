package acp

// Launch is how the runner starts an agent the host ships (Antigravity):
// the program that speaks ACP over stdio, and the folder its sessions work in.
type Launch struct {
	ID      string
	Name    string
	Command string
	Args    []string
	// Dir is the agent's own folder and Project the folder it works in,
	// where its process starts.
	Dir     string
	Project string
	// Fingerprint changes when the launch does, so a process started from
	// one never serves another.
	Fingerprint string
}

// Key names the agent's process: one per agent and folder, since a
// session's tools work where its process runs.
func (l Launch) Key() string { return l.Dir + "\x00" + l.Project }

// Model is one model an agent's sessions offer: ID is what reaches the
// agent, Name what the picker shows.
type Model struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
