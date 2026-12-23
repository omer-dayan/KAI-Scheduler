// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// The checker is a port of scheduling-blueprint/solver/model.py, which mirrors the Lean definitions
// that `certcheck eval` runs: Ctx.allowed (G1, G4, G5, G6), Ctx.no_room (G3), Ctx.key (O1, O2, O4, O5)
// and by_priority (O3). Function names follow model.py.

type groupRef struct {
	id  string
	key string
}

type evalPod struct {
	name     string
	workload int
	gpu      int
	queue    string
	prio     int
	// groups lists the pod's groups that ask for a topology key, outermost first.
	groups []groupRef
}

type queueDef struct {
	id     string
	quota  int
	weight int
}

// Layout maps a pod index (into round.pods) to the node it runs on.
type Layout map[int]string

type round struct {
	keys          []string
	nodes         []string
	capacity      map[string]int
	paths         map[string][]string
	queues        []queueDef
	pods          []evalPod
	podIndex      map[string]int
	workloadNames []string
	numRunning    int // pods[:numRunning] are the running pods
	running       Layout

	base      map[string]int
	fairShare map[string]int
	runUse    map[string]int
	levels    []int
}

func newRound(c *Case) (*round, error) {
	r := &round{
		keys:     c.Cluster.TopologyKeys,
		capacity: map[string]int{},
		paths:    map[string][]string{},
		podIndex: map[string]int{},
		running:  Layout{},
	}
	for _, n := range c.Cluster.Nodes {
		r.nodes = append(r.nodes, n.ID)
		r.capacity[n.ID] = n.GPUs
		path := make([]string, len(r.keys))
		for i, k := range r.keys {
			path[i] = n.Topology[k]
		}
		r.paths[n.ID] = path
	}
	seenQueue := map[string]bool{}
	for _, q := range c.Cluster.Queues {
		if seenQueue[q.ID] {
			continue
		}
		seenQueue[q.ID] = true
		r.queues = append(r.queues, queueDef{id: q.ID, quota: q.Quota, weight: q.Weight})
	}

	addWorkload := func(w *Workload) error {
		wi := len(r.workloadNames)
		r.workloadNames = append(r.workloadNames, w.ID)
		podGroups := map[string][]groupRef{}
		var collect func(g *Group, path []groupRef)
		collect = func(g *Group, path []groupRef) {
			if g.key() != "" {
				path = append(slices.Clone(path), groupRef{id: g.ID, key: g.key()})
			}
			for _, p := range g.Pods {
				podGroups[p] = path
			}
			for i := range g.SubGroups {
				collect(&g.SubGroups[i], path)
			}
		}
		collect(&w.Groups, nil)
		for _, p := range w.Pods {
			if _, dup := r.podIndex[p.ID]; dup {
				return fmt.Errorf("duplicate pod id %s", p.ID)
			}
			r.podIndex[p.ID] = len(r.pods)
			r.pods = append(r.pods, evalPod{
				name: p.ID, workload: wi, gpu: p.GPUs, queue: w.Queue, prio: w.Priority, groups: podGroups[p.ID],
			})
		}
		return nil
	}
	for i := range c.RunningWorkloads {
		w := &c.RunningWorkloads[i]
		if err := addWorkload(w); err != nil {
			return nil, err
		}
		for pod, node := range w.Placement {
			r.running[r.podIndex[pod]] = node
		}
	}
	r.numRunning = len(r.pods)
	if err := addWorkload(&c.WaitingWorkload); err != nil {
		return nil, err
	}

	r.base = map[string]int{}
	for _, q := range r.queues {
		r.base[q.id] = min(q.quota, r.demand(q.id))
	}
	r.fairShare = r.computeFairShare()
	r.runUse = map[string]int{}
	for _, q := range r.queues {
		r.runUse[q.id] = r.queueUse(q.id, r.running)
	}
	top := 0
	for _, p := range r.pods {
		top = max(top, p.prio)
	}
	for l := top; l >= 0; l-- {
		r.levels = append(r.levels, l)
	}
	return r, nil
}

