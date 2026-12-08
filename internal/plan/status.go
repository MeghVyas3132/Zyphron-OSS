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
	// Adopted is each adopted container as found (by name): the server records
	// the first report as its spec.
	Adopted map[string]ObservedAdopted `json:"adopted,omitempty"`
}

// ObservedAdopted is an adopted container as the agent found it.
type ObservedAdopted struct {
	ID             string      `json:"id"`
	ComposeProject string      `json:"compose_project,omitempty"`
	ComposeService string      `json:"compose_service,omitempty"`
	Spec           AdoptedSpec `json:"spec"`
}
