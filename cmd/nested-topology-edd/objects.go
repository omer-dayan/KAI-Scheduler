// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	commonconstants "github.com/kai-scheduler/api/constants"
	kaiv1alpha1 "github.com/kai-scheduler/api/kai/v1alpha1"
	enginev2 "github.com/kai-scheduler/api/scheduling/v2"
	enginev2alpha2 "github.com/kai-scheduler/api/scheduling/v2alpha2"
)

const (
	namespace    = "edd"
	topologyName = "edd-topology"
	parentQueue  = "edd-department"
	gpuResource  = v1.ResourceName("nvidia.com/gpu")
	// Dataset priorities (0..3) are offset so every workload stays below the non-preemptible
	// threshold (100) and is therefore preemptible, as in the dataset.
	priorityOffset = 50
)

// clusterObjects are the objects a case puts in the fake clientsets: kube holds what client-go
// serves (Nodes, Pods, PriorityClasses), kai what the KAI clientset serves (Queues, PodGroups, Topology).
type clusterObjects struct {
	kube []runtime.Object
	kai  []runtime.Object
	// podNames maps a Kubernetes pod name back to the dataset pod id.
	podNames map[string]string
	// waitingPodGroup is the name of the waiting workload's PodGroup.
	waitingPodGroup string
}

func k8sName(id string) string {
	return strings.ToLower(strings.NewReplacer("/", "-", "_", "-").Replace(id))
}

func buildObjects(c *Case) (*clusterObjects, error) {
	objs := &clusterObjects{podNames: map[string]string{}}
	created := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	levels := make([]kaiv1alpha1.TopologyLevel, 0, len(c.Cluster.TopologyKeys))
	for _, k := range c.Cluster.TopologyKeys {
		levels = append(levels, kaiv1alpha1.TopologyLevel{NodeLabel: k})
	}
	objs.kai = append(objs.kai, &kaiv1alpha1.Topology{
		ObjectMeta: metav1.ObjectMeta{Name: topologyName, UID: "topology"},
		Spec:       kaiv1alpha1.TopologySpec{Levels: levels},
	})

	totalGPUs := 0
	for _, n := range c.Cluster.Nodes {
		totalGPUs += n.GPUs
		labels := map[string]string{v1.LabelHostname: n.ID}
		for _, k := range c.Cluster.TopologyKeys {
			v, ok := n.Topology[k]
			if !ok {
				return nil, fmt.Errorf("node %s has no label for key %s", n.ID, k)
			}
			labels[k] = v
		}
		allocatable := v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("128"),
			v1.ResourceMemory: resource.MustParse("1Ti"),
			v1.ResourcePods:   resource.MustParse("110"),
			gpuResource:       *resource.NewQuantity(int64(n.GPUs), resource.DecimalSI),
		}
		objs.kube = append(objs.kube, &v1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: n.ID, UID: types.UID("node-" + n.ID), Labels: labels},
			Status: v1.NodeStatus{
				Capacity:    allocatable.DeepCopy(),
				Allocatable: allocatable,
				Conditions:  []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionTrue}},
			},
		})
	}

	unlimited := enginev2.QueueResource{Quota: -1, Limit: -1, OverQuotaWeight: 1}
	objs.kai = append(objs.kai, &enginev2.Queue{
		ObjectMeta: metav1.ObjectMeta{Name: parentQueue, UID: "queue-" + parentQueue},
		Spec: enginev2.QueueSpec{Resources: &enginev2.QueueResources{
			GPU: enginev2.QueueResource{Quota: float64(totalGPUs), Limit: -1, OverQuotaWeight: 1},
			CPU: unlimited, Memory: unlimited,
		}},
	})
	for _, q := range c.Cluster.Queues {
		objs.kai = append(objs.kai, &enginev2.Queue{
			ObjectMeta: metav1.ObjectMeta{Name: q.ID, UID: types.UID("queue-" + q.ID)},
			Spec: enginev2.QueueSpec{
				ParentQueue: parentQueue,
				Resources: &enginev2.QueueResources{
					GPU: enginev2.QueueResource{Quota: float64(q.Quota), Limit: -1, OverQuotaWeight: float64(q.Weight)},
					CPU: unlimited, Memory: unlimited,
				},
			},
		})
	}

	priorities := map[int]bool{}
	for _, w := range append(append([]Workload{}, c.RunningWorkloads...), c.WaitingWorkload) {
		priorities[w.Priority] = true
	}
	for p := range priorities {
		objs.kube = append(objs.kube, &schedulingv1.PriorityClass{
			ObjectMeta: metav1.ObjectMeta{Name: priorityClassName(p), UID: types.UID(priorityClassName(p))},
			Value:      int32(priorityOffset + p),
		})
	}

	for i := range c.RunningWorkloads {
		if err := objs.addWorkload(&c.RunningWorkloads[i], true, created); err != nil {
			return nil, err
		}
	}
	waitingCreated := metav1.NewTime(created.Add(time.Hour))
	if err := objs.addWorkload(&c.WaitingWorkload, false, waitingCreated); err != nil {
		return nil, err
	}
	objs.waitingPodGroup = k8sName(c.WaitingWorkload.ID)
	return objs, nil
}

