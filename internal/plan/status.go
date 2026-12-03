package plan

import "time"

// Status is what the agent reports after a reconcile pass, keyed by service.
type Status struct {
	Revision   int64             `json:"revision"`
	Started    []string          `json:"started,omitempty"`
	Replaced   []string          `json:"replaced,omitempty"`
	Removed    []string          `json:"removed,omitempty"`
	Errors     map[string]string `json:"errors,omitempty"`
	ObservedAt time.Time         `json:"observed_at"`
}
