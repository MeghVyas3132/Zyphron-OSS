package plan

import "time"

// How Zyphron treats a newer version of itself.
const (
	UpdateOff    = "off"    // does not even look
	UpdateTell   = "tell"   // says so, and leaves it to the owner
	UpdateWindow = "window" // installs it within two hours after a time of day
	UpdateAlways = "always" // installs it as soon as nothing else is going on
)

// UpdatePolicy is what the owner chose.
type UpdatePolicy struct {
	Channel string `json:"channel"` // stable, beta or main
	Mode    string `json:"mode"`
	At      string `json:"at,omitempty"`   // the window's start, "03:30"
	Zone    string `json:"zone,omitempty"` // in this time zone; UTC if empty
}

// UpdateAsk changes the policy, looks for a newer version, or installs it.
type UpdateAsk struct {
	Policy  *UpdatePolicy `json:"policy,omitempty"`
	Check   bool          `json:"check,omitempty"`
	Install bool          `json:"install,omitempty"`
	Cancel  bool          `json:"cancel,omitempty"` // an install that still waits
}

// UpdateStatus is which version runs and what is planned.
type UpdateStatus struct {
	UpdatePolicy
	Version    string        `json:"version"`
	Available  string        `json:"available,omitempty"`
	Notes      string        `json:"notes,omitempty"` // where its changes are listed
	Checked    time.Time     `json:"checked"`
	Trouble    string        `json:"trouble,omitempty"` // the last look failed
	Unable     string        `json:"unable,omitempty"`  // why this install cannot update itself
	Waiting    bool          `json:"waiting,omitempty"` // asked for, and about to begin
	Busy       string        `json:"busy,omitempty"`    // what it waits for
	Installing string        `json:"installing,omitempty"`
	Step       string        `json:"step,omitempty"`
	Last       *UpdateResult `json:"last,omitempty"`
}

// UpdateResult is how the last update went.
type UpdateResult struct {
	Version string    `json:"version"`
	From    string    `json:"from"`
	OK      bool      `json:"ok"`
	Why     string    `json:"why,omitempty"`
	Ended   time.Time `json:"ended"`
}
