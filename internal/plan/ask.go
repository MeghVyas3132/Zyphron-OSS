package plan

import (
	"encoding/json"
	"time"
)

// Ask is a question the server passes on to the agent: what runs there, or what
// a container wrote. Nothing about it is stored.
type Ask struct {
	ID   string    `json:"id"`
	Logs *LogQuery `json:"logs,omitempty"` // neither this nor Backup: which containers there are
	// Backup asks how the backups are, and may start something first.
	Backup *BackupAsk `json:"backup,omitempty"`
	// Existing asks for the containers Zyphron did not make.
	Existing *ExistingAsk `json:"existing,omitempty"`
	// Power stops one of those, or starts it again.
	Power *PowerAsk `json:"power,omitempty"`
	// Reboot asks about a restart of the machine, and may plan or cancel one.
	Reboot *RebootAsk `json:"reboot,omitempty"`
	// Update asks about Zyphron's own version, and may change how it is kept
	// up to date.
	Update *UpdateAsk `json:"update,omitempty"`
	// Disk asks what the images take, and may remove unused ones.
	Disk *DiskAsk `json:"disk,omitempty"`
	// Drill asks how the last drill went, and may start or stop one.
	Drill *DrillAsk `json:"drill,omitempty"`
}

// RebootAsk plans a restart of the server, or cancels it.
type RebootAsk struct {
	At     time.Time `json:"at,omitzero"`
	Cancel bool      `json:"cancel,omitempty"`
}

// RebootStatus is whether a restart is needed and planned.
type RebootStatus struct {
	Needed     bool      `json:"needed"` // an installed update waits for it
	At         time.Time `json:"at"`     // when one is planned; zero: not
	Restarting bool      `json:"restarting,omitempty"`
	Busy       string    `json:"busy,omitempty"` // what it would wait for now
	// Alone are containers Docker would leave stopped. Zyphron starts them
	// again after a restart planned here.
	Alone []string `json:"alone"`
}

// DiskAsk asks about local images. Keep are images releases may need again;
// only with Clean anything is removed.
type DiskAsk struct {
	Keep  []string `json:"keep,omitempty"`
	Clean bool     `json:"clean,omitempty"`
	All   bool     `json:"all,omitempty"` // also those Zyphron did not pull
}

// DiskStatus is what Docker's images take on the disk.
type DiskStatus struct {
	Images      int   `json:"images"`
	Bytes       int64 `json:"bytes"`
	Unused      int   `json:"unused"` // nothing needs them; they can be pulled again or have no name left
	UnusedBytes int64 `json:"unused_bytes"`
	Others      int   `json:"others"` // nothing needs these either, but Zyphron did not pull them
	OthersBytes int64 `json:"others_bytes"`
	Cleaning    bool  `json:"cleaning,omitempty"` // unused ones are being removed
}

// ExistingAsk names an app that runs here without Zyphron: a Compose project,
// or "container:<name>". Empty lists them.
type ExistingAsk struct {
	App string `json:"app,omitempty"`
}

// ExistingApp is an app Zyphron did not start.
type ExistingApp struct {
	App        string          `json:"app"`
	Name       string          `json:"name"`
	Containers []ContainerInfo `json:"containers"`
}

// PowerAsk stops or starts a container Zyphron did not make.
type PowerAsk struct {
	Container string `json:"container"`
	Start     bool   `json:"start,omitempty"`
	// Adopted are the containers a project looks after, whatever they are called
	// now: they are not to be stopped.
	Adopted []Adopted `json:"adopted,omitempty"`
}

// Answer is the agent's reply to an Ask.
type Answer struct {
	Error      string          `json:"error,omitempty"`
	Containers []ContainerInfo `json:"containers,omitempty"`
	Logs       *LogAnswer      `json:"logs,omitempty"`
	Backup     *BackupStatus   `json:"backup,omitempty"`
	Existing   []ExistingApp   `json:"existing,omitempty"`
	Reboot     *RebootStatus   `json:"reboot,omitempty"`
	Disk       *DiskStatus     `json:"disk,omitempty"`
	Update     *UpdateStatus   `json:"update,omitempty"`
	Drill      *DrillStatus    `json:"drill,omitempty"`
	// Found is the asked app in full, a list of compose.Found.
	Found json.RawMessage `json:"found,omitempty"`
}

// What a BackupAsk can start.
const (
	BackupRun      = "run"
	BackupTest     = "test"
	BackupRestore  = "restore" // into a new database, next to the live one
	BackupSetup    = "setup"
	BackupAdd      = "add"      // back up a database that is not yet
	BackupPassword = "password" // tell the password that opens the backups
	BackupDrop     = "drop"     // stop backing something up
)

// BackupAsk asks for the state of the backups.
type BackupAsk struct {
	Start    string `json:"start,omitempty"`
	Database string `json:"database,omitempty"` // for a restore
	Snapshot string `json:"snapshot,omitempty"` // "" for the latest

	Setup *BackupSetupAsk `json:"setup,omitempty"`
}

// BackupSetupAsk says where backups go. The agent keeps the secrets; the server
// only passes them on.
type BackupSetupAsk struct {
	Where    string `json:"where"` // an S3 bucket's URL, or a folder on the server
	KeyID    string `json:"key_id,omitempty"`
	Secret   string `json:"secret,omitempty"`
	Password string `json:"password,omitempty"` // of backups that are there already; "" makes one
}

// BackupStatus is how the backups are.
type BackupStatus struct {
	Set       bool     `json:"set"`               // there are backup settings
	Problem   string   `json:"problem,omitempty"` // with the settings or the repository
	Where     string   `json:"where,omitempty"`   // the repository, without any password
	Schedule  string   `json:"schedule,omitempty"`
	Test      string   `json:"test_schedule,omitempty"`
	Timezone  string   `json:"timezone,omitempty"`
	Databases []string `json:"databases"`
	Files     []string `json:"files"` // paths and volumes
	// Uncovered are databases, volumes and folders of apps that run here and are in
	// no backup.
	Uncovered []string `json:"uncovered"`
	Managed   bool     `json:"managed"` // set up from the dashboard, which may change it
	// Password opens the backups. It is only in the answer to its question.
	Password string `json:"password,omitempty"`
	Running  string `json:"running,omitempty"`
	Queued   string `json:"queued,omitempty"`

	Backup JobRun `json:"backup"`
	Tested JobRun `json:"tested"`
	// Snapshots are the newest first; At is when they were listed.
	Snapshots []BackupSnapshot `json:"snapshots"`
	At        time.Time        `json:"at,omitzero"`
}

// JobRun is the last run of something regular.
type JobRun struct {
	Ran     time.Time `json:"ran,omitzero"`
	OK      time.Time `json:"ok,omitzero"` // the last that passed
	Failing bool      `json:"failing,omitempty"`
}

// BackupSnapshot is one backup of a database, or of the files.
type BackupSnapshot struct {
	ID       string    `json:"id"`
	At       time.Time `json:"at"`
	Database string    `json:"database,omitempty"` // "": the files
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
