package orchestrator

import (
	"context"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
	"sync"
)

// Noop is an in-memory Orchestrator.
//
// It exists so the control plane can boot, and its HTTP handlers can be tested,
// without a cluster. It is not a simulator: it records what it was asked to do
// and reports workloads as running.
type Noop struct {
	mu         sync.Mutex
	namespaces map[string]NamespaceSpec
	apps       map[string]AppSpec
	networks   map[string]PrivateNetwork
}

// Compile-time check that Noop satisfies the interface.
var _ Orchestrator = (*Noop)(nil)

// NewNoop returns an empty in-memory orchestrator.
func NewNoop() *Noop {
	return &Noop{
		namespaces: make(map[string]NamespaceSpec),
		apps:       make(map[string]AppSpec),
	}
}

func (n *Noop) EnsureNamespace(_ context.Context, spec NamespaceSpec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	spec.Limits = spec.Limits.OrDefaults()
	n.namespaces[spec.Name] = spec
	return nil
}

func (n *Noop) DeleteNamespace(_ context.Context, name string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.namespaces, name)
	for key, spec := range n.apps {
		if spec.Namespace == name {
			delete(n.apps, key)
		}
	}
	return nil
}

func (n *Noop) ApplyApp(_ context.Context, spec AppSpec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.apps[spec.Ref.String()] = spec
	return nil
}

func (n *Noop) DeleteApp(_ context.Context, ref Ref) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.apps, ref.String())
	return nil
}

func (n *Noop) AppStatus(_ context.Context, ref Ref) (AppStatus, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	spec, ok := n.apps[ref.String()]
	if !ok {
		return AppStatus{}, ErrNotFound
	}
	if spec.Schedule != "" && spec.Replicas > 0 {
		// Between runs, which is all an in-memory orchestrator ever is.
		return AppStatus{
			Phase: PhaseScheduled, ReleaseID: spec.ReleaseID,
			ConfigVersion: spec.ConfigVersion, AvailableCondition: true,
			Schedule: spec.Schedule,
		}, nil
	}
	if spec.Replicas == 0 {
		return AppStatus{
			Phase: PhaseStopped, ReleaseID: spec.ReleaseID,
			ConfigVersion: spec.ConfigVersion,
			Generation:    1, ObservedGeneration: 1,
			AvailableCondition: true,
		}, nil
	}
	return AppStatus{
		Phase: PhaseRunning, ReleaseID: spec.ReleaseID,
		ConfigVersion: spec.ConfigVersion,
		Generation:    1, ObservedGeneration: 1,
		Desired: spec.Replicas, Updated: spec.Replicas,
		Ready: spec.Replicas, Available: spec.Replicas,
		AvailableCondition: true,
	}, nil
}

func (n *Noop) Ping(context.Context) error { return nil }

// Compile-time check that Noop can run a pre-deploy command, so an app that
// has one deploys on an install with no cluster rather than being refused.
var _ PreDeployer = (*Noop)(nil)

// PreDeploy reports success without running anything. There is no image to
// run the command in, and an engine booted without a cluster is one somebody
// is clicking through rather than migrating a database with.
//
// It does refuse a namespace nobody ensured, as a cluster does: the command
// runs before the apply, and a caller that forgot to make the namespace first
// should find out here rather than on an app's first real deploy.
func (n *Noop) PreDeploy(_ context.Context, req PreDeployRequest) (PreDeployResult, error) {
	if err := req.App.Validate(); err != nil {
		return PreDeployResult{}, err
	}
	n.mu.Lock()
	_, ok := n.namespaces[req.App.Namespace]
	n.mu.Unlock()
	if !ok {
		return PreDeployResult{}, fmt.Errorf("noop: namespace %q: %w", req.App.Namespace, ErrNotFound)
	}
	return PreDeployResult{Succeeded: true}, nil
}

// ClusterSummary reports what was applied, not a simulated cluster.
//
// Node and capacity figures stay zero because there is no cluster to report
// on. Inventing plausible numbers here would make a disconnected install look
// healthy, which is precisely the state an operator needs to notice.
func (n *Noop) ClusterSummary(context.Context) (ClusterSummary, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	var pods int
	for _, spec := range n.apps {
		pods += int(spec.Replicas)
	}
	return ClusterSummary{Pods: pods}, nil
}

// Nodes returns nothing: an in-memory orchestrator has no machines.
func (n *Noop) Nodes(context.Context) ([]NodeInfo, error) { return nil, nil }

