package manifest

import (
	"context"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/hazemarian/poor-man-cluster/pmcluster/pkg/dsl"
)

// TestDocExamplesParse keeps docs/scheduled-jobs.md honest: the manifests printed
// in that doc are parsed and translated here, so an example cannot silently rot
// into something the platform would refuse.
func TestDocExamplesParse(t *testing.T) {
	cases := map[string]string{
		"pattern A (service owns its clock)": `
app: housekeeping
env: production
domain: example.com
version: "1.4.0"
registry: ghcr.io/acme
services:
  nightly:
    image: ${registry}/housekeeping:${version}
    replicas: 1
    command: ["/app/housekeeping", "--once"]
    env:
      TZ: Europe/Istanbul
    secrets:
      - housekeeping_db_password
    volumes:
      - housekeeping_state:/var/lib/housekeeping
`,
		"pattern A with OTLP metrics": `
app: housekeeping
env: production
domain: example.com
version: "1.4.0"
services:
  nightly:
    image: ghcr.io/acme/housekeeping:1.4.0
    replicas: 1
    command: ["/app/housekeeping", "--once"]
    env:
      TZ: Europe/Istanbul
      OTEL_EXPORTER_OTLP_ENDPOINT: http://otel-collector:4318
    networks: [monitoring-net]
`,
		"pattern B (one-shot task)": `
app: housekeeping
env: production
domain: example.com
version: "1.4.0"
services:
  report:
    image: ghcr.io/acme/report:1.0.0
    run_once: true
`,
	}

	for name, src := range cases {
		var app dsl.App
		if err := yaml.Unmarshal([]byte(src), &app); err != nil {
			t.Errorf("%s: decode: %v", name, err)
			continue
		}
		ir, err := BuildIR(context.Background(), &app, nil)
		if err != nil {
			t.Errorf("%s: BuildIR: %v", name, err)
			continue
		}
		if _, err := (&ComposeWriter{}).Write(context.Background(), ir); err != nil {
			t.Errorf("%s: Write: %v", name, err)
		}
	}
}
