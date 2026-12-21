package k8s

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/codeblocktz/yacht/internal/orchestrator"
)

// The public ports Service carries every port with the same number in all
// three places, because the application has already told its peers that
// number: rewriting any of them would make the advertised address wrong.
func TestApplyAppMakesThePublicPortsService(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)
	spec := testSpec()
	spec.PublicPorts = []orchestrator.PublicPort{
		{Protocol: orchestrator.PublicPortUDP, Port: 30100},
		{Protocol: orchestrator.PublicPortUDP, Port: 30101},
		{Protocol: orchestrator.PublicPortTCP, Port: 30101},
	}

	if err := o.ApplyApp(ctx, spec); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}
	svc, err := client.CoreV1().Services(spec.Namespace).Get(ctx, "web-public-ports", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get public ports: %v", err)
	}
	if svc.Spec.Type != corev1.ServiceTypeNodePort {
		t.Fatalf("public ports type = %q, want NodePort", svc.Spec.Type)
	}
	if svc.Spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyLocal {
		t.Errorf("externalTrafficPolicy = %q, want Local so media is not source-NATed",
			svc.Spec.ExternalTrafficPolicy)
	}
	if svc.Spec.Selector[orchestrator.LabelApp] != "web" {
		t.Errorf("public ports select %v, want the app's pods", svc.Spec.Selector)
	}
	if len(svc.Spec.Ports) != 3 {
		t.Fatalf("public ports = %+v, want three service ports", svc.Spec.Ports)
	}
	byName := map[string]corev1.ServicePort{}
	for _, p := range svc.Spec.Ports {
		byName[p.Name] = p
		if p.NodePort != p.Port || p.TargetPort.IntVal != p.Port {
			t.Errorf("%s: nodePort %d, port %d, target %d — the three must be one number",
				p.Name, p.NodePort, p.Port, p.TargetPort.IntVal)
		}
	}
	for _, want := range []struct {
		name     string
		protocol corev1.Protocol
	}{
		{"udp-30100", corev1.ProtocolUDP},
		{"udp-30101", corev1.ProtocolUDP},
		{"tcp-30101", corev1.ProtocolTCP},
	} {
		p, ok := byName[want.name]
		if !ok {
			t.Errorf("no service port named %q", want.name)
			continue
		}
		if p.Protocol != want.protocol {
			t.Errorf("%s protocol = %q, want %q", want.name, p.Protocol, want.protocol)
		}
	}

	// The policy lets the whole internet through to exactly those ports, in
	// those protocols — never a span wider than what was asked for.
	pol, err := client.NetworkingV1().NetworkPolicies(spec.Namespace).Get(ctx, "web-public-ports", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get public ports policy: %v", err)
	}
	if len(pol.Spec.Ingress) != 1 || len(pol.Spec.Ingress[0].Ports) != 3 {
		t.Fatalf("public ports policy = %+v, want one rule of three ports", pol.Spec)
	}
	if len(pol.Spec.Ingress[0].From) != 2 ||
		pol.Spec.Ingress[0].From[0].IPBlock.CIDR != "0.0.0.0/0" ||
		pol.Spec.Ingress[0].From[1].IPBlock.CIDR != "::/0" {
		t.Errorf("policy from = %+v, want the whole internet, v4 and v6", pol.Spec.Ingress[0].From)
	}
	seen := map[string]bool{}
	for _, p := range pol.Spec.Ingress[0].Ports {
		seen[string(*p.Protocol)+"/"+p.Port.String()] = true
	}
	for _, want := range []string{"UDP/30100", "UDP/30101", "TCP/30101"} {
		if !seen[want] {
			t.Errorf("policy does not open %s; opens %v", want, seen)
		}
	}

	// None of it is in the pod template: adding or removing a range must not
	// roll the pods carrying live media.
	dep, err := client.AppsV1().Deployments(spec.Namespace).Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	for _, c := range dep.Spec.Template.Spec.Containers {
		for _, p := range c.Ports {
			if p.ContainerPort == 30100 || p.ContainerPort == 30101 {
				t.Errorf("container %s publishes %d — a public port in the pod template restarts pods on every change",
					c.Name, p.ContainerPort)
			}
		}
	}

	// Emptied, both go.
	spec.PublicPorts = nil
	if err := o.ApplyApp(ctx, spec); err != nil {
		t.Fatalf("ApplyApp without public ports: %v", err)
	}
	if _, err := client.CoreV1().Services(spec.Namespace).Get(ctx, "web-public-ports", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the Service outlived its last port: %v", err)
	}
	if _, err := client.NetworkingV1().NetworkPolicies(spec.Namespace).Get(ctx, "web-public-ports", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the policy outlived the Service: %v", err)
	}
}

