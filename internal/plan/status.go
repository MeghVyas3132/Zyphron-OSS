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
	// Host is the machine's memory, disks and CPU pressure (nil when unknown).
	Host *HostReading `json:"host,omitempty"`
	// Monitoring is how the monitoring programs are; nil when they are off.
	Monitoring *MonitoringStatus `json:"monitoring,omitempty"`
}

// MonitoringStatus is "starting", "on", "paused" (apps need the room) or "failed".
type MonitoringStatus struct {
	State string `json:"state"`
	Why   string `json:"why,omitempty"`
}

// HostReading is the machine as the agent last read it.
type HostReading struct {
	MemoryTotal     uint64        `json:"memory_total"`
	MemoryAvailable uint64        `json:"memory_available"`
	Disks           []DiskReading `json:"disks,omitempty"`
	CPUs            int           `json:"cpus,omitempty"`
	CPUPressure     float64       `json:"cpu_pressure"` // percent of the last minute tasks waited for a CPU
}

// DiskReading is one watched filesystem.
type DiskReading struct {
	Path  string `json:"path"`
	Total uint64 `json:"total"`
	Free  uint64 `json:"free"`
}

// ObservedAdopted is an adopted container as the agent found it.
type ObservedAdopted struct {
	ID             string      `json:"id"`
	ComposeProject string      `json:"compose_project,omitempty"`
	ComposeService string      `json:"compose_service,omitempty"`
	Spec           AdoptedSpec `json:"spec"`
}
