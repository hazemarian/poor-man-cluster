package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/errs"
)

// Backup is one row in the backups audit table.
type Backup struct {
	ID           int64
	StackName    sql.NullString
	Revision     sql.NullInt64
	Status       string
	ArchivePaths string
	ErrorMessage string
	StartedAt    int64
	FinishedAt   sql.NullInt64
}

// ErrBackupNotFound is returned by Backup when no row matches.
// Aliases errs.ErrBackupNotFound.
var ErrBackupNotFound = errs.ErrBackupNotFound

// CreateBackup inserts a new pending backup row and returns its id. The
// caller updates it later via FinishBackup once the offen exec returns.
func (s *Store) CreateBackup(ctx context.Context, stackName string, revision int64) (int64, error) {
	now := time.Now().Unix()
	var stack sql.NullString
	var rev sql.NullInt64
	if stackName != "" {
		stack = sql.NullString{String: stackName, Valid: true}
	}
	if revision != 0 {
		rev = sql.NullInt64{Int64: revision, Valid: true}
	}
	res, err := s.conn().ExecContext(ctx,
		`INSERT INTO backups (stack_name, revision, status, started_at) VALUES (?, ?, 'pending', ?)`,
		stack, rev, now,
	)
	if err != nil {
		return 0, fmt.Errorf("insert backup: %w", err)
	}
	return res.LastInsertId()
}

// FinishBackup marks an in-flight backup as succeeded or failed and
// records the resulting archive list (or error message).
func (s *Store) FinishBackup(ctx context.Context, id int64, status, archivePaths, errorMessage string) error {
	_, err := s.conn().ExecContext(ctx,
		`UPDATE backups
		    SET status = ?, archive_paths = ?, error_message = ?, finished_at = ?
		  WHERE id = ?`,
		status, archivePaths, errorMessage, time.Now().Unix(), id,
	)
	if err != nil {
		return fmt.Errorf("update backup %d: %w", id, err)
	}
	return nil
}

// RecordDiscoveredBackup inserts a row for an archive the daemon found on
// disk (a scheduled offen run that never passed through Trigger). It is
// idempotent: the partial unique index on filename makes a second record
// for the same tarball a no-op. The archive path is stored verbatim.
func (s *Store) RecordDiscoveredBackup(ctx context.Context, filename, archivePath string, at int64) error {
	return s.RecordDiscoveredBackupStatus(ctx, filename, archivePath, at, "succeeded", "")
}

// RecordDiscoveredBackupStatus is RecordDiscoveredBackup with an explicit
// status and note. Discovery uses it to avoid recording a scheduled run as
// succeeded when its offsite copy is provably absent: the offen agent writes
// the local copy before it attempts the offsite copy, so an archive on disk
// says nothing about the offsite leg. INSERT OR IGNORE keeps this idempotent —
// an existing row is never downgraded or upgraded by a later pass.
func (s *Store) RecordDiscoveredBackupStatus(ctx context.Context, filename, archivePath string, at int64, status, note string) error {
	return s.RecordDiscoveredBackupArtifact(ctx, filename, archivePath, at, status, note, "")
}