func TestDeleteAppRemovesThePublicPorts(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)
	spec := testSpec()
	spec.PublicPorts = []orchestrator.PublicPort{{Protocol: orchestrator.PublicPortUDP, Port: 30110}}
	if err := o.ApplyApp(ctx, spec); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}
	if err := o.DeleteApp(ctx, spec.Ref); err != nil {
		t.Fatalf("DeleteApp: %v", err)
	}
	if _, err := client.CoreV1().Services(spec.Namespace).Get(ctx, "web-public-ports", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the Service outlived its app: %v", err)
	}
	if _, err := client.NetworkingV1().NetworkPolicies(spec.Namespace).Get(ctx, "web-public-ports", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the policy outlived its app: %v", err)
	}
}

// A worker with no HTTP port is exactly what media ingestion looks like:
// nothing else of the app's exists to reach it by, and the Service must still
// be made.
func TestPublicPortsOnAWorkerWithoutAPort(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)
	spec := testSpec()
	spec.Port = 0
	spec.PublicPorts = []orchestrator.PublicPort{{Protocol: orchestrator.PublicPortUDP, Port: 30120}}
	if err := spec.Validate(); err != nil {
		t.Fatalf("a worker with public ports must validate: %v", err)
	}
	if err := o.ApplyApp(ctx, spec); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}
	if _, err := client.CoreV1().Services(spec.Namespace).Get(ctx, "web-public-ports", metav1.GetOptions{}); err != nil {
		t.Errorf("a worker's public ports were not made: %v", err)
	}
}

// The two kinds of public Service are neighbours, not alternatives: an app
// may answer a database protocol through the proxy and media through its
// public ports, and each keeps its own policy.
func TestPublicPortsCoexistWithTheTCPProxy(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)
	spec := testSpec()
	spec.TCPProxyPort = 30042
	spec.PublicPorts = []orchestrator.PublicPort{{Protocol: orchestrator.PublicPortUDP, Port: 30130}}
	if err := o.ApplyApp(ctx, spec); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}
	for _, name := range []string{"web-tcp-proxy", "web-public-ports"} {
		if _, err := client.CoreV1().Services(spec.Namespace).Get(ctx, name, metav1.GetOptions{}); err != nil {
			t.Errorf("%s missing beside the other: %v", name, err)
		}
		if _, err := client.NetworkingV1().NetworkPolicies(spec.Namespace).Get(ctx, name, metav1.GetOptions{}); err != nil {
			t.Errorf("%s policy missing beside the other: %v", name, err)
		}
	}

	// Removing one leaves the other standing.
	spec.TCPProxyPort = 0
	if err := o.ApplyApp(ctx, spec); err != nil {
		t.Fatalf("ApplyApp without the proxy: %v", err)
	}
	if _, err := client.CoreV1().Services(spec.Namespace).Get(ctx, "web-public-ports", metav1.GetOptions{}); err != nil {
		t.Errorf("the public ports went with the proxy: %v", err)
	}
}

// Like the proxy's, the policy is an exception to isolation and follows it:
// gone while isolation is off — where it would be the only policy selecting
// the pods, shutting out everything but the ports it names — and back when
// isolation returns, for apps that have both kinds of Service and either.
func TestThePublicPortsPolicyFollowsIsolation(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)
	spec := testSpec()
	spec.TCPProxyPort = 30046
	spec.PublicPorts = []orchestrator.PublicPort{
		{Protocol: orchestrator.PublicPortUDP, Port: 30140},
		{Protocol: orchestrator.PublicPortTCP, Port: 30140},
	}
	if err := o.EnsureNamespace(ctx, orchestrator.NamespaceSpec{Owner: spec.Owner, Name: spec.Namespace}); err != nil {
		t.Fatalf("EnsureNamespace: %v", err)
	}
	if err := o.ApplyApp(ctx, spec); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}

	if err := o.SetIsolation(ctx, orchestrator.Isolation{Mode: orchestrator.IsolationOff}); err != nil {
		t.Fatalf("SetIsolation off: %v", err)
	}
	for _, name := range []string{"web-tcp-proxy", "web-public-ports"} {
		if _, err := client.NetworkingV1().NetworkPolicies(spec.Namespace).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("%s policy stayed with isolation off: %v", name, err)
		}
	}

	if err := o.SetIsolation(ctx, orchestrator.Isolation{}); err != nil {
		t.Fatalf("SetIsolation team: %v", err)
	}
	pol, err := client.NetworkingV1().NetworkPolicies(spec.Namespace).Get(ctx, "web-public-ports", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the public ports policy did not come back with isolation: %v", err)
	}
	if len(pol.Spec.Ingress) != 1 || len(pol.Spec.Ingress[0].Ports) != 2 {
		t.Errorf("restored policy = %+v, want both ports back", pol.Spec)
	}
	if _, err := client.NetworkingV1().NetworkPolicies(spec.Namespace).Get(ctx, "web-tcp-proxy", metav1.GetOptions{}); err != nil {
		t.Errorf("the proxy's policy did not come back beside it: %v", err)
	}
}

