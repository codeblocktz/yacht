package k8s

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiversion "k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/codeblocktz/yacht/internal/orchestrator"
)

const redeployed = "22222222-2222-2222-2222-222222222222"

func serverIs(client *fake.Clientset, version string) {
	client.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &apiversion.Info{GitVersion: version}
}

func applied(t *testing.T, o *Orchestrator, client *fake.Clientset, spec orchestrator.AppSpec) *appsv1.Deployment {
	t.Helper()
	if err := o.ApplyApp(context.Background(), spec); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}
	dep, err := client.AppsV1().Deployments(spec.Namespace).Get(context.Background(), spec.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return dep
}

func TestPodsServeOnWhileVisitorsLeave(t *testing.T) {
	for name, c := range map[string]struct {
		server string
		change func(*orchestrator.AppSpec)
		want   bool
	}{
		"today's K3s":           {"v1.36.2+k3s1", nil, true},
		"the first that can":    {"v1.30.0", nil, true},
		"one that cannot":       {"v1.29.15+k3s1", nil, false},
		"one that will not say": {"unknown", nil, false},
		"no port":               {"v1.36.2+k3s1", func(s *orchestrator.AppSpec) { s.Port = 0 }, false},
		"a volume, which the next pod waits for": {"v1.36.2+k3s1", func(s *orchestrator.AppSpec) {
			s.Replicas = 1
			s.Volumes = []orchestrator.VolumeSpec{{Name: "data", MountPath: "/data", SizeBytes: 1 << 30}}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			o, client := testOrchestrator(t)
			serverIs(client, c.server)
			spec := testSpec()
			if c.change != nil {
				c.change(&spec)
			}
			dep := applied(t, o, client, spec)
			if got := drains(dep); got != c.want {
				t.Fatalf("pods drain: %v, want %v", got, c.want)
			}
			grace := dep.Spec.Template.Spec.TerminationGracePeriodSeconds
			if !c.want {
				if grace != nil {
					t.Errorf("pods that do not drain were given %ds to stop, not Kubernetes' own", *grace)
				}
				return
			}
			// Kubernetes counts the drain against the time the app has to stop.
			slept := dep.Spec.Template.Spec.Containers[0].Lifecycle.PreStop.Sleep.Seconds
			if grace == nil || *grace-slept != 30 {
				t.Errorf("draining for %ds of %v leaves the app less than the 30s it had to stop", slept, grace)
			}
		})
	}
}

