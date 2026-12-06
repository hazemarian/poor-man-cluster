package nodereport

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

// fakeVolumeFS is an in-memory disk: the directories and files that exist, plus
// the MkdirAll calls it was asked to make.
type fakeVolumeFS struct {
	dirs    map[string]bool
	files   map[string]bool
	mkdirs  []string
	modes   []fs.FileMode
	mkErr   error
	statErr error
}

func newFakeVolumeFS(dirs ...string) *fakeVolumeFS {
	f := &fakeVolumeFS{dirs: map[string]bool{"/": true}, files: map[string]bool{}}
	for _, d := range dirs {
		f.dirs[d] = true
	}
	return f
}

func (f *fakeVolumeFS) Stat(p string) (fs.FileInfo, error) {
	if f.statErr != nil {
		return nil, f.statErr
	}
	if f.dirs[p] {
		return fakeFileInfo{name: filepath.Base(p), dir: true}, nil
	}
	if f.files[p] {
		return fakeFileInfo{name: filepath.Base(p)}, nil
	}
	return nil, &fs.PathError{Op: "stat", Path: p, Err: fs.ErrNotExist}
}

func (f *fakeVolumeFS) MkdirAll(p string, perm fs.FileMode) error {
	if f.mkErr != nil {
		return f.mkErr
	}
	for q := p; ; q = filepath.Dir(q) {
		f.dirs[q] = true
		if q == filepath.Dir(q) {
			break
		}
	}
	f.mkdirs = append(f.mkdirs, p)
	f.modes = append(f.modes, perm)
	return nil
}

type fakeFileInfo struct {
	name string
	dir  bool
}

func (i fakeFileInfo) Name() string       { return i.name }
func (i fakeFileInfo) Size() int64        { return 0 }
func (i fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (i fakeFileInfo) Sys() any           { return nil }
func (i fakeFileInfo) IsDir() bool        { return i.dir }
func (i fakeFileInfo) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}

// TestCheckVolumesPresent: a directory that is already there is reported and left
// alone.
func TestCheckVolumesPresent(t *testing.T) {
	const p = "/var/lib/pmcluster/app/vol"
	f := newFakeVolumeFS(p)

	got := CheckVolumes([]string{p}, f)

	want := []VolumeCheck{{Path: p, State: VolumePresent}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CheckVolumes = %+v, want %+v", got, want)
	}
	if len(f.mkdirs) != 0 {
		t.Fatalf("created %v on a directory that exists", f.mkdirs)
	}
}

