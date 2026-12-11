package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// SpecHash returns the canonical hash of a spec, in the form "sha256:<hex>".
//
// It is the drift signal: the emitter stamps it on every object it creates, and a
// live object whose annotation no longer matches the definition's hash has been
// edited by something other than krow.
//
// Canonicality comes from the spec's own shape rather than from a normalisation
// pass. DefinitionSpec contains no maps (Go would emit them in sorted key order
// anyway), no timestamps, no product-minted identifiers and no derived state, so
// encoding/json emits struct fields in declaration order and the same spec always
// produces the same bytes. That is a property the model has to keep: adding a map,
// a time.Time or a pointer-to-random to the spec would quietly break drift detection
// rather than fail a test.
func SpecHash(spec DefinitionSpec) (string, error) {
	body, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("marshal spec for hashing: %w", err)
	}
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ContentHash returns a short hash of arbitrary content, used to name immutable
// ConfigMaps. Sixteen hex characters — 64 bits — because these names live in a
// single namespace alongside a few hundred siblings, and a full 64-character name
// eats the 253-character object-name budget for no benefit.
func ContentHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])[:16]
}
