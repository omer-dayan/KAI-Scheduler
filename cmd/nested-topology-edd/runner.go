// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/spf13/pflag"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kai-scheduler/KAI-scheduler/cmd/scheduler/app"
	"github.com/kai-scheduler/KAI-scheduler/cmd/scheduler/app/options"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/api"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/api/common_info"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/api/eviction_info"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/api/pod_info"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/api/podgroup_info"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/api/podgroup_info/subgroup_info"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/api/resource_info"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/api/topology_info"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/cache"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/conf"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/conf_util"
	"github.com/kai-scheduler/KAI-scheduler/pkg/scheduler/framework"
	kaischedulerfake "github.com/kai-scheduler/api/client/clientset/versioned/fake"
)

// recordingCache is the real scheduler cache with the scheduling decisions of the cycle recorded on
// the way through. Every call is delegated unchanged.
type recordingCache struct {
	cache.Cache
	waitingPodGroup string

	mu         sync.Mutex
	bound      map[string]string // pod name -> node
	pipelined  map[string]string // pod name -> node
	evicted    map[string]bool   // pod name
	waitingFit string
}

func (rc *recordingCache) Bind(podInfo *pod_info.PodInfo, hostname string, annotations map[string]string,
	numa cache.NUMAPrediction) error {
	rc.mu.Lock()
	rc.bound[podInfo.Name] = hostname
	rc.mu.Unlock()
	return rc.Cache.Bind(podInfo, hostname, annotations, numa)
}

func (rc *recordingCache) TaskPipelined(task *pod_info.PodInfo, message string) {
	rc.mu.Lock()
	rc.pipelined[task.Name] = task.NodeName
	rc.mu.Unlock()
	rc.Cache.TaskPipelined(task, message)
}

func (rc *recordingCache) Evict(pod *v1.Pod, job *podgroup_info.PodGroupInfo,
	metadata eviction_info.EvictionMetadata, message string) error {
	rc.mu.Lock()
	rc.evicted[pod.Name] = true
	rc.mu.Unlock()
	return rc.Cache.Evict(pod, job, metadata, message)
}

func (rc *recordingCache) RecordJobStatusEvent(job *podgroup_info.PodGroupInfo,
	resolve func(*podgroup_info.PodGroupInfo, *pod_info.PodInfo) ([]*common_info.TasksFitError, error)) error {
	if job.Name == rc.waitingPodGroup && len(job.JobFitErrors) > 0 {
		rc.mu.Lock()
		rc.waitingFit = common_info.JobFitErrorsToDetailedMessage(job.JobFitErrors)
		rc.mu.Unlock()
	}
	return rc.Cache.RecordJobStatusEvent(job, resolve)
}

// cycleOutcome is what KAI decided in one scheduling cycle, by dataset pod id.
type cycleOutcome struct {
	Bound      map[string]string `json:"bound,omitempty"`
	Pipelined  map[string]string `json:"pipelined,omitempty"`
	Evicted    []string          `json:"evicted,omitempty"`
	FitMessage string            `json:"kai_fit_message,omitempty"`
	// Notes flag disagreements between what the cache was asked to do and what reached the fake
	// clientsets (BindRequests created, pods deleted).
	Notes []string `json:"notes,omitempty"`
}

// schedulerDefaults are the scheduler's production defaults: the default flag values and the
// built-in scheduler configuration.
func schedulerDefaults() (*conf.SchedulerConfiguration, *conf.SchedulerParams, error) {
	opt := options.NewServerOption()
	fs := pflag.NewFlagSet("kai-scheduler", pflag.ContinueOnError)
	opt.AddFlags(fs)
	if err := fs.Parse(nil); err != nil {
		return nil, nil, err
	}
	config := conf.GetConfig()
	config.ResourceReservationAppLabelValue = opt.ResourceReservationAppLabel
	config.CPUWorkerNodeLabelKey = opt.CPUWorkerNodeLabelKey
	config.GPUWorkerNodeLabelKey = opt.GPUWorkerNodeLabelKey
	config.MIGWorkerNodeLabelKey = opt.MIGWorkerNodeLabelKey

	schedulerConf, err := conf_util.GetDefaultSchedulerConf()
	if err != nil {
		return nil, nil, err
	}
	return schedulerConf, app.BuildSchedulerParams(opt), nil
}