// TestCheckVolumesCreatesWhenTheParentIsMissing: no parent means a first deploy,
// so the chain is created.
func TestCheckVolumesCreatesWhenTheParentIsMissing(t *testing.T) {
	const p = "/var/lib/pmcluster/app/vol"
	f := newFakeVolumeFS("/var/lib/pmcluster")

	got := CheckVolumes([]string{p}, f)

	want := []VolumeCheck{{Path: p, State: VolumeCreated}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CheckVolumes = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(f.mkdirs, []string{p}) {
		t.Fatalf("MkdirAll calls = %v, want exactly %s", f.mkdirs, p)
	}
	if len(f.modes) != 1 || f.modes[0] != 0o755 {
		t.Fatalf("mode = %v, want 0755", f.modes)
	}
	if !f.dirs[p] {
		t.Fatalf("the directory is not on the fake disk after a created report")
	}
}

// TestCheckVolumesRefusesWhenTheParentExists: the stack directory is there and the
// volume directory is not, which is data that was removed. It is not recreated.
func TestCheckVolumesRefusesWhenTheParentExists(t *testing.T) {
	const p = "/var/lib/pmcluster/app/vol"
	f := newFakeVolumeFS("/var/lib/pmcluster", "/var/lib/pmcluster/app")

	got := CheckVolumes([]string{p}, f)

	want := []VolumeCheck{{Path: p, State: VolumeRefused}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CheckVolumes = %+v, want %+v", got, want)
	}
	if len(f.mkdirs) != 0 {
		t.Fatalf("created %v over what was a data directory", f.mkdirs)
	}
	if f.dirs[p] {
		t.Fatalf("the directory was created despite the refusal")
	}
}

// TestCheckVolumesSkipsNonAbsolute: only absolute host paths name a directory.
func TestCheckVolumesSkipsNonAbsolute(t *testing.T) {
	f := newFakeVolumeFS()

	got := CheckVolumes([]string{"data/vol", "vol", "", "/"}, f)

	// "/" is absolute and exists, so it is the only report.
	want := []VolumeCheck{{Path: "/", State: VolumePresent}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CheckVolumes = %+v, want %+v", got, want)
	}
	if len(f.mkdirs) != 0 {
		t.Fatalf("created %v for relative paths", f.mkdirs)
	}
}

// TestCheckVolumesSecondPassIsPresent: the same pass run again finds what it made.
func TestCheckVolumesSecondPassIsPresent(t *testing.T) {
	const p = "/var/lib/pmcluster/app/vol"
	f := newFakeVolumeFS("/var/lib/pmcluster")

	first := CheckVolumes([]string{p}, f)
	second := CheckVolumes([]string{p}, f)

	if len(first) != 1 || first[0].State != VolumeCreated {
		t.Fatalf("first pass = %+v, want one created", first)
	}
	if len(second) != 1 || second[0].State != VolumePresent {
		t.Fatalf("second pass = %+v, want one present", second)
	}
	if len(f.mkdirs) != 1 {
		t.Fatalf("MkdirAll calls = %d, want 1 across both passes", len(f.mkdirs))
	}
}

// TestCheckVolumesSortedAndDeduped: output order is the path order, one entry per
// path, whatever order the request came in.
func TestCheckVolumesSortedAndDeduped(t *testing.T) {
	const root = "/var/lib/pmcluster"
	f := newFakeVolumeFS(root+"/one/vol", root+"/two/vol")

	got := CheckVolumes([]string{root + "/two/vol", "relative", root + "/three/vol", root + "/one/vol", root + "/two/vol"}, f)

	want := []VolumeCheck{
		{Path: root + "/one/vol", State: VolumePresent},
		{Path: root + "/three/vol", State: VolumeCreated},
		{Path: root + "/two/vol", State: VolumePresent},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CheckVolumes = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(f.mkdirs, []string{root + "/three/vol"}) {
		t.Fatalf("MkdirAll calls = %v, want only %s/three/vol", f.mkdirs, root)
	}
}

// TestCheckVolumesNestedPathUnderAFreshDirectory: a directory this pass created is
// not evidence of lost data, so a requested path inside it is created too.
func TestCheckVolumesNestedPathUnderAFreshDirectory(t *testing.T) {
	f := newFakeVolumeFS("/srv")

	got := CheckVolumes([]string{"/srv/x/app", "/srv/x/app/vol"}, f)

	want := []VolumeCheck{
		{Path: "/srv/x/app", State: VolumeCreated},
		{Path: "/srv/x/app/vol", State: VolumeCreated},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CheckVolumes = %+v, want %+v", got, want)
	}
}

// TestCheckVolumesRefusesAFileInTheWay: a file where the directory belongs is
// never replaced, and a failed mkdir is a refusal rather than a crash.
func TestCheckVolumesRefusesAFileInTheWay(t *testing.T) {
	const p = "/var/lib/pmcluster/app/vol"
	f := newFakeVolumeFS("/var/lib/pmcluster")
	f.files[p] = true

	if got := CheckVolumes([]string{p}, f); len(got) != 1 || got[0].State != VolumeRefused {
		t.Fatalf("file in the way = %+v, want one refused", got)
	}
	if len(f.mkdirs) != 0 {
		t.Fatalf("created %v over a file", f.mkdirs)
	}

	failing := newFakeVolumeFS("/var/lib/pmcluster")
	failing.mkErr = errors.New("read-only file system")
	if got := CheckVolumes([]string{"/var/lib/pmcluster/app/vol"}, failing); len(got) != 1 || got[0].State != VolumeRefused {
		t.Fatalf("failed MkdirAll = %+v, want one refused", got)
	}
}

// TestReportCarriesVolumeChecks: the checks travel in the same document as the
// sample, and a report that carries them is still stored under the certificate's
// node. A refusal is a finding, not a reason to reject the report.
func TestReportCarriesVolumeChecks(t *testing.T) {
	st := newStore(t)
	svc := &Service{Store: st, Log: zerolog.Nop()}

	rec := post(t, svc, "node-6-w", `{"mem_total_mb":3852,"docker_up":1,`+
		`"volume_checks":[{"path":"/var/lib/pmcluster/app/vol","state":"refused"},`+
		`{"path":"/var/lib/pmcluster/other/vol","state":"created"},`+
		`{"path":"/var/lib/pmcluster/third/vol","state":"present"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	rows, err := st.ListNodeStats(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 1 || rows[0].Hostname != "node-6-w" || rows[0].MemTotalMB != 3852 {
		t.Fatalf("rows = %+v, want the sample stored under node-6-w", rows)
	}

	var rep Report
	if err := json.Unmarshal([]byte(`{"mem_total_mb":3852,"volume_checks":[`+
		`{"path":"/a","state":"refused"},{"path":"/b","state":"present"}]}`), &rep); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, want := rep.refusedPaths(), []string{"/a"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("refusedPaths = %v, want %v", got, want)
	}
	if rep.MemTotalMB != 3852 {
		t.Fatalf("the embedded sample did not decode: %+v", rep.Sample)
	}
}
