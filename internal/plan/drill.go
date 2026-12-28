package plan

import "time"

// Kinds of drill.
const (
	DrillLoad = "load" // more and more requests until something gives
	DrillKill = "kill" // one copy ends without warning
	DrillHang = "hang" // one copy stops answering but keeps running
)

// Drill is a test of a live service that only the owner starts.
type Drill struct {
	Kind    string `json:"kind"`
	Project string `json:"project"`
	Service string `json:"service"`
	// Path is asked by a load drill ("": the health path, or /).
	Path string `json:"path,omitempty"`
	// MaxRate is the most requests a second a load drill tries (0: 200).
	MaxRate int `json:"max_rate,omitempty"`
	// Anyway lets it hit a service whose only copy will be gone for a while.
	Anyway bool `json:"anyway,omitempty"`
}

// DrillAsk asks how the last drill went, and may start or stop one first.
type DrillAsk struct {
	Start *Drill `json:"start,omitempty"`
	Stop  bool   `json:"stop,omitempty"`
}

// DrillStatus is the drill that runs, or the last one since the agent started.
type DrillStatus struct {
	Drill     *Drill      `json:"drill,omitempty"` // nil: none yet
	Running   bool        `json:"running"`
	StartedAt time.Time   `json:"started_at,omitzero"`
	EndedAt   time.Time   `json:"ended_at,omitzero"`
	Doing     string      `json:"doing,omitempty"` // while it runs
	Steps     []DrillStep `json:"steps,omitempty"` // of a load drill
	Result    string      `json:"result,omitempty"`
	Good      bool        `json:"good"` // nothing the owner should look at
}

// DrillStep is one rate of a load drill.
type DrillStep struct {
	Rate     int     `json:"rate"` // requests a second
	Requests int     `json:"requests"`
	Failed   int     `json:"failed"`
	P95MS    float64 `json:"p95_ms"`
	Held     bool    `json:"held"` // to the end, without trouble
}