// runCycle loads the case into fake clientsets, lets the real cache sync from them and take its
// snapshot, and runs one scheduling cycle.
func runCycle(c *Case, schedulerConf *conf.SchedulerConfiguration, params *conf.SchedulerParams,
	timeout time.Duration) (*cycleOutcome, []string, error) {
	objs, err := buildObjects(c)
	if err != nil {
		return nil, nil, err
	}
	kubeClient := fake.NewSimpleClientset(objs.kube...)
	kaiClient := kaischedulerfake.NewSimpleClientset(objs.kai...)

	actions, err := conf_util.GetActionsFromConfig(schedulerConf)
	if err != nil {
		return nil, nil, err
	}
	var evictionActions []string
	for _, a := range actions {
		if framework.IsEvictionAction(a.Name()) {
			evictionActions = append(evictionActions, string(a.Name()))
		}
	}

	schedulerCache, err := cache.New(&cache.SchedulerCacheParams{
		KubeClient:                  kubeClient,
		KAISchedulerClient:          kaiClient,
		SchedulerName:               params.SchedulerName,
		NodePoolParams:              params.PartitionParams,
		RestrictNodeScheduling:      params.RestrictSchedulingNodes,
		DetailedFitErrors:           params.DetailedFitErrors,
		ScheduleCSIStorage:          params.ScheduleCSIStorage,
		FullHierarchyFairness:       params.FullHierarchyFairness,
		AllowConsolidatingReclaim:   params.AllowConsolidatingReclaim,
		NumOfStatusRecordingWorkers: params.NumOfStatusRecordingWorkers,
		UpdatePodEvictionCondition:  params.UpdatePodEvictionCondition,
		StuckInReleasingThreshold:   params.StuckInReleasingThreshold,
		DiscoveryClient:             kubeClient.Discovery(),
		EvictionActionNames:         evictionActions,
		NoActions:                   schedulerConf.NoActions(),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("create scheduler cache: %w", err)
	}
	rc := &recordingCache{
		Cache: schedulerCache, waitingPodGroup: objs.waitingPodGroup,
		bound: map[string]string{}, pipelined: map[string]string{}, evicted: map[string]bool{},
	}

	stopCh := make(chan struct{})
	defer close(stopCh)
	rc.Run(stopCh)
	rc.WaitForCacheSync(stopCh)

	snapshot, err := rc.Snapshot()
	if err != nil {
		return nil, nil, fmt.Errorf("snapshot: %w", err)
	}
	snapshotMismatches := verifySnapshot(c, objs, snapshot)

	done := make(chan struct{})
	go func() {
		defer close(done)
		scheduler.NewSchedulerWithCache(rc, schedulerConf, params, http.NewServeMux()).RunOnce()
		rc.WaitForWorkers(stopCh)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		return nil, snapshotMismatches, fmt.Errorf("scheduling cycle did not finish within %v", timeout)
	}

	out := &cycleOutcome{Bound: map[string]string{}, Pipelined: map[string]string{}, FitMessage: rc.waitingFit}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	for name, node := range rc.bound {
		out.Bound[objs.podNames[name]] = node
	}
	for name, node := range rc.pipelined {
		out.Pipelined[objs.podNames[name]] = node
	}
	for name := range rc.evicted {
		out.Evicted = append(out.Evicted, objs.podNames[name])
	}
	sort.Strings(out.Evicted)

	bindRequests, err := kaiClient.SchedulingV1alpha2().BindRequests(namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return nil, snapshotMismatches, err
	}
	requested := map[string]string{}
	for _, br := range bindRequests.Items {
		requested[br.Spec.PodName] = br.Spec.SelectedNode
	}
	for name, node := range rc.bound {
		if requested[name] != node {
			out.Notes = append(out.Notes, fmt.Sprintf("bind of %s to %s has no BindRequest", name, node))
		}
	}
	pods, err := kubeClient.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return nil, snapshotMismatches, err
	}
	remaining := map[string]bool{}
	for _, p := range pods.Items {
		remaining[p.Name] = true
	}
	for name := range rc.evicted {
		if remaining[name] {
			out.Notes = append(out.Notes, fmt.Sprintf("evicted pod %s was not deleted", name))
		}
	}
	return out, snapshotMismatches, nil
}

