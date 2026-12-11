package ui

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"sync"
)

// Asset URLs carry a content fingerprint, so the browser cache can be told to keep them for a
// long time without that becoming a trap.
//
// The two halves have to agree, and before this they did not. Assets are served with
// `cache-control: public, max-age=3600` on the reasoning that they are embedded in the binary and
// change only with it — which is true, and still means an hour during which a rebuilt binary
// serves new HTML against a stylesheet the browser refuses to re-fetch. The result is a layout
// that looks broken and a developer who concludes their CSS is wrong; it cost exactly that here,
// and a `Ctrl+Shift+R` is not a fix, it is a thing you have to already know.
//
// A fingerprint in the query string makes the URL change whenever the bytes do, so the long cache
// applies to something immutable and a rebuild is picked up on the next ordinary reload.
//
// Computed once from the embedded copy: there is no file to stat and no reason to hash twice.
var assetVersions sync.Map // path -> "?v=<hash>"

// AssetURL returns the cache-busted path for an embedded asset.
//
// The suffix is empty when the asset cannot be read, which leaves a plain, working URL: a missing
// fingerprint should cost a stale cache at worst, never a broken page.
func AssetURL(name string) string {
	if v, ok := assetVersions.Load(name); ok {
		return "/assets/" + name + v.(string)
	}
	suffix := ""
	if body, err := fs.ReadFile(assetsFS, "assets/"+name); err == nil {
		sum := sha256.Sum256(body)
		// Eight hex characters. This distinguishes builds, it does not have to resist anyone.
		suffix = "?v=" + hex.EncodeToString(sum[:])[:8]
	}
	assetVersions.Store(name, suffix)
	return "/assets/" + name + suffix
}
