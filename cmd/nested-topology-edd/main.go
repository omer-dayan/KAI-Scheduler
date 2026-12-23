// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// nested-topology-edd scores KAI Scheduler against the nested-topology ground-truth cases of
// scheduling-blueprint (eval/nested_topology_200.json). Each case is loaded into fake Kubernetes and
// KAI clientsets; the real scheduler cache syncs from them and takes its snapshot, and one scheduling
// cycle runs with the default scheduler configuration. The cycle's binds, pipelines and evictions
// give the layout after the round, which is checked against the case's hard constraints and its
// certified optimum.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/actions"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/conf"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/log"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/plugins"
)

const defaultDatasetPath = "cmd/nested-topology-edd/testdata/nested_topology_200.json"

func main() {
	fs := flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	datasetPath := fs.String("dataset", defaultDatasetPath, "path to nested_topology_200.json")
	only := fs.String("cases", "", "comma-separated case ids to run (default: all)")
	jsonOut := fs.String("json", "", "write per-case results as JSON to this file")
	verbose := fs.Bool("verbose", false, "print the reasons for every case that misses the ground truth")
	logVerbosity := fs.Int("log-verbosity", 0, "KAI scheduler log verbosity")
	timeout := fs.Duration("timeout", 2*time.Minute, "time limit for one scheduling cycle")
	_ = fs.Parse(os.Args[1:])

	if err := run(*datasetPath, *only, *jsonOut, *verbose, *logVerbosity, *timeout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(datasetPath, only, jsonOut string, verbose bool, logVerbosity int, timeout time.Duration) error {
	ds, err := loadDataset(datasetPath)
	if err != nil {
		return err
	}
	if err := log.InitLoggers(logVerbosity, false); err != nil {
		return fmt.Errorf("init loggers: %w", err)
	}
	defer func() {
		if err := log.InfraLogger.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTTY) {
			fmt.Fprintf(os.Stderr, "flush logs: %v\n", err)
		}
	}()
	actions.InitDefaultActions()
	plugins.InitDefaultPlugins()
	schedulerConf, params, err := schedulerDefaults()
	if err != nil {
		return err
	}

	var selected map[string]bool
	if only != "" {
		selected = map[string]bool{}
		for _, id := range strings.Split(only, ",") {
			selected[strings.TrimSpace(id)] = true
		}
	}

	fmt.Printf("KAI scheduler EDD: %s (%d cases), actions %q\n\n", datasetPath, len(ds.Cases), schedulerConf.Actions)
	var results []*CaseResult
	for i := range ds.Cases {
		c := &ds.Cases[i]
		if selected != nil && !selected[c.ID] {
			continue
		}
		res := runCase(c, schedulerConf, params, timeout)
		results = append(results, res)
		printCase(res, verbose)
	}
	printSummary(results)

	if jsonOut != "" {
		raw, err := json.MarshalIndent(map[string]any{
			"dataset": datasetPath, "actions": schedulerConf.Actions, "summary": summarize(results), "cases": results,
		}, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(jsonOut, raw, 0o644); err != nil {
			return err
		}
		fmt.Printf("\nper-case results written to %s\n", jsonOut)
	}
	return nil
}

func runCase(c *Case, schedulerConf *conf.SchedulerConfiguration, params *conf.SchedulerParams,
	timeout time.Duration) *CaseResult {
	start := time.Now()
	fail := func(err error) *CaseResult {
		return &CaseResult{
			ID: c.ID, Category: c.Category, Family: c.Family,
			GroundTruthScheduled: c.GroundTruth.WaitingWorkloadScheduled, WaitingPods: len(c.WaitingWorkload.Pods),
			Error: err.Error(), Reasons: []string{"error: " + err.Error()}, DurationMs: time.Since(start).Milliseconds(),
		}
	}
	r, err := newRound(c)
	if err != nil {
		return fail(err)
	}
	out, mismatches, err := runCycle(c, schedulerConf, params, timeout)
	if err != nil {
		res := fail(err)
		res.SnapshotMismatches = mismatches
		return res
	}
	res, err := scoreCase(c, r, out)
	if err != nil {
		return fail(err)
	}
	res.SnapshotMismatches = mismatches
	if len(mismatches) > 0 {
		res.Reasons = append(res.Reasons, "snapshot differs from the case: "+strings.Join(mismatches, "; "))
	}
	res.DurationMs = time.Since(start).Milliseconds()
	return res
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func schedState(b bool) string {
	if b {
		return "scheduled"
	}
	return "pending"
}

func printCase(res *CaseResult, verbose bool) {
	fmt.Printf("%-7s %-30s gt=%-9s kai=%-9s (1) found a solution: %-3s (2) found ground truth: %-3s %5dms\n",
		res.ID, res.Category, schedState(res.GroundTruthScheduled), schedState(res.KAIScheduled),
		yesNo(res.FoundSolution), yesNo(res.FoundGroundTruth), res.DurationMs)
	if verbose && (!res.FoundGroundTruth || len(res.SnapshotMismatches) > 0) {
		for _, reason := range res.Reasons {
			fmt.Printf("          - %s\n", reason)
		}
	}
}

type Summary struct {
	Cases                 int               `json:"cases"`
	FoundSolution         int               `json:"found_solution"`
	FoundGroundTruth      int               `json:"found_ground_truth"`
	ExactMatch            int               `json:"exact_match"`
	Schedulable           int               `json:"ground_truth_schedulable"`
	Unschedulable         int               `json:"ground_truth_unschedulable"`
	SolutionSchedulable   int               `json:"found_solution_schedulable"`
	SolutionUnschedulable int               `json:"found_solution_unschedulable"`
	TruthSchedulable      int               `json:"found_ground_truth_schedulable"`
	TruthUnschedulable    int               `json:"found_ground_truth_unschedulable"`
	KAIScheduled          int               `json:"kai_scheduled"`
	Errors                int               `json:"errors"`
	SnapshotMismatches    int               `json:"snapshot_mismatches"`
	FailureReasons        map[string]int    `json:"failure_reasons"`
	ByCategory            map[string][3]int `json:"by_category"` // cases, found solution, found ground truth
}

func summarize(results []*CaseResult) Summary {
	s := Summary{FailureReasons: map[string]int{}, ByCategory: map[string][3]int{}}
	for _, r := range results {
		s.Cases++
		cat := s.ByCategory[r.Category]
		cat[0]++
		if r.GroundTruthScheduled {
			s.Schedulable++
		} else {
			s.Unschedulable++
		}
		if r.KAIScheduled {
			s.KAIScheduled++
		}
		if r.FoundSolution {
			s.FoundSolution++
			cat[1]++
			if r.GroundTruthScheduled {
				s.SolutionSchedulable++
			} else {
				s.SolutionUnschedulable++
			}
		}
		if r.FoundGroundTruth {
			s.FoundGroundTruth++
			cat[2]++
			if r.GroundTruthScheduled {
				s.TruthSchedulable++
			} else {
				s.TruthUnschedulable++
			}
		}
		if r.ExactMatch {
			s.ExactMatch++
		}
		if r.Error != "" {
			s.Errors++
		}
		if len(r.SnapshotMismatches) > 0 {
			s.SnapshotMismatches++
		}
		s.ByCategory[r.Category] = cat
		if !r.FoundGroundTruth {
			classes := map[string]bool{}
			for _, reason := range r.Reasons {
				classes[reasonClass(reason)] = true
			}
			for class := range classes {
				s.FailureReasons[class]++
			}
		}
	}
	return s
}

// reasonClass groups a failure reason with others of its kind, dropping case-specific detail.
func reasonClass(reason string) string {
	for _, prefix := range []string{
		"KAI left the waiting workload pending", "KAI placed only", "KAI scheduled the waiting workload",
		"KAI: ", "G1:", "G3:", "G4:", "G5:", "G6:", "O1:", "O2:", "O3:", "O4:", "O5:", "snapshot differs", "error:",
	} {
		if strings.HasPrefix(reason, prefix) {
			switch prefix {
			case "KAI left the waiting workload pending":
				if strings.Contains(reason, "preempting") {
					return "KAI left the waiting workload pending; the ground truth schedules it with preemption"
				}
				return "KAI left the waiting workload pending; the ground truth schedules it without preemption"
			case "KAI: ":
				return "KAI: " + oneLine(strings.TrimPrefix(reason, "KAI: "), 90)
			}
			return prefix + classDetail(prefix)
		}
	}
	return reason
}

func classDetail(prefix string) string {
	return map[string]string{
		"KAI placed only":                    " part of the waiting workload",
		"KAI scheduled the waiting workload": "; the ground truth says it can't start",
		"G1:":                                " node capacity exceeded",
		"G3:":                                " idle room left (a waiting or preempted workload could start)",
		"G4:":                                " preemption without a reason",
		"G5:":                                " partial workload",
		"G6:":                                " topology constraint violated",
		"O1:":                                " quota balance differs",
		"O2:":                                " fair-share balance differs",
		"O3:":                                " priority usage differs",
		"O4:":                                " GPUs in use differ",
		"O5:":                                " preemption count differs",
		"snapshot differs":                   " from the case",
		"error:":                             " runner error",
	}[prefix]
}

func printSummary(results []*CaseResult) {
	s := summarize(results)
	fmt.Printf("\n================ SCORE (%d cases) ================\n", s.Cases)
	fmt.Printf("(1) found a solution:          %3d / %d\n", s.FoundSolution, s.Cases)
	fmt.Printf("      ground-truth schedulable:   %3d / %d  (KAI started the waiting workload with a valid layout)\n",
		s.SolutionSchedulable, s.Schedulable)
	fmt.Printf("      ground-truth unschedulable: %3d / %d  (KAI correctly left it pending, nothing preempted without reason)\n",
		s.SolutionUnschedulable, s.Unschedulable)
	fmt.Printf("(2) found ground-truth solution: %3d / %d  (same certcheck result as the certified optimum; ties pass)\n",
		s.FoundGroundTruth, s.Cases)
	fmt.Printf("      ground-truth schedulable:   %3d / %d\n", s.TruthSchedulable, s.Schedulable)
	fmt.Printf("      ground-truth unschedulable: %3d / %d\n", s.TruthUnschedulable, s.Unschedulable)
	fmt.Printf("    exact node-for-node match:   %3d / %d\n", s.ExactMatch, s.Cases)
	fmt.Printf("KAI started the waiting workload in %d cases; runner errors: %d; snapshot mismatches: %d\n",
		s.KAIScheduled, s.Errors, s.SnapshotMismatches)

	fmt.Printf("\nby category (cases, found solution, found ground truth):\n")
	cats := make([]string, 0, len(s.ByCategory))
	for c := range s.ByCategory {
		cats = append(cats, c)
	}
	sort.Strings(cats)
	for _, c := range cats {
		v := s.ByCategory[c]
		fmt.Printf("  %-32s %3d %3d %3d\n", c, v[0], v[1], v[2])
	}

	if len(s.FailureReasons) > 0 {
		fmt.Printf("\ncases that missed the ground truth, by reason (a case can have several reasons):\n")
		type kv struct {
			k string
			v int
		}
		var reasons []kv
		for k, v := range s.FailureReasons {
			reasons = append(reasons, kv{k, v})
		}
		slices.SortFunc(reasons, func(a, b kv) int {
			if a.v != b.v {
				return b.v - a.v
			}
			return strings.Compare(a.k, b.k)
		})
		for _, r := range reasons {
			fmt.Printf("  %4d  %s\n", r.v, r.k)
		}
	}
}
