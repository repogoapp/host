package toollabel

// Kind is what a tool call does, in a word the apps look up to draw it as
// they choose. One kind covers every agent's tools for that work: Claude's
// Bash and Codex's exec_command are both KindShell.
type Kind string

const (
	KindShell    Kind = "shell"    // a command, or input to a running one
	KindCode     Kind = "code"     // code run as a script, or the language server
	KindRead     Kind = "read"     // reading or listing files
	KindEdit     Kind = "edit"     // writing, editing, moving or deleting files
	KindSearch   Kind = "search"   // finding files by name or contents
	KindWeb      Kind = "web"      // searching or reading the web
	KindFetch    Kind = "fetch"    // fetching a URL
	KindBrowser  Kind = "browser"  // RepoGo's browser
	KindMCP      Kind = "mcp"      // an MCP server's tool, or a plugin
	KindSkill    Kind = "skill"    // loading a skill
	KindTodo     Kind = "todo"     // the todo list, tasks and plans
	KindAgent    Kind = "agent"    // one subagent
	KindAgents   Kind = "agents"   // several agents: a workflow, a list
	KindMessage  Kind = "message"  // a message to an agent or the user
	KindWatch    Kind = "watch"    // watching a background task
	KindWait     Kind = "wait"     // waiting
	KindTime     Kind = "time"     // checking the time
	KindSchedule Kind = "schedule" // scheduling for later
	KindStop     Kind = "stop"     // stopping a task or an agent
	KindGoal     Kind = "goal"     // the goal
	KindNotify   Kind = "notify"   // a notification
	KindImage    Kind = "image"    // viewing or making an image
	KindQuestion Kind = "question" // asking the user
	KindTool     Kind = "tool"     // anything else
)
