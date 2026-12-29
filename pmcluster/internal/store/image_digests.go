package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ImageDigest is one row of a stack's image digest lockfile: the tag
// reference that was resolved and the digest it resolved to. On deploy an
// unchanged image_ref reuses digest; a changed reference re-resolves.
type ImageDigest struct {
	StackName  string
	Service    string
	ImageRef   string
	Digest     string
	ResolvedAt int64
}

// ErrImageDigestNotFound is returned when a stack/service has no lockfile row.
var ErrImageDigestNotFound = errors.New("stack image digest not found")

// StackImageDigest returns the stored digest lock for one service.
func (s *Store) StackImageDigest(ctx context.Context, stackName, service string) (*ImageDigest, error) {
	var d ImageDigest
	err := s.conn().QueryRowContext(ctx,
		`SELECT stack_name, service, image_ref, digest, resolved_at
		 FROM stack_image_digests WHERE stack_name = ? AND service = ?`,
		stackName, service,
	).Scan(&d.StackName, &d.Service, &d.ImageRef, &d.Digest, &d.ResolvedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrImageDigestNotFound
		}
		return nil, fmt.Errorf("query stack image digest: %w", err)
	}
	return &d, nil
}

// ListStackImageDigests returns every lockfile row for a stack ordered by
// service name.
func (s *Store) ListStackImageDigests(ctx context.Context, stackName string) ([]*ImageDigest, error) {
	rows, err := s.conn().QueryContext(ctx,
		`SELECT stack_name, service, image_ref, digest, resolved_at
		 FROM stack_image_digests WHERE stack_name = ? ORDER BY service`,
		stackName,
	)
	if err != nil {
		return nil, fmt.Errorf("query stack image digests: %w", err)
	}
	defer rows.Close()
	var out []*ImageDigest
	for rows.Next() {
		var d ImageDigest
		if err := rows.Scan(&d.StackName, &d.Service, &d.ImageRef, &d.Digest, &d.ResolvedAt); err != nil {
			return nil, fmt.Errorf("scan stack image digest: %w", err)
		}
		out = append(out, &d)
	}
	return out, rows.Err()
}

// UpsertStackImageDigest records (or replaces) the lockfile entry for a
// stack/service. The stack row must exist (foreign key) — a deploy records the
// stack before/persists the lockfile alongside it.
func (s *Store) UpsertStackImageDigest(ctx context.Context, d *ImageDigest) error {
	if d.ResolvedAt == 0 {
		d.ResolvedAt = time.Now().Unix()
	}
	_, err := s.conn().ExecContext(ctx,
		`INSERT INTO stack_image_digests (stack_name, service, image_ref, digest, resolved_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT (stack_name, service) DO UPDATE SET
		   image_ref = excluded.image_ref,
		   digest = excluded.digest,
		   resolved_at = excluded.resolved_at`,
		d.StackName, d.Service, d.ImageRef, d.Digest, d.ResolvedAt,
	)
	if err != nil {
		return fmt.Errorf("upsert stack image digest: %w", err)
	}
	return nil
}

// DeleteStackImageDigests removes every lockfile row for a stack (used when a
// stack is removed; the FK cascade covers most paths, this is explicit).
func (s *Store) DeleteStackImageDigests(ctx context.Context, stackName string) error {
	if _, err := s.conn().ExecContext(ctx,
		`DELETE FROM stack_image_digests WHERE stack_name = ?`, stackName); err != nil {
		return fmt.Errorf("delete stack image digests: %w", err)
	}
	return nil
}
