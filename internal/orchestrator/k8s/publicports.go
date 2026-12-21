package k8s

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"
	networkingv1ac "k8s.io/client-go/applyconfigurations/networking/v1"

	"github.com/codeblocktz/yacht/internal/orchestrator"
)

// Public ports are one NodePort Service beside the app's own.
//
// Each port's number is the same in three places because the application
// advertises it to its peers: the number they dial, the Service port and the
// container port. Rewriting it, as the TCP proxy does, would make the address
// the application just told its peer about wrong. The pod template knows none
// of them: a media range comes and goes while the process — and the calls it
// is carrying — stays up.

// publicPortsName is the Service, and the policy that lets the outside world
// through to it.
func publicPortsName(app string) string { return app + "-public-ports" }

// applyPublicPorts makes the public ports Service, or removes it when the
// spec has none.
func (o *Orchestrator) applyPublicPorts(ctx context.Context, spec orchestrator.AppSpec) error {
	if len(spec.PublicPorts) == 0 {
		return o.deletePublicPorts(ctx, spec.Ref)
	}
	ports := make([]*corev1ac.ServicePortApplyConfiguration, 0, len(spec.PublicPorts))
	for _, p := range spec.PublicPorts {
		protocol := corev1.ProtocolTCP
		if p.Protocol == orchestrator.PublicPortUDP {
			protocol = corev1.ProtocolUDP
		}
		// Service port names must be DNS labels of at most 15 characters.
		// "udp-30100" is nine, unique even where TCP and UDP share a number.
		ports = append(ports, corev1ac.ServicePort().
			WithName(fmt.Sprintf("%s-%d", p.Protocol, p.Port)).
			WithProtocol(protocol).
			WithPort(p.Port).
			WithTargetPort(intstr.FromInt32(p.Port)).
			WithNodePort(p.Port))
	}
	svc := corev1ac.Service(publicPortsName(spec.Name), spec.Namespace).
		WithLabels(orchestrator.ObjectLabels(spec.Ref)).
		WithSpec(corev1ac.ServiceSpec().
			WithType(corev1.ServiceTypeNodePort).
			// Local, not Cluster: the pod must see the caller's real address,
			// and media must not be source-NATed. The consequence is deliberate
			// and narrow: only a machine running one of the app's pods answers.
			WithExternalTrafficPolicy(corev1.ServiceExternalTrafficPolicyLocal).
			WithSelector(orchestrator.SelectorLabels(spec.Name)).
			WithPorts(ports...))
	if _, err := o.client.CoreV1().Services(spec.Namespace).
		Apply(ctx, svc, applyOpts()); err != nil {
		return fmt.Errorf("k8s: apply public ports %s: %w", spec.Ref, err)
	}
	// Under the same lock as the namespace's own policy, so a change of
	// isolation mode running beside this cannot leave the two disagreeing.
	o.isolating.RLock()
	defer o.isolating.RUnlock()
	return o.applyPublicPortsPolicy(ctx, o.Isolation(), spec)
}

// applyPublicPortsPolicy lets connections and datagrams from anywhere reach
// exactly the public ports, for the reason the TCP proxy's policy does. One
// entry per port and protocol rather than a range: the rows are what the
// cluster was asked to open, and a wider span would admit ports nobody chose.
func (o *Orchestrator) applyPublicPortsPolicy(
	ctx context.Context, iso orchestrator.Isolation, spec orchestrator.AppSpec,
) error {
	// No ports is no policy rather than a policy with an empty port list:
	// that is NetworkPolicy for "every port", the opposite of what none means.
	if iso.Mode == orchestrator.IsolationOff || len(spec.PublicPorts) == 0 {
		return o.deletePublicPortsPolicy(ctx, spec.Ref)
	}
	ports := make([]*networkingv1ac.NetworkPolicyPortApplyConfiguration, 0, len(spec.PublicPorts))
	for _, p := range spec.PublicPorts {
		protocol := corev1.ProtocolTCP
		if p.Protocol == orchestrator.PublicPortUDP {
			protocol = corev1.ProtocolUDP
		}
		port := intstr.FromInt32(p.Port)
		ports = append(ports, networkingv1ac.NetworkPolicyPort().
			WithProtocol(protocol).WithPort(port))
	}
	pol := networkingv1ac.NetworkPolicy(publicPortsName(spec.Name), spec.Namespace).
		WithLabels(orchestrator.ObjectLabels(spec.Ref)).
		WithSpec(networkingv1ac.NetworkPolicySpec().
			WithPodSelector(metav1ac.LabelSelector().
				WithMatchLabels(orchestrator.SelectorLabels(spec.Name))).
			WithPolicyTypes(networkingv1.PolicyTypeIngress).
			WithIngress(networkingv1ac.NetworkPolicyIngressRule().
				WithFrom(
					networkingv1ac.NetworkPolicyPeer().WithIPBlock(networkingv1ac.IPBlock().WithCIDR("0.0.0.0/0")),
					networkingv1ac.NetworkPolicyPeer().WithIPBlock(networkingv1ac.IPBlock().WithCIDR("::/0"))).
				WithPorts(ports...)))
	if _, err := o.client.NetworkingV1().NetworkPolicies(spec.Namespace).
		Apply(ctx, pol, applyOpts()); err != nil {
		return fmt.Errorf("k8s: apply public ports policy %s: %w", spec.Ref, err)
	}
	return nil
}

// deletePublicPorts removes an app's public ports Service and the policy that
// let it through, tolerating either's absence.
func (o *Orchestrator) deletePublicPorts(ctx context.Context, ref orchestrator.Ref) error {
	err := o.client.CoreV1().Services(ref.Namespace).
		Delete(ctx, publicPortsName(ref.Name), metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("k8s: delete public ports %s: %w", ref, err)
	}
	return o.deletePublicPortsPolicy(ctx, ref)
}

func (o *Orchestrator) deletePublicPortsPolicy(ctx context.Context, ref orchestrator.Ref) error {
	err := o.client.NetworkingV1().NetworkPolicies(ref.Namespace).
		Delete(ctx, publicPortsName(ref.Name), metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("k8s: delete public ports policy %s: %w", ref, err)
	}
	return nil
}

// NodePorts lists every node port any Service in the cluster holds, whatever
// namespace or controller it belongs to. Allocation needs the whole cluster's
// answer, not only Yacht's rows: an ingress controller may already hold one,
// and Kubernetes would refuse the Service after the row had been written.
func (o *Orchestrator) NodePorts(ctx context.Context) ([]int32, error) {
	list, err := o.client.CoreV1().Services(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("k8s: list service node ports: %w", err)
	}
	var ports []int32
	for _, svc := range list.Items {
		// A LoadBalancer Service that keeps the caller's address holds one
		// more, for its health check, drawn from the same numbers and listed
		// apart from its ports.
		if p := svc.Spec.HealthCheckNodePort; p != 0 {
			ports = append(ports, p)
		}
		for _, p := range svc.Spec.Ports {
			if p.NodePort != 0 {
				ports = append(ports, p.NodePort)
			}
		}
	}
	return ports, nil
}