// RecordDiscoveredBackupArtifact is RecordDiscoveredBackupStatus that also
// attributes the row to a stack.
//
// A per-stack artifact (backup-<node>-<ts>-stack-<stack>.tar.gz) belongs to
// exactly one app, so the console's per-stack backup list can show it. The
// stack is derived from the filename, never guessed from the contents: an
// archive whose name does not carry a stack stays a whole-node run, which is
// what the offen agents produce.
func (s *Store) RecordDiscoveredBackupArtifact(ctx context.Context, filename, archivePath string, at int64, status, note, stackName string) error {
	var stack sql.NullString
	if stackName != "" {
		stack = sql.NullString{String: stackName, Valid: true}
	}
	_, err := s.conn().ExecContext(ctx,
		`INSERT OR IGNORE INTO backups (filename, stack_name, status, archive_paths, error_message, started_at, finished_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		filename, stack, status, archivePath, note, at, at,
	)
	if err != nil {
		return fmt.Errorf("record discovered backup %s: %w", filename, err)
	}
	return nil
}

// BackupExistsByPath reports whether any row already references the given
// archive path. Used by discovery to avoid double-recording a tarball that
// an on-demand Trigger already captured (those rows carry an empty
// filename, so the filename unique index alone cannot catch them).
func (s *Store) BackupExistsByPath(ctx context.Context, archivePath string) (bool, error) {
	var n int
	err := s.conn().QueryRowContext(ctx,
		`SELECT COUNT(1) FROM backups WHERE archive_paths LIKE '%' || ? || '%'`,
		archivePath,
	).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("query backup path: %w", err)
	}
	return n > 0, nil
}

// BackupArtifactInventory returns the set of artifact identifiers already
// present in the backups audit table: every row's filename, plus each
// comma-separated archive path and its basename. Discovery loads this once per
// pass; the old per-object BackupExistsByPath query is a LIKE scan over the
// whole table, so discovery was O(objects × rows) — on a 20k-row backups table
// one console stack page spent ~10s of CPU there alone. The table is small and
// reads are cheap; loading it once turns that quadratic pass linear.
func (s *Store) BackupArtifactInventory(ctx context.Context) (map[string]bool, error) {
	rows, err := s.conn().QueryContext(ctx,
		`SELECT COALESCE(filename, ''), COALESCE(archive_paths, '') FROM backups`)
	if err != nil {
		return nil, fmt.Errorf("query backup inventory: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var filename, paths string
		if err := rows.Scan(&filename, &paths); err != nil {
			return nil, fmt.Errorf("scan backup inventory: %w", err)
		}
		if filename != "" {
			out[filename] = true
		}
		for _, p := range strings.Split(paths, ",") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			out[p] = true
			if base := filepath.Base(p); base != "." && base != "/" {
				out[base] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate backup inventory: %w", err)
	}
	return out, nil
}

// Backup fetches one backup row by id.
func (s *Store) Backup(ctx context.Context, id int64) (*Backup, error) {
	var b Backup
	err := s.conn().QueryRowContext(ctx,
		`SELECT id, stack_name, revision, status, archive_paths, error_message, started_at, finished_at
		   FROM backups WHERE id = ?`, id,
	).Scan(&b.ID, &b.StackName, &b.Revision, &b.Status, &b.ArchivePaths, &b.ErrorMessage, &b.StartedAt, &b.FinishedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrBackupNotFound
		}
		return nil, fmt.Errorf("query backup: %w", err)
	}
	return &b, nil
}

// ListBackupsOlderThan returns backups whose run started strictly before the
// given unix time, oldest first. Used by the retention prune.
func (s *Store) ListBackupsOlderThan(ctx context.Context, before int64) ([]*Backup, error) {
	rows, err := s.conn().QueryContext(ctx,
		`SELECT id, stack_name, revision, status, archive_paths, error_message, started_at, finished_at
		   FROM backups WHERE started_at < ? ORDER BY started_at ASC, id ASC`, before,
	)
	if err != nil {
		return nil, fmt.Errorf("query old backups: %w", err)
	}
	defer rows.Close()
	var out []*Backup
	for rows.Next() {
		var b Backup
		if err := rows.Scan(&b.ID, &b.StackName, &b.Revision, &b.Status, &b.ArchivePaths, &b.ErrorMessage, &b.StartedAt, &b.FinishedAt); err != nil {
			return nil, fmt.Errorf("scan backup: %w", err)
		}
		out = append(out, &b)
	}
	return out, rows.Err()
}

// DeleteBackup removes one backup audit row. Returns ErrBackupNotFound when
// no row matches.
func (s *Store) DeleteBackup(ctx context.Context, id int64) error {
	res, err := s.conn().ExecContext(ctx, `DELETE FROM backups WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete backup %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrBackupNotFound
	}
	return nil
}

// ListBackups returns the most recent backups, newest first. limit <= 0
// returns all rows.
func (s *Store) ListBackups(ctx context.Context, limit int) ([]*Backup, error) {
	q := `SELECT id, stack_name, revision, status, archive_paths, error_message, started_at, finished_at
	        FROM backups ORDER BY started_at DESC, id DESC`
	args := []any{}
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.conn().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("query backups: %w", err)
	}
	defer rows.Close()
	var out []*Backup
	for rows.Next() {
		var b Backup
		if err := rows.Scan(&b.ID, &b.StackName, &b.Revision, &b.Status, &b.ArchivePaths, &b.ErrorMessage, &b.StartedAt, &b.FinishedAt); err != nil {
			return nil, fmt.Errorf("scan backup: %w", err)
		}
		out = append(out, &b)
	}
	return out, rows.Err()
}

