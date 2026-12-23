// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"
	"time"

	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/actions"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/log"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/plugins"
)

// The harness, not KAI's score: each case must load into the fake clientsets, produce a snapshot
// that describes it, and finish one scheduling cycle.
func TestRunCycleSnapshotsTheCase(t *testing.T) {
	ds, err := loadDataset("testdata/nested_topology_200.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := log.InitLoggers(0, false); err != nil {
		t.Fatal(err)
	}
	actions.InitDefaultActions()
	plugins.InitDefaultPlugins()
	schedulerConf, params, err := schedulerDefaults()
	if err != nil {
		t.Fatal(err)
	}

	// One case per shape of waiting workload: 2-level, 4-level, unschedulable, and with preemption.
	want := map[string]bool{"nt-001": true, "nt-046": true, "nt-081": true, "nt-151": true}
	for i := range ds.Cases {
		c := &ds.Cases[i]
		if !want[c.ID] {
			continue
		}
		res := runCase(c, schedulerConf, params, time.Minute)
		if res.Error != "" {
			t.Errorf("%s: %s", c.ID, res.Error)
		}
		if len(res.SnapshotMismatches) > 0 {
			t.Errorf("%s: snapshot does not describe the case: %v", c.ID, res.SnapshotMismatches)
		}
		if res.KAIEvaluation == nil || res.GroundTruth == nil {
			t.Errorf("%s: not evaluated", c.ID)
		}
	}
}
