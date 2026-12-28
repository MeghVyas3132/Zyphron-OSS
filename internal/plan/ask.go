package plan

import "time"

// Ask is a question the server passes on to the agent: what runs there, or what
// a container wrote. Nothing about it is stored.
type Ask struct {
	ID   string    `json:"id"`
	Logs *LogQuery `json:"logs,omitempty"` // nil: which containers there are
}

// Answer is the agent's reply to an Ask.
type Answer struct {
	Error      string          `json:"error,omitempty"`
	Containers []ContainerInfo `json:"containers,omitempty"`
	Logs       *LogAnswer      `json:"logs,omitempty"`
}

// ContainerInfo is a container on the machine, running or not.
type ContainerInfo struct {
	Name    string `json:"name"`
	Subject string `json:"subject"` // what its metrics are kept under; "" for a job's
	Image   string `json:"image"`
	State   string `json:"state"`  // running, exited, restarting, ...
	Status  string `json:"status"` // the same in Docker's words: Up 3 hours (healthy)
	Managed bool   `json:"managed"`
}

// LogQuery asks for the latest lines a subject's containers wrote.
type LogQuery struct {
	Subject string    `json:"subject"`
	Since   time.Time `json:"since"`
	Search  string    `json:"search,omitempty"` // only lines with this text, in any case
	Limit   int       `json:"limit"`
}

// LogAnswer is what was found, oldest first.
type LogAnswer struct {
	Lines []LogLine `json:"lines"`
	// More: there are older lines in the asked time than fit.
	More bool `json:"more,omitempty"`
	// Unread: a search stopped before the beginning of the asked time.
	Unread bool `json:"unread,omitempty"`
}

// LogLine is one line of output.
type LogLine struct {
	At        time.Time `json:"at"`
	Container string    `json:"container"`
	Stderr    bool      `json:"stderr,omitempty"`
	Text      string    `json:"text"`
}