// ListBackupsForStack returns backups associated with a specific stack,
// newest first. Cluster-wide (whole-disk) runs — rows with no stack name —
// are included because they capture every stack's data; the caller renders
// them as covering the stack.
func (s *Store) ListBackupsForStack(ctx context.Context, stackName string) ([]*Backup, error) {
	rows, err := s.conn().QueryContext(ctx,
		`SELECT id, stack_name, revision, status, archive_paths, error_message, started_at, finished_at
		   FROM backups WHERE stack_name = ? OR stack_name IS NULL ORDER BY started_at DESC, id DESC`, stackName,
	)
	if err != nil {
		return nil, fmt.Errorf("query backups for stack: %w", err)
	}
	defer rows.Close()
	var out []*Backup
	for rows.Next() {
		var b Backup
		if err := rows.Scan(&b.ID, &b.StackName, &b.Revision, &b.Status, &b.ArchivePaths, &b.ErrorMessage, &b.StartedAt, &b.FinishedAt); err != nil {
			return nil, fmt.Errorf("scan backup: %w", err)
		}
		out = append(out, &b)
	}
	return out, rows.Err()
}

// AttributeUnnamedBackups names rows recorded before discovery attributed
// artifacts to their stack, and returns how many it named.
//
// The artifacts themselves name the stack (backup-<node>-<ts>-stack-<app>.tar.gz);
// only the row lost it. Without the backfill the console's per-stack view and
// restore-by-stack stay blind to history that is perfectly restorable — measured
// on 2026-11-15: 1639 of 1770 rows carried no stack at all.
func (s *Store) AttributeUnnamedBackups(ctx context.Context, name func(filename string) string) (int, error) {
	rows, err := s.conn().QueryContext(ctx,
		`SELECT id, filename FROM backups
		  WHERE stack_name IS NULL OR stack_name = ''`)
	if err != nil {
		return 0, fmt.Errorf("list unnamed backups: %w", err)
	}
	type ref struct {
		id  int64
		key string
	}
	var todo []ref
	for rows.Next() {
		var r ref
		if serr := rows.Scan(&r.id, &r.key); serr != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan unnamed backup: %w", serr)
		}
		todo = append(todo, r)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	named := 0
	for _, r := range todo {
		stack := name(r.key)
		if stack == "" {
			continue
		}
		if _, uerr := s.conn().ExecContext(ctx,
			`UPDATE backups SET stack_name = ? WHERE id = ?`, stack, r.id); uerr != nil {
			return named, fmt.Errorf("name backup %d: %w", r.id, uerr)
		}
		named++
	}
	return named, nil
}

// ArtifactRecord is one archived stack as the node that took it reports it.
//
// This exists because the table used to be filled by discovery — a scan that ran
// only when somebody opened the backups page, and that recorded artifacts from the
// object store without their stack (1639 of 1770 rows on 2026-11-15). The agent
// knows all of this the moment the upload is confirmed; it should say so then.
type ArtifactRecord struct {
	Stack     string `json:"stack"`
	Node      string `json:"node"`
	Archive   string `json:"archive"`
	Status    string `json:"status"`
	Note      string `json:"note,omitempty"`
	Files     int    `json:"files"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

// RecordArtifact writes the row for an archive the node just shipped. Idempotent
// on the filename, so a retry (or discovery running later over the same object)
// updates the row instead of duplicating it, and a row that lacked its stack
// gains it.
func (s *Store) RecordArtifact(ctx context.Context, r ArtifactRecord) error {
	if r.Archive == "" {
		return fmt.Errorf("record artifact: empty archive name")
	}
	status := r.Status
	if status == "" {
		status = "succeeded"
	}
	at := r.CreatedAt
	if at == 0 {
		at = time.Now().Unix()
	}
	var stack any
	if r.Stack != "" {
		stack = r.Stack
	}
	note := r.Note
	if note == "" && r.Files > 0 {
		note = fmt.Sprintf("%d file(s), %d byte(s)", r.Files, r.Bytes)
	}
	// INSERT OR IGNORE then UPDATE rather than an upsert: the unique index on
	// filename is partial (WHERE filename != ''), and SQLite requires a conflict
	// target to repeat that predicate — a detail that fails at write time, on the
	// one path that must not fail.
	if _, err := s.conn().ExecContext(ctx,
		`INSERT OR IGNORE INTO backups (filename, stack_name, status, archive_paths, error_message, started_at, finished_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		r.Archive, stack, status, r.Archive, note, at, at,
	); err != nil {
		return fmt.Errorf("record artifact %s: %w", r.Archive, err)
	}
	if _, err := s.conn().ExecContext(ctx,
		`UPDATE backups SET stack_name = COALESCE(?, stack_name), status = ?, error_message = ?
		  WHERE filename = ?`,
		stack, status, note, r.Archive,
	); err != nil {
		return fmt.Errorf("record artifact %s: %w", r.Archive, err)
	}
	return nil
}
