package views

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/ui/views/i18n"
)

// A string with {0} in it must be rendered with TF. The overview asked "Make {0}
// a storage node?" because it used T, and no test looked at a confirm dialog.
func TestTemplatesFillEveryPlaceholder(t *testing.T) {
	plain := regexp.MustCompile(`[({ ]T "([a-z0-9_.]+)"`)
	plural := regexp.MustCompile(`"(plural\.[a-z_]+)"`)
	entries, err := fs.Glob(files, "templates/*.html")
	if err != nil || len(entries) == 0 {
		t.Fatalf("templates: %v (%d)", err, len(entries))
	}
	for _, name := range entries {
		raw, err := fs.ReadFile(files, name)
		if err != nil {
			t.Fatal(err)
		}
		for _, lang := range i18n.Supported() {
			l := i18n.New(lang)
			for _, m := range plain.FindAllStringSubmatch(string(raw), -1) {
				if strings.Contains(l.T(m[1]), "{0}") {
					t.Errorf("%s: %q has a placeholder in %s but is rendered with T", name, m[1], lang)
				}
			}
			for _, m := range plural.FindAllStringSubmatch(string(raw), -1) {
				if got := l.P(3, m[1]); strings.Contains(got, "⟦") {
					t.Errorf("%s: %q is not registered in %s", name, m[1], lang)
				}
			}
		}
	}
}

func TestFormatAPITime(t *testing.T) {
	if got, want := formatAPITime("2027-01-02T13:35:01Z"), formatTime(int64(1798896901)); got != want {
		t.Errorf("formatAPITime = %q, want %q", got, want)
	}
	if got := formatAPITime("not a date"); got != "not a date" {
		t.Errorf("text that is not a time must survive, got %q", got)
	}
}
