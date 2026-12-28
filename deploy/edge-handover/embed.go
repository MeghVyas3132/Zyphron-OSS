// Package edgehandover holds the scripts that move ports 80 and 443 between two
// Caddys, for the update that replaces Zyphron's.
package edgehandover

import _ "embed"

// Scripts by file name.
var (
	//go:embed handover.sh
	Handover []byte
	//go:embed replace.sh
	Replace []byte
)
