package backups

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestDiscoverTTL_StaleReadDoesNotBlock: with a DiscoverTTL set, a read inside
// the TTL does not re-scan archives, and a stale read returns the audit rows
// immediately while a background pass picks the new archive up.
func TestDiscoverTTL_StaleReadDoesNotBlock(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	dir := t.TempDir()
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("backup-demo-20260101-000000.tar.gz")

	svc := &Local{Store: st, ArchiveDir: dir, DiscoverTTL: time.Hour}
	rows, err := svc.List(ctx, 10)
	if err != nil {
		t.Fatalf("List (first, synchronous): %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("first List rows = %d, want 1", len(rows))
	}

	// Inside the TTL: no discovery, the new file is not recorded.
	write("backup-demo-20260101-010000.tar.gz")
	rows, err = svc.List(ctx, 10)
	if err != nil {
		t.Fatalf("List (within TTL): %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("List within TTL rows = %d, want 1 (no re-discovery)", len(rows))
	}

	// Make the cache stale: the read must return immediately and the refresh
	// happens in the background.
	svc.discMu.Lock()
	svc.discLast = time.Now().Add(-2 * time.Hour)
	svc.discMu.Unlock()
	start := time.Now()
	if _, err := svc.List(ctx, 10); err != nil {
		t.Fatalf("List (stale): %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("stale read blocked for %s, want immediate return", d)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		rows, err := st.ListBackups(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background discovery did not record the new archive in time (rows=%d)", len(rows))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestBackupArtifactInventory covers the one-query dedupe set discovery uses
// instead of a LIKE scan per object: filenames plus every comma-separated
// archive path and its basename.
func TestBackupArtifactInventory(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.RecordDiscoveredBackupArtifact(ctx, "backup-demo.tar.gz", "backup-demo.tar.gz", 1, StatusSucceeded, "", "demo"); err != nil {
		t.Fatalf("record store artifact: %v", err)
	}
	id, err := st.CreateBackup(ctx, "other", 1)
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	if err := st.FinishBackup(ctx, id, StatusSucceeded, "/archive/other.tar.gz,/archive/second.tar.gz", ""); err != nil {
		t.Fatalf("FinishBackup: %v", err)
	}
	inv, err := st.BackupArtifactInventory(ctx)
	if err != nil {
		t.Fatalf("BackupArtifactInventory: %v", err)
	}
	for _, k := range []string{"backup-demo.tar.gz", "/archive/other.tar.gz", "other.tar.gz", "second.tar.gz"} {
		if !inv[k] {
			t.Errorf("inventory missing %q (got %v)", k, inv)
		}
	}
}