func (r *round) layoutFromNames(m map[string]string) (Layout, error) {
	L := Layout{}
	for pod, node := range m {
		i, ok := r.podIndex[pod]
		if !ok {
			return nil, fmt.Errorf("unknown pod %s", pod)
		}
		L[i] = node
	}
	return L, nil
}

// domain is Cluster.domain: the node's path down to key k; an unknown key is the finest.
func (r *round) domain(k string, n string) string {
	i := slices.Index(r.keys, k)
	if i < 0 {
		i = len(r.keys)
	}
	path := r.paths[n]
	return strings.Join(path[:min(i+1, len(path))], "/")
}

func (r *round) used(L Layout, n string) int {
	s := 0
	for i, m := range L {
		if m == n {
			s += r.pods[i].gpu
		}
	}
	return s
}

func (r *round) queueUse(q string, L Layout) int {
	s := 0
	for i := range L {
		if r.pods[i].queue == q {
			s += r.pods[i].gpu
		}
	}
	return s
}

func (r *round) demand(q string) int {
	s := 0
	for _, p := range r.pods {
		if p.queue == q {
			s += p.gpu
		}
	}
	return s
}

func (r *round) prioUse(q string, l int, L Layout) int {
	s := 0
	for i := range L {
		if p := r.pods[i]; p.queue == q && p.prio == l {
			s += p.gpu
		}
	}
	return s
}

// byPriority is by_priority: the queue's GPUs in use per priority level, highest level first (O3).
func (r *round) byPriority(q string, L Layout) []int {
	out := make([]int, len(r.levels))
	for j, l := range r.levels {
		out[j] = r.prioUse(q, l, L)
	}
	return out
}

// computeFairShare is fair_share (fairShareFast): base, then the remaining GPUs one at a time to the
// queue with the least over-base share per weight that still has demand.
func (r *round) computeFairShare() map[string]int {
	f := map[string]int{}
	dem := map[string]int{}
	weight := map[string]int{}
	sumF := 0
	for _, q := range r.queues {
		f[q.id] = r.base[q.id]
		dem[q.id] = r.demand(q.id)
		weight[q.id] = q.weight
		sumF += f[q.id]
	}
	total := 0
	for _, n := range r.nodes {
		total += r.capacity[n]
	}
	for step := 0; step < max(0, total-sumF); step++ {
		pick := ""
		for _, q := range r.queues {
			if f[q.id] >= dem[q.id] {
				continue
			}
			if pick == "" || (f[q.id]-r.base[q.id])*weight[pick] < (f[pick]-r.base[pick])*weight[q.id] {
				pick = q.id
			}
		}
		if pick == "" {
			break
		}
		f[pick]++
	}
	return f
}

type ratio struct{ u, b int }

func ratios(bs []int) []ratio {
	var rs []ratio
	for _, b := range bs {
		if b <= 0 {
			continue
		}
		for u := 0; u <= b; u++ {
			rs = append(rs, ratio{u, b})
		}
	}
	sort.SliceStable(rs, func(i, j int) bool { return rs[i].u*rs[j].b < rs[j].u*rs[i].b })
	return rs
}

// balance is balanceU with U q = queueUse q L.
func (r *round) balance(b map[string]int, L Layout) []int {
	bs := make([]int, 0, len(r.queues))
	us := make([]ratio, 0, len(r.queues))
	for _, q := range r.queues {
		bs = append(bs, b[q.id])
		us = append(us, ratio{min(r.queueUse(q.id, L), b[q.id]), b[q.id]})
	}
	rs := ratios(bs)
	out := make([]int, len(rs))
	for j, t := range rs {
		for _, x := range us {
			if x.b > 0 && t.u*x.b < x.u*t.b {
				out[j]++
			}
		}
	}
	return out
}

