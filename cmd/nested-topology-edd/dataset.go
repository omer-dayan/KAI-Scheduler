// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"os"
)

// The schema of nested_topology_200.json, as written by
// scheduling-blueprint/eval/generate_nested_topology_cases.py (case_json).

type Dataset struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Cases       []Case `json:"cases"`
}

type Case struct {
	ID               string     `json:"id"`
	Category         string     `json:"category"`
	CategoryNumber   int        `json:"category_number"`
	Family           string     `json:"family"`
	Tags             []string   `json:"tags"`
	Description      string     `json:"description"`
	Cluster          Cluster    `json:"cluster"`
	RunningWorkloads []Workload `json:"running_workloads"`
	WaitingWorkload  Workload   `json:"waiting_workload"`
	GroundTruth      Truth      `json:"ground_truth"`
}

type Cluster struct {
	TopologyKeys []string    `json:"topology_keys"`
	Nodes        []Node      `json:"nodes"`
	Queues       []QueueSpec `json:"queues"`
}

type Node struct {
	ID       string            `json:"id"`
	GPUs     int               `json:"gpus"`
	Topology map[string]string `json:"topology"`
}

type QueueSpec struct {
	ID     string `json:"id"`
	Quota  int    `json:"quota"`
	Weight int    `json:"weight"`
}

type Workload struct {
	ID        string            `json:"id"`
	Queue     string            `json:"queue"`
	Priority  int               `json:"priority"`
	Shape     string            `json:"shape"`
	Pods      []PodSpec         `json:"pods"`
	Groups    Group             `json:"groups"`
	Placement map[string]string `json:"placement,omitempty"`
}

type PodSpec struct {
	ID   string `json:"id"`
	GPUs int    `json:"gpus"`
}

// Group is one node of a workload's group tree. A nil TopologyKey means unconstrained.
type Group struct {
	ID          string   `json:"id"`
	TopologyKey *string  `json:"topology_key"`
	Pods        []string `json:"pods,omitempty"`
	SubGroups   []Group  `json:"subgroups,omitempty"`
}

type Truth struct {
	WaitingWorkloadScheduled bool              `json:"waiting_workload_scheduled"`
	WaitingWorkloadPlacement map[string]string `json:"waiting_workload_placement"`
	WaitingGroupDomains      map[string]string `json:"waiting_group_domains"`
	FullLayout               map[string]string `json:"full_layout"`
	PreemptedWorkloads       []string          `json:"preempted_workloads"`
	RestartedWorkloads       []string          `json:"restarted_workloads"`
	Objective                Objective         `json:"objective"`
	LeanVerified             bool              `json:"lean_verified"`
}

type Objective struct {
	Queues        map[string]QueueObjective `json:"queues"`
	GPUsInUse     int                       `json:"gpus_in_use"`
	GPUsTotal     int                       `json:"gpus_total"`
	WorkloadsKept int                       `json:"workloads_kept"`
	Preemptions   int                       `json:"preemptions"`
}

type QueueObjective struct {
	FairShare     int            `json:"fair_share"`
	GPUsBefore    int            `json:"gpus_before"`
	GPUsAfter     int            `json:"gpus_after"`
	PriorityUsage map[string]int `json:"priority_usage"`
}

func loadDataset(path string) (*Dataset, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var ds Dataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &ds, nil
}

func (g *Group) key() string {
	if g.TopologyKey == nil {
		return ""
	}
	return *g.TopologyKey
}

// walk visits the group tree in preorder, passing each group's parent (nil for the root).
func (g *Group) walk(parent *Group, visit func(g, parent *Group)) {
	visit(g, parent)
	for i := range g.SubGroups {
		g.SubGroups[i].walk(g, visit)
	}
}