// The upgrade: a workload an older engine started is applied again for a
// domain, a credential, a scale or a sleep, and its pods must be left alone.
// Only what replaces them anyway may change the template.
func TestDrainingRestartsNobody(t *testing.T) {
	const old, now = "v1.29.0", "v1.36.2+k3s1"
	for name, c := range map[string]struct {
		change func(*orchestrator.AppSpec)
		want   bool
	}{
		"applied again":    {func(*orchestrator.AppSpec) {}, false},
		"a domain":         {func(s *orchestrator.AppSpec) { s.ConfigVersion++; s.Hosts = []string{"a.example.com"} }, false},
		"a credential":     {func(s *orchestrator.AppSpec) { s.ConfigVersion++; s.RegistryAuth = []byte("{}") }, false},
		"scaled":           {func(s *orchestrator.AppSpec) { s.ConfigVersion++; s.ReleaseID = redeployed; s.Replicas = 5 }, false},
		"put to sleep":     {func(s *orchestrator.AppSpec) { *s = sleepingSpec(); s.ConfigVersion = 8 }, false},
		"deployed again":   {func(s *orchestrator.AppSpec) { s.ReleaseID = redeployed }, true},
		"a new image":      {func(s *orchestrator.AppSpec) { s.Image = "ghcr.io/example/web:v2" }, true},
		"a secret's value": {func(s *orchestrator.AppSpec) { s.Secrets = map[string]string{"A": "2"} }, true},
	} {
		t.Run(name, func(t *testing.T) {
			o, client := testOrchestrator(t)
			serverIs(client, old)
			spec := testSpec()
			before := applied(t, o, client, spec)

			serverIs(client, now)
			c.change(&spec)
			after := applied(t, o, client, spec)
			if got := drains(after); got != c.want {
				t.Errorf("pods drain: %v, want %v", got, c.want)
			}
			if same := reflect.DeepEqual(before.Spec.Template, after.Spec.Template); same == c.want {
				t.Errorf("pod template unchanged: %v, want %v", same, !c.want)
			}
		})
	}

	t.Run("and none loses it", func(t *testing.T) {
		o, client := testOrchestrator(t)
		serverIs(client, now)
		spec := testSpec()
		before := applied(t, o, client, spec)
		spec.ConfigVersion++
		if after := applied(t, o, client, spec); !reflect.DeepEqual(before.Spec.Template, after.Spec.Template) {
			t.Error("applying it again changed the pods of an app that drains")
		}
	})

	// With no pods there is nobody to restart, so a wake need not wait for a
	// deploy.
	t.Run("a wake brings it", func(t *testing.T) {
		o, client := testOrchestrator(t)
		serverIs(client, old)
		applied(t, o, client, testSpec())
		applied(t, o, client, sleepingSpec())
		serverIs(client, now)
		waking := sleepingSpec()
		waking.Replicas = 2
		woken := applied(t, o, client, waking)
		if !drains(woken) {
			t.Error("an app woken by the new engine does not drain")
		}
		awake := testSpec()
		awake.Hosts = waking.Hosts
		if after := applied(t, o, client, awake); !reflect.DeepEqual(woken.Spec.Template, after.Spec.Template) {
			t.Error("finishing the wake changed the pods it had just started")
		}
	})
}

// routeAndPods is the app as it stood at one moment.
type routeAndPods struct {
	backend  string
	replicas int32
}

func standing(t *testing.T, client *fake.Clientset) routeAndPods {
	t.Helper()
	ctx := context.Background()
	ing, err := client.NetworkingV1().Ingresses("yacht-demo").Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := client.AppsV1().Deployments("yacht-demo").Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return routeAndPods{ing.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Name, *dep.Spec.Replicas}
}

func TestSleepWaitsForTheRouteBeforeThePodsGo(t *testing.T) {
	for name, c := range map[string]struct {
		server string
		waits  []time.Duration
	}{
		"pods that stop at once":       {"v1.29.0", []time.Duration{routeSettle}},
		"pods that wait by themselves": {"v1.36.2+k3s1", nil},
	} {
		t.Run(name, func(t *testing.T) {
			o, client := testOrchestrator(t)
			serverIs(client, c.server)
			awake := testSpec()
			awake.Hosts = []string{"web.apps.example.com"}
			applied(t, o, client, awake)

			var waits []time.Duration
			o.pause = func(_ context.Context, d time.Duration) error {
				waits = append(waits, d)
				if got := standing(t, client); got != (routeAndPods{"web-waker", 2}) {
					t.Errorf("while the route settles the app is %+v; want it at the waker and both pods up", got)
				}
				return nil
			}
			applied(t, o, client, sleepingSpec())
			if !slices.Equal(waits, c.waits) {
				t.Errorf("waited %v, want %v", waits, c.waits)
			}
			if got := standing(t, client); got != (routeAndPods{"web-waker", 0}) {
				t.Errorf("asleep, the app is %+v", got)
			}
			// Woken, its pods are starting and its route has not moved: applied
			// again, it is not waited for as if it were going to sleep.
			waking := sleepingSpec()
			waking.Replicas = 2
			o.pause = func(context.Context, time.Duration) error {
				t.Error("a wake waited, with nothing to wait for")
				return nil
			}
			applied(t, o, client, waking)
			applied(t, o, client, waking)
			o.pause = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
			applied(t, o, client, sleepingSpec())
			// Asleep already: nothing is running that could be sent anybody.
			waits = nil
			applied(t, o, client, sleepingSpec())
			if len(waits) > 0 {
				t.Errorf("applying an app already asleep waited %v", waits)
			}
		})
	}
}

