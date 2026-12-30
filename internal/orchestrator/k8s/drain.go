package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/version"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"

	"github.com/codeblocktz/yacht/internal/orchestrator"
)

// Letting visitors go before the pods they are sent to.
//
// The ingress controller sends visitors straight to pods' addresses, and
// learns of a change by watching the cluster: Traefik gathers what it hears
// for up to two seconds before it routes by it. Kubernetes tells a pod to stop
// at the same moment as it tells everybody else, and most apps stop within a
// tenth of a second. For the rest of those two seconds visitors were sent to
// an address nobody had, and were answered 502, or nothing. So a pod that is
// to go carries on serving until nobody is sent to it any more.

// routeSettle is how long a change of route is given to be routed by: what
// Traefik gathers changes for, and as much again for a busy machine.
const routeSettle = 5 * time.Second

// stopGrace is how long an app has to finish once it is told to stop, which
// is Kubernetes' own default. What it spends draining is added to it, since
// Kubernetes counts both against the one limit.
const stopGrace = 30 * time.Second

// sleepActionSince is the first Kubernetes whose kubelets can hold a stopping
// pod by themselves without being set up to (KEP-3960). The other way, a
// command run in the container, needs a shell or a sleep in the image, and
// customers' images often have neither.
var sleepActionSince = version.MustParseGeneric("1.30")

// currentDeployment is the workload's Deployment as it is, nil for none yet.
func (o *Orchestrator) currentDeployment(ctx context.Context, ref orchestrator.Ref) (*appsv1.Deployment, error) {
	dep, err := o.client.AppsV1().Deployments(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("k8s: get deployment %s: %w", ref, err)
	}
	return dep, nil
}

// asksForPods is whether a Deployment, nil for none, has any pods to lose.
func asksForPods(dep *appsv1.Deployment) bool {
	return dep != nil && (dep.Spec.Replicas == nil || *dep.Spec.Replicas > 0)
}

// drains is whether a Deployment's pods go on serving for a while once they
// are told to stop.
func drains(dep *appsv1.Deployment) bool {
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Lifecycle != nil && c.Lifecycle.PreStop != nil && c.Lifecycle.PreStop.Sleep != nil {
			return true
		}
	}
	return false
}

// shouldDrain is whether the pods about to be asked for are to go on serving
// for a while once they are told to stop.
//
// It is part of the pod template, so giving it to a workload that is running
// would replace its pods. An apply is not always a deploy: a domain added, a
// registry credential changed or the install's address moved applies one app
// or every app there is, and must restart none. So it only ever comes with
// something that replaces the pods anyway, or while there are none, and until
// then a workload keeps what its pods were started with.
//
// Not for one with a volume. Its old pod has to be gone before the new one can
// start, so there is nobody to hand visitors to, and holding it would only
// make the gap longer. Nor for one with no port, which nobody is sent to.
func (o *Orchestrator) shouldDrain(
	spec orchestrator.AppSpec, cur *appsv1.Deployment, podAnnotations map[string]string,
) (bool, error) {
	if spec.Port == 0 || len(spec.Volumes) > 0 {
		return false, nil
	}
	if asksForPods(cur) && samePods(cur, podAnnotations) {
		return drains(cur), nil
	}
	// Asked each time rather than remembered: it is one small read a deploy,
	// and a cluster is upgraded underneath a dashboard that stays up. An older
	// one does not know the field, and its apps deploy as they always did.
	server, err := o.client.Discovery().ServerVersion()
	if err != nil {
		return false, fmt.Errorf("k8s: read the cluster's version: %w", err)
	}
	v, err := version.ParseGeneric(server.GitVersion)
	if err != nil {
		o.log.Warn("could not tell the cluster's version, so pods stop without waiting for visitors to leave",
			slog.String("version", server.GitVersion))
		return false, nil
	}
	return v.AtLeast(sleepActionSince), nil
}

// samePods is whether a Deployment's pods already are what these annotations
// describe, so that an apply of them replaces none.
func samePods(cur *appsv1.Deployment, podAnnotations map[string]string) bool {
	running := cur.Spec.Template.Annotations
	for _, k := range []string{
		orchestrator.AnnotationRevision, orchestrator.AnnotationSecrets, orchestrator.AnnotationReleaseID,
	} {
		if running[k] != podAnnotations[k] {
			return false
		}
	}
	return true
}

// drain has a pod's containers go on serving for routeSettle after they are
// told to stop. The kubelet does the waiting, so nothing is asked of the image.
func drain(pod *corev1ac.PodSpecApplyConfiguration) {
	for i := range pod.Containers {
		pod.Containers[i].WithLifecycle(corev1ac.Lifecycle().
			WithPreStop(corev1ac.LifecycleHandler().
				WithSleep(corev1ac.SleepAction().
					WithSeconds(int64(routeSettle / time.Second)))))
	}
	pod.WithTerminationGracePeriodSeconds(int64((routeSettle + stopGrace) / time.Second))
}

// beforeSleep waits, once a workload's route is the waker's, until nobody is
// sent to its pods any more. Pods that drain do that by themselves; those
// from before pods did, with a volume or on an older cluster are waited for
// here.
func (o *Orchestrator) beforeSleep(ctx context.Context, _ orchestrator.Ref, cur *appsv1.Deployment) error {
	if !asksForPods(cur) || drains(cur) {
		return nil
	}
	return o.pause(ctx, routeSettle)
}

// goneWithin is how long a wake waits for the pods the sleep stopped: as long
// as they drain, and as much again to finish. A wake is given a minute, and
// somebody is waiting for it.
const goneWithin = 2 * routeSettle

// beforeWake waits for the pods a sleep stopped to be gone. Usually they went
// long ago; not when a visitor comes just as the app is put to sleep. Started
// beside them, the new pod could find no room on a full machine and the wake
// be given up for it, and until the cluster has caught up, the old pods' being
// ready reads as the new one's, and the route would go back to a workload with
// nothing running.
//
// An app that takes longer to stop is not waited for: the wake goes on, as it
// would have.
func (o *Orchestrator) beforeWake(ctx context.Context, ref orchestrator.Ref, cur *appsv1.Deployment) error {
	if cur == nil || asksForPods(cur) {
		return nil
	}
	const every = 250 * time.Millisecond
	for waited := time.Duration(0); waited < goneWithin; waited += every {
		gone, err := o.podsGone(ctx, ref)
		if err != nil || gone {
			return err
		}
		if err := o.pause(ctx, every); err != nil {
			return err
		}
	}
	o.log.Info("waking an app whose pods have not all stopped", slog.String("ref", ref.String()))
	return nil
}

// podsGone is whether a workload scaled to nothing has no pod left, and its
// Deployment says so.
func (o *Orchestrator) podsGone(ctx context.Context, ref orchestrator.Ref) (bool, error) {
	dep, err := o.currentDeployment(ctx, ref)
	if err != nil {
		return false, err
	}
	if dep != nil && (dep.Status.ObservedGeneration < dep.Generation || dep.Status.Replicas > 0) {
		return false, nil
	}
	pods, err := o.client.CoreV1().Pods(ref.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(orchestrator.SelectorLabels(ref.Name)).String(),
	})
	if err != nil {
		return false, fmt.Errorf("k8s: list pods of %s: %w", ref, err)
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		// Its own, not a backup's or a build's, and not one that has finished:
		// an evicted pod stays listed and holds nothing.
		if appOf(p) == ref.Name && p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
			return false, nil
		}
	}
	return true, nil
}

// pauseFor waits, or stops waiting when ctx ends.
func pauseFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
