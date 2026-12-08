package runtime

// Labels Zyphron puts on containers it owns. Containers without
// LabelManaged=true are never stopped, removed or recreated.
const (
	LabelManaged = "art.zyphron.managed"
	LabelSystem  = "art.zyphron.system"  // bootstrap components from system.yaml
	LabelService = "art.zyphron.service" // the plan service (or container) identity
	LabelSpec    = "art.zyphron.spec"    // spec hash of a plain container
	LabelRelease = "art.zyphron.release" // release id of a service version container
	// LabelScope separates runtimes that share one Docker (tests running
	// agents side by side). A Docker with a Scope sees only containers with
	// that scope; one without sees only containers without the label.
	LabelScope = "art.zyphron.scope"
)
