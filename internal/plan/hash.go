package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// SpecHash identifies a container's full spec. Equal specs hash equally;
// encoding/json sorts map keys, so env insertion order does not matter. Update
// is left out: it says how to roll out a change and is not one itself.
func (c Container) SpecHash() string {
	c.Update = ""
	b, err := json.Marshal(c)
	if err != nil {
		// Container holds only JSON-safe types; this cannot happen.
		panic("plan: marshal container: " + err.Error())
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
