package runners

import (
	"strings"
	"testing"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
)

func TestValidateImage(t *testing.T) {
	valid := []string{
		"myoung34/github-runner:2.338.2-ubuntu-noble",
		"ghcr.io/acme/runner:1.2.3",
		"registry.example.com:5000/runner:1",
		"runner@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"runner:1@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	for _, ref := range valid {
		if err := ValidateImage(ref); err != nil {
			t.Errorf("ValidateImage(%q) = %v, want nil", ref, err)
		}
	}
	bad := map[string]string{
		"":                      "empty",
		"   ":                   "blank",
		"-runner:1":             "option-like leading hyphen",
		"repo/image":            "no tag",
		"repo/image:":           "empty tag",
		"repo/image:latest":     "mutable latest tag",
		"repo/image:LATEST":     "mutable latest tag, case-insensitive",
		"repo/image@":           "empty digest",
		"repo/image:1 --rm":     "whitespace",
		"https://x.io/r/i:1":    "scheme",
		"repo/image:1;reboot\n": "control character",
		"repo\\image:1":         "backslash",
	}
	for ref, why := range bad {
		if err := ValidateImage(ref); err == nil {
			t.Errorf("ValidateImage(%q) accepted (%s)", ref, why)
		}
	}
	if err := ValidateImage(strings.Repeat("a", 513)); err == nil {
		t.Error("an over-long reference was accepted")
	}
}

// TestAssignmentCarriesRunnerImageFromTheSetting: the image is a leader-side
// cluster setting, and a worker cannot read settings, so it has to ride in the
// assignment. The node config built from that assignment must preserve it.
func TestAssignmentCarriesRunnerImageFromTheSetting(t *testing.T) {
	cfg := Config{
		Enabled: true,
		Org:     "acme",
		Nodes:   []string{"worker-1"},
		Node:    "worker-1",
		Image:   "ghcr.io/acme/runner:9.9",
	}
	workers := []runtime.Node{{Hostname: "worker-1", Role: "worker"}}
	a, err := ResolveAssignment(cfg, workers, "worker-1")
	if err != nil {
		t.Fatalf("ResolveAssignment: %v", err)
	}
	if a.Image != cfg.Image {
		t.Fatalf("assignment image = %q, want %q", a.Image, cfg.Image)
	}
	if got := a.Config("worker-1").Image; got != cfg.Image {
		t.Fatalf("config image = %q, want %q", got, cfg.Image)
	}
}
