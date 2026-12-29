package noderuntime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// net-watch: the node's own network sanity probe.
//
// A node can be healthy by every surface the platform knows and still have no
// usable network. On 2026-12-29 nxt-sw-1-m stayed Ready/Reachable in Swarm for
// 11 hours (gossip over the private ens7) while systemd-networkd had given up on
// the public ens6: no default route, no working DNS. Every image pull on that
// node failed with "server misbehaving", tasks were rejected in a 5s loop, and
// nothing noticed until a deploy needed a pull. A reboot (or networkctl
// reconfigure) brings it back; this is the in-host probe that does the
// equivalent without a human and without a reboot.
//
// Same shape as docker-watch: a probe, N consecutive failures (3 minutes),
// then the remedy (networkctl reconfigure on each ethernet NIC, which re-runs
// DHCP on netplan's dhcp4 interfaces), rate-limited far apart (30 minutes) so
// a genuinely dead link does not reconfigure every minute.

const (
	// NetWatchFailuresBeforeAction is 3 consecutive failed probes (one per minute).
	NetWatchFailuresBeforeAction = 3
	// NetWatchActionFloor is the minimum gap between two reconfigure passes.
	NetWatchActionFloor = 30 * time.Minute
	// NetWatchProbeTimeout bounds the DNS probe.
	NetWatchProbeTimeout = 5 * time.Second
	// NetWatchStateFile is persisted beside the other watchdog state files.
	NetWatchStateFile = "watchdog-net.json"
	// NetWatchProbeHost is resolved to prove the resolver works (the registry
	// host every image pull depends on).
	NetWatchProbeHost = "ghcr.io"
)

// NetVerdict is what one net-watch run decided.
type NetVerdict string

const (
	NetVerdictHealthy      NetVerdict = "healthy"
	NetVerdictRecovered    NetVerdict = "recovered"
	NetVerdictRecorded     NetVerdict = "failure-recorded"
	NetVerdictReconfigured NetVerdict = "reconfigured"
	NetVerdictRateLimited  NetVerdict = "rate-limited"
)

// NetWatchDeps are the seams; the real implementations live in
// RealNetworkWatchDeps and every test injects fakes.
type NetWatchDeps struct {
	// DefaultRoute reports whether the host has an IPv4 default route.
	DefaultRoute func(ctx context.Context) (bool, error)
	// Resolve proves DNS works (look up NetWatchProbeHost).
	Resolve func(ctx context.Context) error
	// Interfaces lists the ethernet NIC names to reconfigure.
	Interfaces func() ([]string, error)
	// Reconfigure re-runs DHCP/config on one interface (networkctl reconfigure).
	Reconfigure func(ctx context.Context, iface string) error
	// Out is the journal writer; nil discards.
	Out io.Writer
	Now func() time.Time
}

