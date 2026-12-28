// Package caddy knows which build of Zyphron's Caddy this source describes.
package caddy

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
)

//go:embed Dockerfile
var dockerfile []byte

//go:embed graceful-reload.patch
var gracefulReload []byte

//go:embed shed-when-full.patch
var shedWhenFull []byte

// Tag names the image after what it is made from, so that a new version of
// Zyphron replaces a running Caddy only when Caddy really changed.
// scripts/caddy-tag.sh says the same to the workflows that publish it.
func Tag() string {
	h := sha256.New()
	for _, b := range [][]byte{dockerfile, gracefulReload, shedWhenFull} {
		h.Write(b)
	}
	return "c" + hex.EncodeToString(h.Sum(nil))[:12]
}