// verifySnapshot checks that the cache's snapshot describes the case: nodes and their free GPUs,
// queues, the topology, and each workload's PodGroup with its subgroup tree and topology levels.
func verifySnapshot(c *Case, objs *clusterObjects, s *api.ClusterInfo) []string {
	var out []string
	bad := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }

	used := map[string]int{}
	for _, w := range c.RunningWorkloads {
		for _, p := range w.Pods {
			used[w.Placement[p.ID]] += p.GPUs
		}
	}
	if len(s.Nodes) != len(c.Cluster.Nodes) {
		bad("snapshot has %d nodes, case has %d", len(s.Nodes), len(c.Cluster.Nodes))
	}
	for _, n := range c.Cluster.Nodes {
		ni, ok := s.Nodes[n.ID]
		if !ok {
			bad("node %s missing from snapshot", n.ID)
			continue
		}
		if got := int(ni.AllocatableVector.Get(resource_info.GPUIndex)); got != n.GPUs {
			bad("node %s: %d allocatable GPUs, want %d", n.ID, got, n.GPUs)
		}
		if got := int(ni.UsedVector.Get(resource_info.GPUIndex)); got != used[n.ID] {
			bad("node %s: %d used GPUs, want %d", n.ID, got, used[n.ID])
		}
		for _, k := range c.Cluster.TopologyKeys {
			if ni.Node.Labels[k] != n.Topology[k] {
				bad("node %s: label %s=%q, want %q", n.ID, k, ni.Node.Labels[k], n.Topology[k])
			}
		}
	}

	for _, q := range c.Cluster.Queues {
		qi, ok := s.Queues[common_info.QueueID(q.ID)]
		if !ok {
			bad("queue %s missing from snapshot", q.ID)
			continue
		}
		if int(qi.Resources.GPU.Quota) != q.Quota || int(qi.Resources.GPU.OverQuotaWeight) != q.Weight {
			bad("queue %s: quota %v weight %v, want %d %d", q.ID, qi.Resources.GPU.Quota,
				qi.Resources.GPU.OverQuotaWeight, q.Quota, q.Weight)
		}
	}

	if len(s.Topologies) != 1 || len(s.Topologies[0].Spec.Levels) != len(c.Cluster.TopologyKeys) {
		bad("snapshot topologies do not match keys %v", c.Cluster.TopologyKeys)
	} else {
		for i, l := range s.Topologies[0].Spec.Levels {
			if l.NodeLabel != c.Cluster.TopologyKeys[i] {
				bad("topology level %d is %s, want %s", i, l.NodeLabel, c.Cluster.TopologyKeys[i])
			}
		}
	}

	workloads := append(append([]Workload{}, c.RunningWorkloads...), c.WaitingWorkload)
	if len(s.PodGroupInfos) != len(workloads) {
		bad("snapshot has %d podgroups, case has %d workloads", len(s.PodGroupInfos), len(workloads))
	}
	for i := range workloads {
		w := &workloads[i]
		pgi, ok := s.PodGroupInfos[common_info.NewPodGroupID(namespace, k8sName(w.ID))]
		if !ok {
			bad("podgroup for %s missing from snapshot", w.ID)
			continue
		}
		if string(pgi.Queue) != w.Queue {
			bad("%s: queue %s, want %s", w.ID, pgi.Queue, w.Queue)
		}
		if pgi.Priority != int32(priorityOffset+w.Priority) {
			bad("%s: priority %d, want %d", w.ID, pgi.Priority, priorityOffset+w.Priority)
		}
		if len(pgi.GetAllPodsMap()) != len(w.Pods) {
			bad("%s: %d pods in snapshot, want %d", w.ID, len(pgi.GetAllPodsMap()), len(w.Pods))
		}
		if pgi.RootSubGroupSet == nil {
			bad("%s: no subgroup tree", w.ID)
			continue
		}
		out = append(out, compareGroupTree(w, &w.Groups, pgi.RootSubGroupSet, objs)...)
	}
	return out
}

