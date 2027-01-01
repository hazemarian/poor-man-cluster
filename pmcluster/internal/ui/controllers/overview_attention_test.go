package controllers

import (
	"testing"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/ui/pmapi"
)

func TestFailingServicesKeepsOnlyWhatNeedsAction(t *testing.T) {
	got := failingServices([]pmapi.Service{
		{Name: "a_ok", Stack: "a", Replicas: 2, Desired: 2},
		{Name: "a_off", Stack: "a", Replicas: 0, Desired: 0},
		{Name: "a_migrate", Stack: "a", Replicas: 0, Desired: 1, RunOnce: true},
		{Name: "a_short", Stack: "a", Replicas: 1, Desired: 2},
		{Name: "a_paused", Stack: "a", Replicas: 2, Desired: 2, UpdateState: "paused"},
	})
	if len(got) != 2 || got[0].Name != "a_short" || got[1].Name != "a_paused" {
		t.Fatalf("failing services = %+v", got)
	}
	d := overviewData{Failing: make([]serviceRow, failingLimit+3)}
	if len(d.FailingShown()) != failingLimit || d.FailingMore() != 3 {
		t.Errorf("shown %d, more %d", len(d.FailingShown()), d.FailingMore())
	}
	if (overviewData{}).FailingMore() != 0 {
		t.Error("nothing failing must leave nothing more to show")
	}
}

func TestClusterCapacityNeedsEveryNode(t *testing.T) {
	nodes := []nodeModel{{Hostname: "n1"}, {Hostname: "n2"}}
	one := []pmapi.NodeStat{{Hostname: "n1", Cores: 2, MemTotalMB: 1024}}
	if _, _, known := clusterCapacity(nodes, one); known {
		t.Error("a partial sum must not be shown as the cluster's capacity")
	}
	cores, mem, known := clusterCapacity(nodes, append(one, pmapi.NodeStat{Hostname: "n2", Cores: 4, MemTotalMB: 2048}))
	if !known || cores != 6 || mem != 3072<<20 {
		t.Errorf("capacity = %d cores, %d bytes, known %v", cores, mem, known)
	}
	if _, _, known := clusterCapacity(nil, nil); known {
		t.Error("no nodes is not a known capacity")
	}
}

func TestMoveTargetsMatchWhatTheDaemonAccepts(t *testing.T) {
	nodes := []pmapi.Node{
		{Hostname: "here", Status: "ready", Availability: "active"},
		{Hostname: "there", Status: "ready", Availability: "active"},
		{Hostname: "drained", Status: "ready", Availability: "drain"},
		{Hostname: "gone", Status: "down", Availability: "active"},
	}
	got := moveTargets(nodes, []serviceRow{{Node: "here"}, {}})
	if len(got) != 1 || got[0] != "there" {
		t.Errorf("targets = %v, want [there]", got)
	}
}
