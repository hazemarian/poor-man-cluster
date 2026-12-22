package controllers

import "testing"

// The receiver lives on the console host pmcluster.<domain> — the edge routes
// the daemon's API, /webhook/<source> included, nowhere else. Rendering the
// bare cluster domain gave operators a URL that 404s at the edge (or does not
// resolve at all, when only the console host has DNS).
func TestWebhookEndpointUsesConsoleHost(t *testing.T) {
	cases := []struct{ domain, wantBase, wantEndpt string }{
		{"nextrum-sy.com", "https://pmcluster.nextrum-sy.com", "https://pmcluster.nextrum-sy.com/webhook/github-actions"},
		{"https://example.com/", "https://pmcluster.example.com", "https://pmcluster.example.com/webhook/github-actions"},
		{"pmcluster.example.com", "https://pmcluster.example.com", "https://pmcluster.example.com/webhook/github-actions"},
		{"", "", ""},
	}
	for _, tc := range cases {
		w := Webhooks{Controller: &Controller{Domain: tc.domain}}
		base := w.endpointBase()
		if base != tc.wantBase {
			t.Errorf("endpointBase(%q) = %q, want %q", tc.domain, base, tc.wantBase)
		}
		if got := endpointFor(base, "github-actions"); got != tc.wantEndpt {
			t.Errorf("endpointFor(%q, github-actions) = %q, want %q", base, got, tc.wantEndpt)
		}
	}
}