func (r *round) runningWorkloads() []int {
	var out []int
	for i := 0; i < r.numRunning; i++ {
		if !slices.Contains(out, r.pods[i].workload) {
			out = append(out, r.pods[i].workload)
		}
	}
	return out
}

// brokenWorkloads are the running workloads not kept whole: a pod of theirs is gone or moved.
func (r *round) brokenWorkloads(L Layout) map[int]bool {
	broken := map[int]bool{}
	for i, n := range r.running {
		if m, ok := L[i]; !ok || m != n {
			broken[r.pods[i].workload] = true
		}
	}
	return broken
}

// key is Ctx.key: O1 (balance against base), O2 (balance against fair share), O4 (GPUs in use) and
// O5 (running workloads kept whole), compared lexicographically.
func (r *round) key(L Layout) []int {
	k := append(r.balance(r.base, L), r.balance(r.fairShare, L)...)
	g := 0
	for i, n := range L {
		if _, ok := r.capacity[n]; ok {
			g += r.pods[i].gpu
		}
	}
	return append(k, g, len(r.runningWorkloads())-len(r.brokenWorkloads(L)))
}

// rsn is Ctx.rsn: starting p is a reason to preempt the running pod x (G4).
func (r *round) rsn(x, p evalPod) bool {
	return (p.queue == x.queue && x.prio < p.prio) ||
		(r.fairShare[x.queue] < r.runUse[x.queue] && r.runUse[p.queue] < r.fairShare[p.queue])
}

// violations is Ctx.allowed, returning why a layout is not allowed (none when it is).
func (r *round) violations(L Layout) []string {
	var out []string
	for _, n := range r.nodes {
		if u := r.used(L, n); u > r.capacity[n] {
			out = append(out, fmt.Sprintf("G1: node %s uses %d of %d GPUs", n, u, r.capacity[n]))
		}
	}
	for i, n := range L {
		if _, ok := r.capacity[n]; !ok {
			out = append(out, fmt.Sprintf("pod %s on unknown node %s", r.pods[i].name, n))
		}
	}

	placedWorkloads := map[int]bool{}
	for i := range L {
		placedWorkloads[r.pods[i].workload] = true
	}
	partial := map[int]bool{}
	for i, p := range r.pods {
		if _, ok := L[i]; !ok && placedWorkloads[p.workload] {
			partial[p.workload] = true
		}
	}
	for _, w := range sortedKeys(partial) {
		out = append(out, fmt.Sprintf("G5: %s runs only part of its pods", r.workloadNames[w]))
	}

	type groupID struct {
		workload int
		group    groupRef
	}
	seen := map[groupID]string{}
	bad := map[groupID]bool{}
	for _, i := range sortedKeys(L) {
		p, n := r.pods[i], L[i]
		for _, g := range p.groups {
			id := groupID{p.workload, g}
			d := r.domain(g.key, n)
			if prev, ok := seen[id]; !ok {
				seen[id] = d
			} else if prev != d && !bad[id] {
				bad[id] = true
				out = append(out, fmt.Sprintf("G6: %s group %s (%s) spans %s and %s",
					r.workloadNames[p.workload], g.id, g.key, prev, d))
			}
		}
	}

	broken := r.brokenWorkloads(L)
	noReason := map[int]bool{}
	for x := range r.running {
		xp := r.pods[x]
		if !broken[xp.workload] {
			continue
		}
		hasReason := false
		for y := range L {
			if y >= r.numRunning && r.rsn(xp, r.pods[y]) {
				hasReason = true
				break
			}
		}
		if !hasReason {
			noReason[xp.workload] = true
		}
	}
	for _, w := range sortedKeys(noReason) {
		out = append(out, fmt.Sprintf("G4: %s preempted without a reason", r.workloadNames[w]))
	}
	return out
}

type freeNode struct {
	node string
	free int
}

func (r *round) free(L Layout) []freeNode {
	out := make([]freeNode, len(r.nodes))
	for j, n := range r.nodes {
		out[j] = freeNode{n, max(0, r.capacity[n]-r.used(L, n))}
	}
	return out
}

