package stacks

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/manifest"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/registrypin"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
)

// imagePinner implements manifest.ImageResolver against a stack's digest
// lockfile. An unchanged image reference (registry/repo:tag) reuses the stored
// digest without contacting the registry; a changed reference re-resolves and
// records a pending lockfile update that Commit persists.
type imagePinner struct {
	store   *store.Store
	stack   string
	source  registrypin.DigestResolver
	pending map[string]*store.ImageDigest
}

// newImagePinner returns a pinner for the stack, or nil when no registry
// resolver / store is configured (tests and standalone renders).
func (s *Service) newImagePinner(stack string) manifest.ImageResolver {
	if s.ImageDigests == nil || s.Store == nil {
		return nil
	}
	return &imagePinner{
		store:   s.Store,
		stack:   stack,
		source:  s.ImageDigests,
		pending: map[string]*store.ImageDigest{},
	}
}

// ResolveImage resolves one service's image reference to repo:tag@sha256:…
func (p *imagePinner) ResolveImage(ctx context.Context, serviceName, imageRef string) (string, error) {
	ref, err := registrypin.ParseRef(imageRef)
	if err != nil {
		return "", err
	}
	if ref.Digest != "" {
		// Already explicitly pinned by the manifest: leave it as written.
		return imageRef, nil
	}
	if d, ok := p.pending[serviceName]; ok && d.ImageRef == ref.Key {
		return ref.Pinned(d.Digest), nil
	}
	row, err := p.store.StackImageDigest(ctx, p.stack, serviceName)
	switch {
	case err == nil:
		if row.ImageRef == ref.Key && strings.TrimSpace(row.Digest) != "" {
			return ref.Pinned(row.Digest), nil
		}
	case !errors.Is(err, store.ErrImageDigestNotFound):
		return "", fmt.Errorf("read image lockfile: %w", err)
	}

	digest, err := p.source.ResolveDigest(ctx, imageRef)
	if err != nil {
		return "", err
	}
	digest = strings.TrimSpace(digest)
	if digest == "" {
		return "", fmt.Errorf("registry returned an empty digest")
	}
	if !strings.HasPrefix(digest, "sha256:") {
		digest = "sha256:" + digest
	}
	p.pending[serviceName] = &store.ImageDigest{
		StackName: p.stack,
		Service:   serviceName,
		ImageRef:  ref.Key,
		Digest:    digest,
	}
	return ref.Pinned(digest), nil
}

// Commit persists pending lockfile updates. It is a no-op when nothing new was
// resolved (every deploy of an unchanged stack).
func (p *imagePinner) Commit(ctx context.Context) error {
	if p == nil || len(p.pending) == 0 {
		return nil
	}
	services := make([]string, 0, len(p.pending))
	for svc := range p.pending {
		services = append(services, svc)
	}
	sort.Strings(services)
	for _, svc := range services {
		if err := p.store.UpsertStackImageDigest(ctx, p.pending[svc]); err != nil {
			return fmt.Errorf("persist image digest lockfile for %s/%s: %w", p.stack, svc, err)
		}
	}
	p.pending = map[string]*store.ImageDigest{}
	return nil
}