// Cut short, a sleep leaves the pods up and itself unfinished, for the
// reconciler to do again.
func TestASleepCutShortLeavesTheAppUp(t *testing.T) {
	o, client := testOrchestrator(t)
	awake := testSpec()
	awake.Hosts = []string{"web.apps.example.com"}
	applied(t, o, client, awake)
	o.pause = func(context.Context, time.Duration) error { return context.Canceled }

	asleep := sleepingSpec()
	asleep.ConfigVersion = 8
	if err := o.ApplyApp(context.Background(), asleep); !errors.Is(err, context.Canceled) {
		t.Fatalf("ApplyApp = %v, want it cut short", err)
	}
	if got := standing(t, client); got.replicas != 2 {
		t.Errorf("the pods went, and nobody waited for the route: %+v", got)
	}
	status, err := o.AppStatus(context.Background(), asleep.Ref)
	if err != nil || status.ConfigVersion == asleep.ConfigVersion {
		t.Errorf("status = %+v, %v: a sleep cut short reads as done", status, err)
	}
}

func TestAWakeWaitsForThePodsTheSleepStopped(t *testing.T) {
	ctx := context.Background()
	setUp := func(t *testing.T) (*Orchestrator, *fake.Clientset, orchestrator.AppSpec) {
		o, client := testOrchestrator(t)
		applied(t, o, client, sleepingSpec())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "web-old", Namespace: "yacht-demo", Labels: orchestrator.ObjectLabels(testSpec().Ref),
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "web-1"}},
		}}
		if _, err := client.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		waking := sleepingSpec()
		waking.Replicas = 2
		return o, client, waking
	}

	t.Run("until they are gone", func(t *testing.T) {
		o, client, waking := setUp(t)
		waits := 0
		o.pause = func(context.Context, time.Duration) error {
			if got := standing(t, client); got.replicas != 0 {
				t.Errorf("pods were asked for beside the ones still stopping: %+v", got)
			}
			if waits++; waits == 3 {
				return client.CoreV1().Pods("yacht-demo").Delete(ctx, "web-old", metav1.DeleteOptions{})
			}
			return nil
		}
		applied(t, o, client, waking)
		if got := standing(t, client); waits != 3 || got != (routeAndPods{"web-waker", 2}) {
			t.Errorf("after %d waits the app is %+v", waits, got)
		}
	})

	t.Run("but not for ever", func(t *testing.T) {
		o, client, waking := setUp(t)
		var waited time.Duration
		o.pause = func(_ context.Context, d time.Duration) error { waited += d; return nil }
		applied(t, o, client, waking)
		if got := standing(t, client); waited != goneWithin || got.replicas != 2 {
			t.Errorf("after %s the app is %+v; want it started after %s", waited, got, goneWithin)
		}
	})

	// The Deployment's count of ready pods is what says a wake worked, so one
	// the cluster has not brought up to date is not to be believed.
	t.Run("until the cluster has caught up", func(t *testing.T) {
		o, client, waking := setUp(t)
		if err := client.CoreV1().Pods("yacht-demo").Delete(ctx, "web-old", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		settle := func(replicas int32) {
			dep, err := client.AppsV1().Deployments("yacht-demo").Get(ctx, "web", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			dep.Status.Replicas, dep.Status.ReadyReplicas = replicas, replicas
			if _, err := client.AppsV1().Deployments("yacht-demo").UpdateStatus(ctx, dep, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		settle(1)
		waits := 0
		o.pause = func(context.Context, time.Duration) error { waits++; settle(0); return nil }
		applied(t, o, client, waking)
		if waits != 1 {
			t.Errorf("waited %d times, want once", waits)
		}
	})
}

func TestPauseEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := pauseFor(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("pauseFor = %v", err)
	}
	if err := pauseFor(context.Background(), time.Millisecond); err != nil {
		t.Errorf("pauseFor = %v", err)
	}
}
