// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

// The reference scores in scheduling-blueprint/eval/README.md pin the checker to `certcheck eval`.
func TestCheckerReproducesReferenceScores(t *testing.T) {
	ds, err := loadDataset("testdata/nested_topology_200.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(ds.Cases) != 200 {
		t.Fatalf("expected 200 cases, got %d", len(ds.Cases))
	}

	fullLayout, waitingOnly, alwaysNull := 0, 0, 0
	for i := range ds.Cases {
		c := &ds.Cases[i]
		r, err := newRound(c)
		if err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		gtLayout, err := r.layoutFromNames(c.GroundTruth.FullLayout)
		if err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		gt := r.evaluate(gtLayout)
		if !gt.Allowed() || !gt.NoRoom() {
			t.Errorf("%s: ground truth not allowed or leaves idle room: %v %s", c.ID, gt.Violations, gt.RoomFor)
		}
		checkObjective(t, c, r, gt)
		fullLayout++

		keepRunning := Layout{}
		for pod, node := range r.running {
			keepRunning[pod] = node
		}
		if sameResult(r.evaluate(keepRunning), gt) {
			alwaysNull++
		}
		if c.GroundTruth.WaitingWorkloadScheduled {
			withWaiting := Layout{}
			for pod, node := range keepRunning {
				withWaiting[pod] = node
			}
			for pod, node := range c.GroundTruth.WaitingWorkloadPlacement {
				withWaiting[r.podIndex[pod]] = node
			}
			if sameResult(r.evaluate(withWaiting), gt) {
				waitingOnly++
			}
		} else if sameResult(r.evaluate(keepRunning), gt) {
			waitingOnly++
		}
	}
	if fullLayout != 200 || waitingOnly != 144 || alwaysNull != 56 {
		t.Errorf("reference scores: full layout %d/200 (want 200), waiting only %d/200 (want 144), "+
			"always null %d/200 (want 56)", fullLayout, waitingOnly, alwaysNull)
	}
}

func checkObjective(t *testing.T, c *Case, r *round, gt *Evaluation) {
	t.Helper()
	obj := c.GroundTruth.Objective
	if gt.GPUsInUse != obj.GPUsInUse {
		t.Errorf("%s: gpus in use %d, want %d", c.ID, gt.GPUsInUse, obj.GPUsInUse)
	}
	if kept := gt.Key[len(gt.Key)-1]; kept != obj.WorkloadsKept {
		t.Errorf("%s: workloads kept %d, want %d", c.ID, kept, obj.WorkloadsKept)
	}
	if len(gt.Preempted) != obj.Preemptions ||
		strings.Join(gt.Preempted, ",") != strings.Join(c.GroundTruth.PreemptedWorkloads, ",") {
		t.Errorf("%s: preempted %v, want %v", c.ID, gt.Preempted, c.GroundTruth.PreemptedWorkloads)
	}
	for q, want := range obj.Queues {
		if r.fairShare[q] != want.FairShare {
			t.Errorf("%s: queue %s fair share %d, want %d", c.ID, q, r.fairShare[q], want.FairShare)
		}
		if r.runUse[q] != want.GPUsBefore {
			t.Errorf("%s: queue %s gpus before %d, want %d", c.ID, q, r.runUse[q], want.GPUsBefore)
		}
	}
}