type placed struct {
	pod  int
	node string
}

func (r *round) near(p int, n string, y placed) bool {
	pp, q := r.pods[p], r.pods[y.pod]
	if pp.workload != q.workload {
		return true
	}
	for _, g := range pp.groups {
		if slices.Contains(q.groups, g) && r.domain(g.key, n) != r.domain(g.key, y.node) {
			return false
		}
	}
	return true
}

// place is place: a node for each pod, in node order next to the pods placed already, backtracking.
func (r *round) place(fr []freeNode, acc []placed, ps []int) []placed {
	if len(ps) == 0 {
		return []placed{}
	}
	for _, q := range ps {
		fits := false
		for _, f := range fr {
			if r.pods[q].gpu <= f.free {
				fits = true
				break
			}
		}
		if !fits {
			return nil
		}
	}
	p := ps[0]
	for j, f := range fr {
		if r.pods[p].gpu > f.free {
			continue
		}
		ok := true
		for _, y := range acc {
			if !r.near(p, f.node, y) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		next := slices.Clone(fr)
		next[j].free -= r.pods[p].gpu
		if rest := r.place(next, append([]placed{{p, f.node}}, acc...), ps[1:]); rest != nil {
			return append([]placed{{p, f.node}}, rest...)
		}
	}
	return nil
}

// roomFor is the negation of Ctx.no_room: the first workload left out that could start in the free
// room (G3), or -1.
func (r *round) roomFor(L Layout) int {
	var waiting []int
	for i := range r.pods {
		if _, ok := L[i]; !ok {
			waiting = append(waiting, i)
		}
	}
	fr := r.free(L)
	var order []int
	for _, i := range waiting {
		if !slices.Contains(order, r.pods[i].workload) {
			order = append(order, r.pods[i].workload)
		}
	}
	for _, w := range order {
		var ps []int
		for _, i := range waiting {
			if r.pods[i].workload == w {
				ps = append(ps, i)
			}
		}
		if r.place(fr, nil, ps) != nil {
			return w
		}
	}
	return -1
}

// Evaluation is what `certcheck eval` reports for a layout.
type Evaluation struct {
	Violations []string         `json:"violations,omitempty"`
	RoomFor    string           `json:"idle_room_for,omitempty"`
	Key        []int            `json:"-"`
	ByPriority map[string][]int `json:"priority_usage"`
	GPUsInUse  int              `json:"gpus_in_use"`
	Preempted  []string         `json:"preempted,omitempty"`
}

func (e *Evaluation) Allowed() bool { return len(e.Violations) == 0 }
func (e *Evaluation) NoRoom() bool  { return e.RoomFor == "" }

func (r *round) evaluate(L Layout) *Evaluation {
	e := &Evaluation{Violations: r.violations(L), Key: r.key(L), ByPriority: map[string][]int{}}
	if w := r.roomFor(L); w >= 0 {
		e.RoomFor = r.workloadNames[w]
	}
	for _, q := range r.queues {
		e.ByPriority[q.id] = r.byPriority(q.id, L)
	}
	e.GPUsInUse = e.Key[len(e.Key)-2]
	for _, w := range sortedKeys(r.brokenWorkloads(L)) {
		e.Preempted = append(e.Preempted, r.workloadNames[w])
	}
	return e
}

// sameResult is the `score` command's pass condition: certcheck eval gives both layouts the same
// result (allowed, no idle room, same objective key and per-queue priority usage).
func sameResult(a, b *Evaluation) bool {
	if a.Allowed() != b.Allowed() || a.NoRoom() != b.NoRoom() || !slices.Equal(a.Key, b.Key) {
		return false
	}
	for q, v := range b.ByPriority {
		if !slices.Equal(a.ByPriority[q], v) {
			return false
		}
	}
	return true
}

func sortedKeys[V any](m map[int]V) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	return keys
}
