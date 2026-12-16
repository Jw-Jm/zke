package egresssync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sort"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	PolicyAnnotationManaged   = "yce.io/model-egress-policy"
	PolicyAnnotationRelease   = "yce.io/model-egress-release"
	PolicyAnnotationNamespace = "yce.io/model-egress-namespace"
	PolicyManagedValue        = "true"
	selectorAppName           = "yce-server"
	maxConflictRetries        = 3
)

type Reconciler struct {
	config Config
	store  PolicyStore
	logger *slog.Logger
}

func NewReconciler(config Config, store PolicyStore, logger *slog.Logger) *Reconciler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Reconciler{config: config, store: store, logger: logger}
}

// Apply makes the dedicated policy reflect exactly the resolved addresses and
// target port, or no dynamic egress when addresses is empty. It validates
// ownership, selector, policy type, existing managed rule shape and
// resourceVersion conflicts before writing; unchanged rules cause no API
// write. A missing policy or foreign-owned policy is an error, never a create
// or overwrite.
func (reconciler *Reconciler) Apply(
	ctx context.Context,
	host string,
	port int,
	addresses []netip.Addr,
) (bool, error) {
	desired, err := desiredEgress(addresses, port)
	if err != nil {
		return false, err
	}
	if len(addresses) > 0 {
		if port < 1 || port > 65535 {
			return false, errors.New("model egress target port is invalid")
		}
		if _, allowed := reconciler.config.AllowedPorts[port]; !allowed {
			return false, errors.New("model egress target port is not approved")
		}
	}
	for attempt := 0; attempt < maxConflictRetries; attempt++ {
		current, err := reconciler.store.Get(
			ctx, reconciler.config.PolicyNamespace, reconciler.config.PolicyName,
		)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return false, fmt.Errorf(
					"managed model egress policy %s/%s is missing; Helm must recreate it before synchronization can resume",
					reconciler.config.PolicyNamespace, reconciler.config.PolicyName,
				)
			}
			return false, fmt.Errorf("read managed model egress policy: %w", err)
		}
		if err := reconciler.validateOwnedPolicy(current); err != nil {
			return false, err
		}
		if egressEqual(current.Spec.Egress, desired) {
			return false, nil
		}
		updated := current.DeepCopy()
		updated.Spec.Egress = desired
		// ResourceVersion from the GET is preserved, so a concurrent writer
		// causes a conflict we re-read and re-validate instead of overwriting.
		if _, err := reconciler.store.Update(ctx, updated); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			return false, fmt.Errorf("update managed model egress policy: %w", err)
		}
		reconciler.logger.Info(
			"updated managed model egress policy",
			slog.String("policy_namespace", reconciler.config.PolicyNamespace),
			slog.String("policy_name", reconciler.config.PolicyName),
			slog.String("target_host", host),
			slog.Int("target_port", port),
			slog.Int("address_count", len(addresses)),
		)
		return true, nil
	}
	return false, errors.New("managed model egress policy update kept conflicting with another writer")
}

