// Package resolve turns a runtime selector into a digest-pinned image reference.
//
// Two implementations, and neither one builds anything:
//
//   - Catalog reads the digest the catalog file already recorded. No registry call, so
//     saving a definition works in an air-gapped cluster and does not depend on
//     Docker Hub being up.
//   - Passthrough accepts a user-supplied digest-pinned reference as-is.
//
// Both set Verified=false, and that is not laziness — it is the honest answer. Neither
// one contacted a registry, so neither one knows the digest still exists. Recording
// "verified" for an unchecked reference would make a later ErrImagePull inexplicable.
// A verifying resolver is a registry client (go-containerregistry) and belongs behind
// the same interface; the phase-2 building resolver belongs there too, which is why
// ImageRequest carries the code and the dependencies it would need.
package resolve

import (
	"context"
	"fmt"
	"strings"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Catalog resolves through the runtime catalog.
type Catalog struct {
	Lookup func(name string) (model.RuntimeDescriptor, bool)
}

var _ port.ImageResolver = (*Catalog)(nil)

// New returns a resolver over a catalog lookup function.
//
// A function rather than the *catalog.Loader, so this package does not depend on the
// loader and the resolver stays testable with a map.
func New(lookup func(string) (model.RuntimeDescriptor, bool)) *Catalog {
	return &Catalog{Lookup: lookup}
}

// Resolve returns repository@digest for the requested purpose.
func (c *Catalog) Resolve(_ context.Context, req port.ImageRequest) (port.ResolvedImage, error) {
	switch req.Runtime.Kind {
	case model.RuntimeCustomImage:
		// A user-supplied reference. Digest-pinned is checked here as well as in
		// Validate, because this is the last point before the reference reaches a
		// manifest and a tag would mean the archive records a digest nobody chose.
		if !strings.Contains(req.Runtime.Image, "@sha256:") {
			return port.ResolvedImage{}, fmt.Errorf(
				"resolve %q: a custom image must be pinned by digest: %w",
				req.Runtime.Image, port.ErrImageUnresolvable)
		}
		_, digest, _ := strings.Cut(req.Runtime.Image, "@")
		return port.ResolvedImage{
			Reference: req.Runtime.Image,
			Digest:    digest,
			Source:    "user",
			Verified:  false,
		}, nil

	case model.RuntimeCatalog:
		rt, ok := c.Lookup(req.Runtime.Ref)
		if !ok {
			return port.ResolvedImage{}, fmt.Errorf(
				"resolve runtime %q: %w", req.Runtime.Ref, port.ErrRuntimeUnknown)
		}
		ref := rt.Spec.Image
		if req.Purpose == port.ImagePurposeDeps {
			// Usually a different image from the main one: distroless runtimes ship no
			// package manager, so the install step needs the -dev variant. That is why
			// DependencySupport has its own ImageRef rather than reusing Spec.Image.
			if rt.Spec.Dependencies.Manager == model.DependencyManagerNone {
				return port.ResolvedImage{}, fmt.Errorf(
					"resolve dependency image for runtime %q: it declares no package manager: %w",
					req.Runtime.Ref, port.ErrImageUnresolvable)
			}
			ref = rt.Spec.Dependencies.Image
		}
		if ref.Repository == "" || !strings.HasPrefix(ref.Digest, "sha256:") {
			// The catalog loader validates this, so reaching it means a descriptor was
			// loaded by something that skipped validation.
			return port.ResolvedImage{}, fmt.Errorf(
				"resolve runtime %q: catalog entry has no digest-pinned image: %w",
				req.Runtime.Ref, port.ErrImageUnresolvable)
		}
		return port.ResolvedImage{
			Reference: ref.Repository + "@" + ref.Digest,
			Digest:    ref.Digest,
			Source:    "catalog",
			Verified:  false,
		}, nil

	default:
		return port.ResolvedImage{}, fmt.Errorf(
			"resolve: unknown runtime kind %q: %w", req.Runtime.Kind, port.ErrImageUnresolvable)
	}
}