func (d NetWatchDeps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

type netWatchState struct {
	Failures     int   `json:"failures"`
	LastActionAt int64 `json:"last_action_at,omitempty"`
	LastFailAt   int64 `json:"last_fail_at,omitempty"`
}

func loadNetWatchState(path string) netWatchState {
	var st netWatchState
	if path == "" {
		return st
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return st
	}
	_ = json.Unmarshal(b, &st)
	return st
}

func saveNetWatchState(path string, st netWatchState) error {
	if path == "" {
		return nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// WatchNetworkOnce runs one net-watch probe cycle against statePath.
func WatchNetworkOnce(ctx context.Context, statePath string, d NetWatchDeps) (NetVerdict, error) {
	out := d.Out
	if out == nil {
		out = io.Discard
	}
	st := loadNetWatchState(statePath)
	now := d.now()

	// Probe: default route AND DNS resolution must both work.
	why := ""
	if d.DefaultRoute != nil {
		ok, err := d.DefaultRoute(ctx)
		switch {
		case err != nil:
			why = fmt.Sprintf("default-route check: %v", err)
		case !ok:
			why = "no IPv4 default route"
		}
	}
	if why == "" && d.Resolve != nil {
		if err := d.Resolve(ctx); err != nil {
			why = fmt.Sprintf("dns resolve %s: %v", NetWatchProbeHost, err)
		}
	}
	if why == "" {
		if st.Failures > 0 {
			fmt.Fprintf(out, "%s net-watch: network healthy again after %d failed probe(s)\n",
				now.UTC().Format(time.RFC3339), st.Failures)
			st.Failures = 0
			if err := saveNetWatchState(statePath, st); err != nil {
				return NetVerdictHealthy, err
			}
			return NetVerdictRecovered, nil
		}
		return NetVerdictHealthy, nil
	}

	st.Failures++
	st.LastFailAt = now.Unix()
	fmt.Fprintf(out, "%s net-watch: probe failed (%d/%d): %s\n",
		now.UTC().Format(time.RFC3339), st.Failures, NetWatchFailuresBeforeAction, why)
	if st.Failures < NetWatchFailuresBeforeAction {
		return NetVerdictRecorded, saveNetWatchState(statePath, st)
	}
	if st.LastActionAt != 0 {
		if since := now.Sub(time.Unix(st.LastActionAt, 0)); since < NetWatchActionFloor {
			fmt.Fprintf(out, "%s net-watch: network still down; last reconfigure %s ago (floor %s), not acting\n",
				now.UTC().Format(time.RFC3339), since.Round(time.Second), NetWatchActionFloor)
			return NetVerdictRateLimited, saveNetWatchState(statePath, st)
		}
	}
	ifaces, err := d.Interfaces()
	if err != nil {
		return NetVerdictRecorded, fmt.Errorf("net-watch: list interfaces: %w", err)
	}
	acted := 0
	for _, iface := range ifaces {
		if err := d.Reconfigure(ctx, iface); err != nil {
			fmt.Fprintf(out, "%s net-watch: reconfigure %s failed: %v\n",
				now.UTC().Format(time.RFC3339), iface, err)
			continue
		}
		acted++
		fmt.Fprintf(out, "%s net-watch: network down for %d probes (%s) — reconfigured %s\n",
			now.UTC().Format(time.RFC3339), st.Failures, why, iface)
	}
	if acted == 0 {
		fmt.Fprintf(out, "%s net-watch: no interface could be reconfigured (%d candidate(s))\n",
			now.UTC().Format(time.RFC3339), len(ifaces))
		return NetVerdictRecorded, saveNetWatchState(statePath, st)
	}
	st.LastActionAt = now.Unix()
	st.Failures = 0
	return NetVerdictReconfigured, saveNetWatchState(statePath, st)
}

// RealNetworkWatchDeps returns the Linux host implementations: the IPv4
// default route from /proc/net/route, DNS through the system resolver,
// ethernet NICs from /sys/class/net (docker/virtual interfaces filtered out),
// and `networkctl reconfigure <iface>` as the remedy.
func RealNetworkWatchDeps(out io.Writer) NetWatchDeps {
	return NetWatchDeps{
		DefaultRoute: func(context.Context) (bool, error) { return hasIPv4DefaultRoute("/proc/net/route") },
		Resolve: func(ctx context.Context) error {
			cctx, cancel := context.WithTimeout(ctx, NetWatchProbeTimeout)
			defer cancel()
			addrs, err := net.DefaultResolver.LookupHost(cctx, NetWatchProbeHost)
			if err != nil {
				return err
			}
			if len(addrs) == 0 {
				return errors.New("no addresses returned")
			}
			return nil
		},
		Interfaces: func() ([]string, error) { return ethernetInterfaces("/sys/class/net") },
		Reconfigure: func(ctx context.Context, iface string) error {
			b, err := exec.CommandContext(ctx, "networkctl", "reconfigure", iface).CombinedOutput()
			if err != nil {
				msg := strings.TrimSpace(string(b))
				if msg != "" {
					return fmt.Errorf("%w: %s", err, msg)
				}
				return err
			}
			return nil
		},
		Out: out,
	}
}

// hasIPv4DefaultRoute parses /proc/net/route: a row with destination 00000000,
// mask 00000000 and the RTF_UP flag (0x1) is a live IPv4 default route.
func hasIPv4DefaultRoute(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			// Not Linux (or no procfs): do not invent a failure.
			return true, nil
		}
		return false, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	first := true
	for sc.Scan() {
		if first { // header row
			first = false
			continue
		}
		// Columns: Iface Destination Gateway Flags RefCnt Use Metric Mask ...
		// fields[1] = Destination, fields[3] = Flags (hex), fields[7] = Mask.
		fields := strings.Fields(sc.Text())
		if len(fields) < 8 {
			continue
		}
		if fields[1] != "00000000" || fields[7] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(fields[3], 16, 32)
		if err != nil {
			continue
		}
		if flags&0x1 != 0 {
			return true, nil
		}
	}
	if err := sc.Err(); err != nil {
		return false, err
	}
	return false, nil
}

// ethernetInterfaces lists physical ethernet NICs that are up, skipping the
// docker/loopback/virtual interfaces a reconfigure would only disrupt.
func ethernetInterfaces(sysNet string) ([]string, error) {
	entries, err := os.ReadDir(sysNet)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if name == "lo" || strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "veth") ||
			strings.HasPrefix(name, "br-") || strings.HasPrefix(name, "virbr") {
			continue
		}
		base := filepath.Join(sysNet, name)
		typ, err := os.ReadFile(filepath.Join(base, "type"))
		if err != nil || strings.TrimSpace(string(typ)) != "1" {
			continue
		}
		state, err := os.ReadFile(filepath.Join(base, "operstate"))
		if err != nil || strings.TrimSpace(string(state)) != "up" {
			continue
		}
		out = append(out, name)
	}
	return out, nil
}