func TestPublicPortsValidate(t *testing.T) {
	spec := testSpec()
	spec.PublicPorts = []orchestrator.PublicPort{
		{Protocol: orchestrator.PublicPortUDP, Port: 30150},
		{Protocol: orchestrator.PublicPortUDP, Port: 30150},
	}
	if err := spec.Validate(); err == nil {
		t.Error("the same port twice in one protocol validated")
	}

	// Once in each protocol is two different sockets, and legal.
	spec.PublicPorts = []orchestrator.PublicPort{
		{Protocol: orchestrator.PublicPortUDP, Port: 30150},
		{Protocol: orchestrator.PublicPortTCP, Port: 30150},
	}
	if err := spec.Validate(); err != nil {
		t.Errorf("one number in both protocols refused: %v", err)
	}

	spec.PublicPorts = []orchestrator.PublicPort{{Protocol: orchestrator.PublicPortUDP, Port: 0}}
	if err := spec.Validate(); err == nil {
		t.Error("port zero validated")
	}
	spec.PublicPorts = []orchestrator.PublicPort{{Protocol: orchestrator.PublicPortUDP, Port: 70000}}
	if err := spec.Validate(); err == nil {
		t.Error("a port past 65535 validated")
	}
	spec.PublicPorts = []orchestrator.PublicPort{{Protocol: "sctp", Port: 30150}}
	if err := spec.Validate(); err == nil {
		t.Error("a protocol that is neither tcp nor udp validated")
	}

	// A scheduled workload is not running between runs: nothing would answer.
	spec = testSpec()
	spec.Schedule = "*/5 * * * *"
	spec.PublicPorts = []orchestrator.PublicPort{{Protocol: orchestrator.PublicPortUDP, Port: 30150}}
	if err := spec.Validate(); err == nil {
		t.Error("public ports on a scheduled workload validated")
	}
}

// NodePorts is the whole cluster's answer, not only Yacht's rows: a port an
// ingress controller holds must be seen, so allocation never hands out a
// number the cluster would refuse after the row was written.
func TestNodePortsListsEveryServiceInTheCluster(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)

	somebody := corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "ingress", Namespace: "kube-system"},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{{Port: 443, NodePort: 30443}},
		},
	}
	if _, err := client.CoreV1().Services("kube-system").Create(ctx, &somebody, metav1.CreateOptions{}); err != nil {
		t.Fatalf("plant an ingress Service: %v", err)
	}
	// A ClusterIP Service has no node port and must not be read as holding one.
	internal := corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "internal", Namespace: "yacht-demo"},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
	}
	if _, err := client.CoreV1().Services("yacht-demo").Create(ctx, &internal, metav1.CreateOptions{}); err != nil {
		t.Fatalf("plant a ClusterIP Service: %v", err)
	}

	ports, err := o.NodePorts(ctx)
	if err != nil {
		t.Fatalf("NodePorts: %v", err)
	}
	var found bool
	for _, p := range ports {
		if p == 30443 {
			found = true
		}
		if p == 80 {
			t.Error("a ClusterIP service port read as a node port")
		}
	}
	if !found {
		t.Errorf("the ingress's node port 30443 missing from %v", ports)
	}
}

// A load balancer that keeps the caller's address holds a health check port
// among the node ports without listing it with its others. One handed to an
// app would be refused by the cluster after the row was written.
func TestNodePortsCountsHealthCheckPorts(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)
	if _, err := client.CoreV1().Services("ingress").Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "ingress"},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeLoadBalancer, HealthCheckNodePort: 30500,
			ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyLocal,
			Ports:                 []corev1.ServicePort{{Port: 443, NodePort: 31443}},
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := o.NodePorts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []int32{30500, 31443} {
		if !slices.Contains(got, want) {
			t.Errorf("node ports = %v, missing %d", got, want)
		}
	}
}