// Events returns nothing: there is no cluster to emit any.
func (n *Noop) Events(context.Context, int) ([]EventInfo, error) { return nil, nil }

// Logs returns nothing. There is no container to have written any, and
// inventing lines would make an empty install look like a running one.
func (n *Noop) Logs(context.Context, LogOptions) ([]LogLine, error) { return nil, nil }

// LogStream ends immediately. Without a cluster there is no container writing,
// and a stream that stayed open would hang every caller waiting for a line that
// is never coming.
func (n *Noop) LogStream(
	context.Context, LogOptions,
) (iter.Seq2[LogLine, error], error) {
	return func(func(LogLine, error) bool) {}, nil
}

// Volumes returns nothing: the engine's in-memory mode provisions no storage.
func (n *Noop) Volumes(context.Context, OwnerID) ([]VolumeInfo, error) { return nil, nil }

// Pods synthesises one entry per replica of each applied workload, so the
// dashboard has something coherent to render without a cluster.
func (n *Noop) Pods(_ context.Context, opts PodListOptions) ([]PodInfo, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	var out []PodInfo
	for _, spec := range n.apps {
		if opts.Namespace != "" && spec.Namespace != opts.Namespace {
			continue
		}
		// As the cluster's label selector does: a page tested against this
		// that forgot whose pods it asked for would otherwise pass.
		if opts.Owner != "" && spec.Owner != opts.Owner {
			continue
		}
		for i := range int(spec.Replicas) {
			out = append(out, PodInfo{
				Name:      fmt.Sprintf("%s-%d", spec.Name, i),
				Namespace: spec.Namespace,
				Phase:     "Running",
				Ready:     1,
				Total:     1,
				App:       spec.Name,
				Owner:     spec.Owner,
			})
		}
	}
	slices.SortFunc(out, func(a, b PodInfo) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// Namespaces returns the namespaces recorded so far, sorted. Test helper.
func (n *Noop) Namespaces() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Sorted(maps.Keys(n.namespaces))
}

// Apps returns the workload refs recorded so far, sorted. Test helper.
func (n *Noop) Apps() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Sorted(maps.Keys(n.apps))
}

var _ PrivateNetworker = (*Noop)(nil)

// SyncPrivateNetwork records the network asked for, for a namespace that
// exists: like the cluster, Noop never makes one for it.
func (n *Noop) SyncPrivateNetwork(_ context.Context, p PrivateNetwork) error {
	if err := p.Validate(); err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, ok := n.namespaces[p.Namespace]; !ok {
		return ErrNotFound
	}
	if n.networks == nil {
		n.networks = map[string]PrivateNetwork{}
	}
	n.networks[p.Namespace] = p
	return nil
}

// PrivateNetwork is the network last synced for a namespace.
func (n *Noop) PrivateNetwork(namespace string) (PrivateNetwork, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	p, ok := n.networks[namespace]
	return p, ok
}

// Namespace is the spec a namespace was last ensured with.
func (n *Noop) Namespace(name string) (NamespaceSpec, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	spec, ok := n.namespaces[name]
	return spec, ok
}

// Compile-time check that Noop can erase a volume.
var _ VolumeEraser = (*Noop)(nil)

// EraseVolume has no storage to delete. It refuses a volume the app it was
// last given still runs, as a cluster would refuse one a pod mounts.
func (n *Noop) EraseVolume(_ context.Context, ref Ref, volume string) (VolumeErasure, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	erasure := VolumeErasure{Claim: ref.Name + "-" + volume}
	spec, ok := n.apps[ref.String()]
	if !ok {
		return erasure, nil
	}
	for _, v := range spec.Volumes {
		if v.Name == volume {
			if spec.Replicas > 0 {
				return erasure, ErrVolumeInUse
			}
			erasure.Deleted = true
		}
	}
	return erasure, nil
}

// WaitVolumeGone has nothing to wait for.
func (n *Noop) WaitVolumeGone(context.Context, Ref, string) error { return nil }

// NodePorts returns the node ports every applied workload's public services
// would occupy. There is no cluster whose other services need reading, but a
// workload already applied here is still state a second allocation should not
// be told is free.
func (n *Noop) NodePorts(context.Context) ([]int32, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var ports []int32
	for _, spec := range n.apps {
		if spec.TCPProxyPort != 0 {
			ports = append(ports, spec.TCPProxyPort)
		}
		for _, p := range spec.PublicPorts {
			ports = append(ports, p.Port)
		}
	}
	return ports, nil
}