func (reconciler *Reconciler) validateOwnedPolicy(policy *networkingv1.NetworkPolicy) error {
	if policy == nil {
		return errors.New("managed model egress policy is empty")
	}
	if policy.Name != reconciler.config.PolicyName ||
		policy.Namespace != reconciler.config.PolicyNamespace {
		return errors.New("model egress policy identity does not match the configured resource")
	}
	expectAnnotation := func(key, want string) error {
		if policy.Annotations[key] != want {
			return fmt.Errorf("model egress policy is not owned by this release (annotation %s)", key)
		}
		return nil
	}
	if err := expectAnnotation(PolicyAnnotationManaged, PolicyManagedValue); err != nil {
		return err
	}
	if err := expectAnnotation(PolicyAnnotationRelease, reconciler.config.PolicyRelease); err != nil {
		return err
	}
	if err := expectAnnotation(PolicyAnnotationNamespace, reconciler.config.PolicyNamespace); err != nil {
		return err
	}
	if policy.Labels["app.kubernetes.io/name"] != selectorAppName ||
		policy.Labels["app.kubernetes.io/instance"] != reconciler.config.PolicyRelease {
		return errors.New("model egress policy labels do not identify this release Server policy")
	}
	if len(policy.Spec.PodSelector.MatchExpressions) != 0 {
		return errors.New("model egress policy selector must not contain match expressions")
	}
	expectedSelector := map[string]string{
		"app.kubernetes.io/name":     selectorAppName,
		"app.kubernetes.io/instance": reconciler.config.PolicyRelease,
	}
	if len(policy.Spec.PodSelector.MatchLabels) != len(expectedSelector) {
		return errors.New("model egress policy selector does not select only this release Server")
	}
	for key, want := range expectedSelector {
		if policy.Spec.PodSelector.MatchLabels[key] != want {
			return errors.New("model egress policy selector does not select only this release Server")
		}
	}
	if len(policy.Spec.PolicyTypes) != 1 || policy.Spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress {
		return errors.New("model egress policy must be an Egress-only policy")
	}
	if len(policy.Spec.Ingress) != 0 {
		return errors.New("model egress policy must not carry ingress rules")
	}
	if len(policy.Spec.Egress) > 1 {
		return errors.New("model egress policy contains unexpected additional egress rules")
	}
	if len(policy.Spec.Egress) == 1 && !isManagedEgressRule(policy.Spec.Egress[0]) {
		return errors.New("model egress policy contains an unexpected egress rule")
	}
	return nil
}

func isManagedEgressRule(rule networkingv1.NetworkPolicyEgressRule) bool {
	if len(rule.To) == 0 || len(rule.Ports) != 1 {
		return false
	}
	port := rule.Ports[0]
	if port.Protocol == nil || *port.Protocol != "TCP" ||
		port.Port == nil || port.Port.Type != intstr.Int ||
		port.Port.IntVal < 1 || port.Port.IntVal > 65535 ||
		port.EndPort != nil {
		return false
	}
	for _, peer := range rule.To {
		if peer.IPBlock == nil || len(peer.IPBlock.Except) != 0 {
			return false
		}
		prefix, err := netip.ParsePrefix(peer.IPBlock.CIDR)
		if err != nil || prefix != prefix.Masked() {
			return false
		}
		if prefix.Addr().Is4() && prefix.Bits() != 32 {
			return false
		}
		if prefix.Addr().Is6() && prefix.Bits() != 128 {
			return false
		}
	}
	return true
}

func desiredEgress(addresses []netip.Addr, port int) ([]networkingv1.NetworkPolicyEgressRule, error) {
	if len(addresses) == 0 {
		return nil, nil
	}
	normalized := make([]netip.Addr, 0, len(addresses))
	seen := make(map[netip.Addr]struct{}, len(addresses))
	for _, raw := range addresses {
		if !raw.IsValid() || raw.Zone() != "" {
			return nil, errors.New("resolved address is invalid")
		}
		address := raw.Unmap()
		if _, exists := seen[address]; exists {
			continue
		}
		seen[address] = struct{}{}
		normalized = append(normalized, address)
	}
	sort.Slice(normalized, func(i, j int) bool {
		return normalized[i].Compare(normalized[j]) < 0
	})
	peers := make([]networkingv1.NetworkPolicyPeer, 0, len(normalized))
	for _, address := range normalized {
		peers = append(peers, networkingv1.NetworkPolicyPeer{
			IPBlock: &networkingv1.IPBlock{
				CIDR: netip.PrefixFrom(address, address.BitLen()).String(),
			},
		})
	}
	protocol := corev1.ProtocolTCP
	rulePort := intstr.FromInt32(int32(port))
	return []networkingv1.NetworkPolicyEgressRule{
		{
			To: peers,
			Ports: []networkingv1.NetworkPolicyPort{
				{Protocol: &protocol, Port: &rulePort},
			},
		},
	}, nil
}

func egressEqual(existing, desired []networkingv1.NetworkPolicyEgressRule) bool {
	if len(existing) == 0 && len(desired) == 0 {
		return true
	}
	return apiequality.Semantic.DeepEqual(existing, desired)
}