func priorityClassName(p int) string { return fmt.Sprintf("edd-priority-%d", p) }

func topologyConstraint(key string) *enginev2alpha2.TopologyConstraint {
	if key == "" {
		return nil
	}
	return &enginev2alpha2.TopologyConstraint{Topology: topologyName, RequiredTopologyLevel: key}
}

// addWorkload adds a workload as one PodGroup and its pods. The root group is the PodGroup itself;
// every other group is a SubGroup whose parent is its enclosing group (nil for the root's children).
// Groups that hold pods are leaf SubGroups (PodSets), with minMember = all their pods; mid-level
// SubGroups leave minSubGroup unset, which requires all their children. The whole tree is thus one
// all-or-nothing gang, and each group with a key carries a required topology level.
func (objs *clusterObjects) addWorkload(w *Workload, running bool, created metav1.Time) error {
	pgName := k8sName(w.ID)
	pg := &enginev2alpha2.PodGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name: pgName, Namespace: namespace, UID: types.UID("pg-" + pgName), CreationTimestamp: created,
			Labels: map[string]string{commonconstants.DefaultQueueLabel: w.Queue},
		},
		Spec: enginev2alpha2.PodGroupSpec{
			Queue:             w.Queue,
			PriorityClassName: priorityClassName(w.Priority),
			Preemptibility:    enginev2alpha2.Preemptible,
		},
	}
	if tc := topologyConstraint(w.Groups.key()); tc != nil {
		pg.Spec.TopologyConstraint = *tc
	}

	podSubGroup := map[string]string{}
	if len(w.Groups.SubGroups) == 0 {
		pg.Spec.MinMember = ptr.To(int32(len(w.Groups.Pods)))
	} else {
		if len(w.Groups.Pods) > 0 {
			return fmt.Errorf("%s: root group holds both pods and subgroups", w.ID)
		}
		var err error
		w.Groups.walk(nil, func(g, parent *Group) {
			if parent == nil || err != nil {
				return
			}
			if len(g.Pods) > 0 && len(g.SubGroups) > 0 {
				err = fmt.Errorf("%s: group %s holds both pods and subgroups", w.ID, g.ID)
				return
			}
			sg := enginev2alpha2.SubGroup{Name: k8sName(g.ID), TopologyConstraint: topologyConstraint(g.key())}
			if parent != &w.Groups {
				sg.Parent = ptr.To(k8sName(parent.ID))
			}
			if len(g.SubGroups) == 0 {
				sg.MinMember = ptr.To(int32(len(g.Pods)))
				for _, p := range g.Pods {
					podSubGroup[p] = sg.Name
				}
			}
			pg.Spec.SubGroups = append(pg.Spec.SubGroups, sg)
		})
		if err != nil {
			return err
		}
	}
	objs.kai = append(objs.kai, pg)

	for _, p := range w.Pods {
		name := k8sName(p.ID)
		objs.podNames[name] = p.ID
		gpus := *resource.NewQuantity(int64(p.GPUs), resource.DecimalSI)
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: namespace, UID: types.UID("pod-" + name), CreationTimestamp: created,
				Annotations: map[string]string{commonconstants.PodGroupAnnotationForPod: pgName},
				Labels:      map[string]string{commonconstants.DefaultQueueLabel: w.Queue},
			},
			Spec: v1.PodSpec{
				SchedulerName:     commonconstants.DefaultSchedulerName,
				PriorityClassName: priorityClassName(w.Priority),
				Containers: []v1.Container{{
					Name: "main",
					Resources: v1.ResourceRequirements{
						Requests: v1.ResourceList{gpuResource: gpus},
						Limits:   v1.ResourceList{gpuResource: gpus},
					},
				}},
			},
			Status: v1.PodStatus{Phase: v1.PodPending},
		}
		if sg, ok := podSubGroup[p.ID]; ok {
			pod.Labels[commonconstants.SubGroupLabelKey] = sg
		}
		if running {
			node, ok := w.Placement[p.ID]
			if !ok {
				return fmt.Errorf("running pod %s has no placement", p.ID)
			}
			pod.Spec.NodeName = node
			pod.Status.Phase = v1.PodRunning
			pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodScheduled, Status: v1.ConditionTrue}}
			pod.Status.StartTime = &created
		}
		objs.kube = append(objs.kube, pod)
	}
	return nil
}
