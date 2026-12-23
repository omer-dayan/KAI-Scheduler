// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// CaseResult is one case's verdict.
//
// FoundSolution (score 1): KAI's answer is feasible. If KAI starts the waiting workload, the layout
// after the cycle must be allowed: node capacity (G1), whole workloads started and preempted (G5),
// every group in one domain of its key (G6), and every preemption justified (G4). If KAI leaves it
// waiting, that is a solution only when the ground truth also says it can't start, and nothing was
// preempted without a reason.
//
// FoundGroundTruth (score 2): FoundSolution and the layout gets the same `certcheck eval` result as
// the ground truth: also no idle room (G3) and the same objective (O1 quotas, O2 fair share,
// O3 priority usage per queue, O4 GPUs in use, O5 preemptions). Ties with the certified optimum pass.
// ExactMatch additionally reports whether every pod is on the same node as in the ground truth.
type CaseResult struct {
	ID       string `json:"id"`
	Category string `json:"category"`
	Family   string `json:"family"`

	GroundTruthScheduled bool `json:"ground_truth_scheduled"`
	KAIScheduled         bool `json:"kai_scheduled"`
	KAIWaitingPodsPlaced int  `json:"kai_waiting_pods_placed"`
	WaitingPods          int  `json:"waiting_pods"`

	FoundSolution    bool `json:"found_solution"`
	FoundGroundTruth bool `json:"found_ground_truth"`
	ExactMatch       bool `json:"exact_match"`

	Reasons            []string          `json:"reasons,omitempty"`
	KAILayout          map[string]string `json:"kai_waiting_placement,omitempty"`
	KAIEvaluation      *Evaluation       `json:"kai_evaluation,omitempty"`
	GroundTruth        *Evaluation       `json:"ground_truth_evaluation,omitempty"`
	Outcome            *cycleOutcome     `json:"kai_cycle,omitempty"`
	SnapshotMismatches []string          `json:"snapshot_mismatches,omitempty"`
	Error              string            `json:"error,omitempty"`
	DurationMs         int64             `json:"duration_ms"`
}

// kaiLayout is every pod running after the cycle: running pods stay unless evicted, and pods bound
// or pipelined in the cycle (the waiting workload, or running pods KAI moves) run where KAI put them.
func kaiLayout(r *round, c *Case, out *cycleOutcome) (Layout, error) {
	L := Layout{}
	for pod, node := range r.running {
		L[pod] = node
	}
	for _, name := range out.Evicted {
		i, ok := r.podIndex[name]
		if !ok {
			return nil, fmt.Errorf("evicted unknown pod %q", name)
		}
		delete(L, i)
	}
	for _, m := range []map[string]string{out.Pipelined, out.Bound} {
		for name, node := range m {
			i, ok := r.podIndex[name]
			if !ok {
				return nil, fmt.Errorf("placed unknown pod %q", name)
			}
			L[i] = node
		}
	}
	return L, nil
}

func scoreCase(c *Case, r *round, out *cycleOutcome) (*CaseResult, error) {
	res := &CaseResult{
		ID: c.ID, Category: c.Category, Family: c.Family,
		GroundTruthScheduled: c.GroundTruth.WaitingWorkloadScheduled,
		WaitingPods:          len(c.WaitingWorkload.Pods), Outcome: out,
	}
	L, err := kaiLayout(r, c, out)
	if err != nil {
		return nil, err
	}
	gtLayout, err := r.layoutFromNames(c.GroundTruth.FullLayout)
	if err != nil {
		return nil, err
	}
	kai, gt := r.evaluate(L), r.evaluate(gtLayout)
	res.KAIEvaluation, res.GroundTruth = kai, gt

	res.KAILayout = map[string]string{}
	for i := r.numRunning; i < len(r.pods); i++ {
		if node, ok := L[i]; ok {
			res.KAILayout[r.pods[i].name] = node
		}
	}
	res.KAIWaitingPodsPlaced = len(res.KAILayout)
	res.KAIScheduled = res.KAIWaitingPodsPlaced == res.WaitingPods

	if res.KAIScheduled {
		res.FoundSolution = kai.Allowed()
	} else {
		res.FoundSolution = !res.GroundTruthScheduled && kai.Allowed()
	}
	res.FoundGroundTruth = res.FoundSolution && sameResult(kai, gt)
	res.ExactMatch = len(L) == len(gtLayout)
	for i, node := range gtLayout {
		if L[i] != node {
			res.ExactMatch = false
		}
	}
	res.Reasons = explain(r, res, kai, gt)
	return res, nil
}

func explain(r *round, res *CaseResult, kai, gt *Evaluation) []string {
	var out []string
	switch {
	case !res.KAIScheduled && res.GroundTruthScheduled:
		why := "KAI left the waiting workload pending; the ground truth schedules it"
		if res.KAIWaitingPodsPlaced > 0 {
			why = fmt.Sprintf("KAI placed only %d of %d waiting pods; the ground truth schedules all",
				res.KAIWaitingPodsPlaced, res.WaitingPods)
		}
		if len(gt.Preempted) > 0 {
			why += fmt.Sprintf(" (preempting %s)", strings.Join(gt.Preempted, ", "))
		}
		out = append(out, why)
	case res.KAIScheduled && !res.GroundTruthScheduled:
		out = append(out, "KAI scheduled the waiting workload; the ground truth says it can't start")
	}
	if res.Outcome != nil && res.Outcome.FitMessage != "" && !res.KAIScheduled {
		out = append(out, "KAI: "+oneLine(res.Outcome.FitMessage, 300))
	}
	out = append(out, kai.Violations...)
	if !res.FoundSolution || res.FoundGroundTruth {
		return out
	}
	if !kai.NoRoom() {
		out = append(out, fmt.Sprintf("G3: %s is left out but could start in the free room", kai.RoomFor))
	}
	o1 := len(kai.Key) - 2
	o2Start := 0
	for _, q := range r.queues {
		if r.base[q.id] > 0 {
			o2Start += r.base[q.id] + 1
		}
	}
	if !slices.Equal(kai.Key[:o2Start], gt.Key[:o2Start]) {
		out = append(out, "O1: queue quota balance differs from the ground truth")
	} else if !slices.Equal(kai.Key[o2Start:o1], gt.Key[o2Start:o1]) {
		out = append(out, "O2: fair-share balance differs from the ground truth")
	}
	for _, q := range slices.Sorted(maps.Keys(gt.ByPriority)) {
		if !slices.Equal(kai.ByPriority[q], gt.ByPriority[q]) {
			out = append(out, fmt.Sprintf("O3: queue %s priority usage %v, ground truth %v (levels high to low)",
				q, kai.ByPriority[q], gt.ByPriority[q]))
		}
	}
	if kai.GPUsInUse != gt.GPUsInUse {
		out = append(out, fmt.Sprintf("O4: %d GPUs in use, ground truth %d", kai.GPUsInUse, gt.GPUsInUse))
	}
	if kk, gk := kai.Key[len(kai.Key)-1], gt.Key[len(gt.Key)-1]; kk != gk {
		out = append(out, fmt.Sprintf("O5: preempted %v, ground truth preempts %v", kai.Preempted, gt.Preempted))
	}
	return out
}

func oneLine(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > limit {
		return s[:limit] + "..."
	}
	return s
}