func compareGroupTree(w *Workload, g *Group, sgs *subgroup_info.SubGroupSet, objs *clusterObjects) []string {
	var out []string
	if lvl := requiredLevel(sgs.GetTopologyConstraint()); lvl != g.key() {
		out = append(out, fmt.Sprintf("%s group %s: required level %q, want %q", w.ID, g.ID, lvl, g.key()))
	}
	if len(g.SubGroups) == 0 {
		podSets := sgs.GetDirectPodSets()
		if len(podSets) != 1 {
			return append(out, fmt.Sprintf("%s group %s: %d pod sets, want 1", w.ID, g.ID, len(podSets)))
		}
		return append(out, comparePodSet(w, g, podSets[0], objs)...)
	}
	children := map[string]*Group{}
	for i := range g.SubGroups {
		children[k8sName(g.SubGroups[i].ID)] = &g.SubGroups[i]
	}
	seen := 0
	for _, child := range sgs.GetDirectSubgroupsSets() {
		if cg, ok := children[child.GetName()]; ok {
			seen++
			out = append(out, compareGroupTree(w, cg, child, objs)...)
		}
	}
	for _, ps := range sgs.GetDirectPodSets() {
		if cg, ok := children[ps.GetName()]; ok {
			seen++
			if lvl := requiredLevel(ps.GetTopologyConstraint()); lvl != cg.key() {
				out = append(out, fmt.Sprintf("%s group %s: required level %q, want %q", w.ID, cg.ID, lvl, cg.key()))
			}
			out = append(out, comparePodSet(w, cg, ps, objs)...)
		}
	}
	if seen != len(g.SubGroups) {
		out = append(out, fmt.Sprintf("%s group %s: %d of %d subgroups in snapshot", w.ID, g.ID, seen, len(g.SubGroups)))
	}
	return out
}

func comparePodSet(w *Workload, g *Group, ps *subgroup_info.PodSet, objs *clusterObjects) []string {
	var out []string
	if int(ps.GetMinAvailable()) != len(g.Pods) {
		out = append(out, fmt.Sprintf("%s group %s: minAvailable %d, want %d", w.ID, g.ID, ps.GetMinAvailable(), len(g.Pods)))
	}
	want := map[string]bool{}
	for _, p := range g.Pods {
		want[p] = true
	}
	for _, pi := range ps.GetPodInfos() {
		if !want[objs.podNames[pi.Name]] {
			out = append(out, fmt.Sprintf("%s group %s: unexpected pod %s", w.ID, g.ID, pi.Name))
		}
	}
	if len(ps.GetPodInfos()) != len(g.Pods) {
		out = append(out, fmt.Sprintf("%s group %s: %d pods, want %d", w.ID, g.ID, len(ps.GetPodInfos()), len(g.Pods)))
	}
	return out
}

func requiredLevel(tc *topology_info.TopologyConstraintInfo) string {
	if tc == nil {
		return ""
	}
	return tc.RequiredLevel
}
