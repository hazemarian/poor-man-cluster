package noderuntime

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type netFake struct {
	routeOK bool
	dnsErr  error
	ifaces  []string
	now     time.Time
	recfg   []string
}

func (f *netFake) deps(out *bytes.Buffer) NetWatchDeps {
	return NetWatchDeps{
		DefaultRoute: func(context.Context) (bool, error) { return f.routeOK, nil },
		Resolve:      func(context.Context) error { return f.dnsErr },
		Interfaces:   func() ([]string, error) { return f.ifaces, nil },
		Reconfigure: func(_ context.Context, iface string) error {
			f.recfg = append(f.recfg, iface)
			return nil
		},
		Out: out,
		Now: func() time.Time { return f.now },
	}
}

func TestWatchNetworkOnce_Healthy(t *testing.T) {
	state := filepath.Join(t.TempDir(), "net.json")
	f := &netFake{routeOK: true, ifaces: []string{"ens6", "ens7"}, now: time.Unix(1000, 0)}
	var out bytes.Buffer
	v, err := WatchNetworkOnce(context.Background(), state, f.deps(&out))
	if err != nil || v != NetVerdictHealthy {
		t.Fatalf("verdict=%s err=%v, want healthy", v, err)
	}
	if len(f.recfg) != 0 {
		t.Errorf("reconfigured %v on a healthy probe", f.recfg)
	}
}

func TestWatchNetworkOnce_ThreeFailuresThenReconfigure(t *testing.T) {
	state := filepath.Join(t.TempDir(), "net.json")
	f := &netFake{routeOK: false, ifaces: []string{"ens6", "ens7"}, now: time.Unix(1000, 0)}
	var out bytes.Buffer
	for i := 1; i <= 2; i++ {
		v, err := WatchNetworkOnce(context.Background(), state, f.deps(&out))
		if err != nil || v != NetVerdictRecorded {
			t.Fatalf("probe %d: verdict=%s err=%v, want failure-recorded", i, v, err)
		}
		if len(f.recfg) != 0 {
			t.Fatalf("probe %d: reconfigured too early (%v)", i, f.recfg)
		}
	}
	v, err := WatchNetworkOnce(context.Background(), state, f.deps(&out))
	if err != nil || v != NetVerdictReconfigured {
		t.Fatalf("probe 3: verdict=%s err=%v, want reconfigured", v, err)
	}
	if strings.Join(f.recfg, ",") != "ens6,ens7" {
		t.Errorf("reconfigured %v, want ens6,ens7", f.recfg)
	}
	if !strings.Contains(out.String(), "no IPv4 default route") {
		t.Errorf("output should name the failure: %s", out.String())
	}
}

func TestWatchNetworkOnce_RateLimitedThenRetriesAfterFloor(t *testing.T) {
	state := filepath.Join(t.TempDir(), "net.json")
	f := &netFake{routeOK: true, dnsErr: errStr("dial udp: no such host"), ifaces: []string{"ens6"}, now: time.Unix(1000, 0)}
	var out bytes.Buffer
	for i := 0; i < 3; i++ {
		_, _ = WatchNetworkOnce(context.Background(), state, f.deps(&out))
	}
	if len(f.recfg) != 1 {
		t.Fatalf("after 3 failures: recfg=%v, want one", f.recfg)
	}
	// Still broken 4 minutes later: 3 more failures must be rate-limited.
	f.now = f.now.Add(4 * time.Minute)
	for i := 0; i < 3; i++ {
		v, err := WatchNetworkOnce(context.Background(), state, f.deps(&out))
		if err != nil {
			t.Fatalf("err=%v", err)
		}
		if i == 2 && v != NetVerdictRateLimited {
			t.Errorf("third post-action failure verdict=%s, want rate-limited", v)
		}
	}
	if len(f.recfg) != 1 {
		t.Errorf("reconfigured again inside the floor: %v", f.recfg)
	}
	// After the 30-minute floor, the next threshold run acts again.
	f.now = f.now.Add(31 * time.Minute)
	for i := 0; i < 3; i++ {
		_, _ = WatchNetworkOnce(context.Background(), state, f.deps(&out))
	}
	if len(f.recfg) != 2 {
		t.Errorf("recfg=%v, want a second reconfigure after the floor", f.recfg)
	}
}

func TestWatchNetworkOnce_Recovers(t *testing.T) {
	state := filepath.Join(t.TempDir(), "net.json")
	f := &netFake{routeOK: false, ifaces: []string{"ens6"}, now: time.Unix(1000, 0)}
	var out bytes.Buffer
	_, _ = WatchNetworkOnce(context.Background(), state, f.deps(&out))
	_, _ = WatchNetworkOnce(context.Background(), state, f.deps(&out))
	f.routeOK = true
	v, err := WatchNetworkOnce(context.Background(), state, f.deps(&out))
	if err != nil || v != NetVerdictRecovered {
		t.Fatalf("verdict=%s err=%v, want recovered", v, err)
	}
	if st := loadNetWatchState(state); st.Failures != 0 {
		t.Errorf("failures after recovery = %d, want 0", st.Failures)
	}
}

type errStr string

func (e errStr) Error() string { return string(e) }

func TestHasIPv4DefaultRoute(t *testing.T) {
	dir := t.TempDir()
	withDefault := filepath.Join(dir, "route_with")
	if err := os.WriteFile(withDefault, []byte(
		"Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n"+
			"ens6\t00000000\t0101A8C0\t0003\t0\t0\t100\t00000000\t0\t0\t0\n"+
			"ens7\t0000E00A\t00000000\t0001\t0\t0\t100\t0000FF00\t0\t0\t0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok, err := hasIPv4DefaultRoute(withDefault)
	if err != nil || !ok {
		t.Errorf("with default route: ok=%v err=%v, want true", ok, err)
	}
	noDefault := filepath.Join(dir, "route_without")
	if err := os.WriteFile(noDefault, []byte(
		"Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n"+
			"ens7\t0000E00A\t00000000\t0001\t0\t0\t100\t0000FF00\t0\t0\t0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok, err = hasIPv4DefaultRoute(noDefault)
	if err != nil || ok {
		t.Errorf("without default route: ok=%v err=%v, want false", ok, err)
	}
}

func TestEthernetInterfaces(t *testing.T) {
	root := t.TempDir()
	mk := func(name, typ, state string) {
		t.Helper()
		d := filepath.Join(root, name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(d, "type"), []byte(typ+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d, "operstate"), []byte(state+"\n"), 0o644)
	}
	mk("ens6", "1", "up")
	mk("ens7", "1", "up")
	mk("eth1", "1", "down")
	mk("docker0", "1", "up")
	mk("vethabc", "1", "up")
	mk("lo", "772", "unknown")
	got, err := ethernetInterfaces(root)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "ens6,ens7" {
		t.Errorf("interfaces = %v, want [ens6 ens7]", got)
	}
}
