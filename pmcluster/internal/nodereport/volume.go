package nodereport

// Volume checks: the node's own answer to "is this host directory there?".
//
// The leader knows which directories each machine needs (clustersnapshot's
// volume_prep); only the node can stat its own disk. The decision below is the
// one part with a rule in it, and the rule is the volume repair's: a missing
// directory whose parent exists is data that was removed, not a first deploy.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The exact states a volume check reports.
const (
	VolumePresent = "present"
	VolumeCreated = "created"
	VolumeRefused = "refused"
)

// VolumeCheck is one host directory and what the node decided to do with it.
type VolumeCheck struct {
	Path  string `json:"path"`
	State string `json:"state"`
}

// VolumeFS is the filesystem surface a volume check uses, so the decision can be
// tested without a real disk.
type VolumeFS interface {
	Stat(path string) (fs.FileInfo, error)
	MkdirAll(path string, perm fs.FileMode) error
}

// OSVolumeFS is VolumeFS on the real filesystem.
type OSVolumeFS struct{}

func (OSVolumeFS) Stat(path string) (fs.FileInfo, error) { return os.Stat(path) }

func (OSVolumeFS) MkdirAll(path string, perm fs.FileMode) error {
	return os.MkdirAll(path, perm)
}

// volumeDirMode is the mode a created volume directory gets.
const volumeDirMode fs.FileMode = 0o755

// CheckVolumes stats each requested host path and creates the ones that are safe
// to create.
//
// A path that exists as a directory is present. A missing path is created only
// when its parent directory is also missing: that is a first deploy, and
// MkdirAll builds the chain. A missing path whose parent exists is refused and
// left alone, because the directory was there and its contents were removed —
// recreating it would boot the app on an empty database.
//
// Relative paths and duplicates are dropped; output is sorted by path.
func CheckVolumes(paths []string, vfs VolumeFS) []VolumeCheck {
	if vfs == nil {
		vfs = OSVolumeFS{}
	}
	seen := make(map[string]struct{}, len(paths))
	created := make([]string, 0, len(paths))
	out := make([]VolumeCheck, 0, len(paths))
	for _, p := range paths {
		p = filepath.Clean(strings.TrimSpace(p))
		if !filepath.IsAbs(p) {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		state := checkVolume(p, vfs, created)
		if state == VolumeCreated {
			created = append(created, p)
		}
		out = append(out, VolumeCheck{Path: p, State: state})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// checkVolume decides one path. created is what this pass has already created,
// so a second requested path nested under a freshly created directory is created
// rather than refused: its parent exists because this pass made it, not because
// anything was deleted.
func checkVolume(p string, vfs VolumeFS, created []string) string {
	fi, err := vfs.Stat(p)
	switch {
	case err == nil && fi.IsDir():
		return VolumePresent
	case err == nil:
		// A file sits where the directory belongs; it is never replaced.
		return VolumeRefused
	case !errors.Is(err, fs.ErrNotExist):
		// The path may exist and be unreadable; creating it would be a guess.
		return VolumeRefused
	}
	parent := filepath.Dir(p)
	if _, perr := vfs.Stat(parent); perr == nil {
		if createdBy(parent, created) {
			return volumeCreate(p, vfs)
		}
		return VolumeRefused
	} else if !errors.Is(perr, fs.ErrNotExist) {
		return VolumeRefused
	}
	return volumeCreate(p, vfs)
}

func volumeCreate(p string, vfs VolumeFS) string {
	if err := vfs.MkdirAll(p, volumeDirMode); err != nil {
		return VolumeRefused
	}
	return VolumeCreated
}

// createdBy reports whether p is one of the directories this pass created, or
// lives under one.
func createdBy(p string, created []string) bool {
	for _, c := range created {
		if p == c || strings.HasPrefix(p, c+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
