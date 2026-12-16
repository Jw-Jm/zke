package egresssync

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
)

type fakePolicyStore struct {
	mutex       sync.Mutex
	policy      *networkingv1.NetworkPolicy
	getErr      error
	updateErrs  []error
	gets        int
	updateCalls int
	updates     int
}

func (store *fakePolicyStore) Get(
	_ context.Context, namespace, name string,
) (*networkingv1.NetworkPolicy, error) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	store.gets++
	if store.getErr != nil {
		return nil, store.getErr
	}
	if store.policy == nil {
		return nil, apierrors.NewNotFound(
			schema.GroupResource{Group: "networking.k8s.io", Resource: "networkpolicies"}, name,
		)
	}
	if store.policy.Namespace != namespace || store.policy.Name != name {
		return nil, apierrors.NewNotFound(
			schema.GroupResource{Group: "networking.k8s.io", Resource: "networkpolicies"}, name,
		)
	}
	return store.policy.DeepCopy(), nil
}

func (store *fakePolicyStore) Update(
	_ context.Context, policy *networkingv1.NetworkPolicy,
) (*networkingv1.NetworkPolicy, error) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	store.updateCalls++
	if len(store.updateErrs) > 0 {
		err := store.updateErrs[0]
		store.updateErrs = store.updateErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	store.updates++
	updated := policy.DeepCopy()
	updated.ResourceVersion = "2"
	store.policy = updated.DeepCopy()
	return updated, nil
}

func validSyncConfig(t *testing.T) Config {
	t.Helper()
	env := validEnv()
	env[EnvTargetFile] = t.TempDir() + "/target.json"
	config, err := LoadConfig(lookupEnv(env))
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func ownedPolicy(release string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "yce-model-egress",
			Namespace:       "yce-system",
			ResourceVersion: "1",
			Labels: map[string]string{
				"app.kubernetes.io/name":     "yce-server",
				"app.kubernetes.io/instance": release,
			},
			Annotations: map[string]string{
				PolicyAnnotationManaged:   PolicyManagedValue,
				PolicyAnnotationRelease:   release,
				PolicyAnnotationNamespace: "yce-system",
			},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
				"app.kubernetes.io/name":     "yce-server",
				"app.kubernetes.io/instance": release,
			}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
		},
	}
}

func TestReconcilerWritesOnlyExactAddressesAndCurrentPort(t *testing.T) {
	t.Parallel()
	config := validSyncConfig(t)
	store := &fakePolicyStore{policy: ownedPolicy(config.PolicyRelease)}
	reconciler := NewReconciler(config, store, nil)
	addresses := []netip.Addr{
		netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"),
		netip.MustParseAddr("93.184.216.34"),
		netip.MustParseAddr("93.184.216.34"),
	}
	changed, err := reconciler.Apply(context.Background(), "model.example.internal", 8443, addresses)
	if err != nil || !changed {
		t.Fatalf("Apply() = %v, %v; want changed", changed, err)
	}
	if store.updates != 1 {
		t.Fatalf("updates = %d, want 1", store.updates)
	}
	egress := store.policy.Spec.Egress
	if len(egress) != 1 || len(egress[0].To) != 2 || len(egress[0].Ports) != 1 {
		t.Fatalf("unexpected egress rule shape: %+v", egress)
	}
	if egress[0].To[0].IPBlock.CIDR != "93.184.216.34/32" ||
		egress[0].To[1].IPBlock.CIDR != "2606:2800:220:1:248:1893:25c8:1946/128" {
		t.Fatalf("egress addresses are not exact sorted /32 and /128: %+v", egress[0].To)
	}
	port := egress[0].Ports[0]
	if port.Protocol == nil || *port.Protocol != corev1.ProtocolTCP ||
		port.Port == nil || port.Port.Type != intstr.Int || port.Port.IntVal != 8443 {
		t.Fatalf("egress port is not only the target TCP port: %+v", port)
	}
	if _, ok := store.policy.Labels["app.kubernetes.io/name"]; !ok {
		t.Fatal("Apply dropped policy labels")
	}
	if store.policy.Annotations[PolicyAnnotationManaged] != PolicyManagedValue {
		t.Fatal("Apply dropped ownership annotations")
	}

	changed, err = reconciler.Apply(context.Background(), "model.example.internal", 8443, addresses)
	if err != nil || changed {
		t.Fatalf("unchanged Apply() = %v, %v; want no change", changed, err)
	}
	if store.updates != 1 {
		t.Fatalf("unchanged Apply wrote again: updates=%d", store.updates)
	}

	changed, err = reconciler.Apply(context.Background(), "model.example.internal", 443, addresses)
	if err != nil || !changed {
		t.Fatalf("port change Apply() = %v, %v", changed, err)
	}
	if got := store.policy.Spec.Egress[0].Ports[0].Port.IntVal; got != 443 {
		t.Fatalf("port after update = %d, want 443", got)
	}
	if got := len(store.policy.Spec.Egress[0].Ports); got != 1 {
		t.Fatalf("port list expanded to %d entries", got)
	}

	changed, err = reconciler.Apply(context.Background(), "", 443, nil)
	if err != nil || !changed {
		t.Fatalf("clear Apply() = %v, %v", changed, err)
	}
	if len(store.policy.Spec.Egress) != 0 {
		t.Fatalf("clear did not remove dynamic egress: %+v", store.policy.Spec.Egress)
	}
}

func TestReconcilerRefusesForeignOrUnexpectedPolicy(t *testing.T) {
	t.Parallel()
	mutations := map[string]func(*networkingv1.NetworkPolicy){
		"missing managed annotation": func(p *networkingv1.NetworkPolicy) {
			delete(p.Annotations, PolicyAnnotationManaged)
		},
		"wrong release annotation": func(p *networkingv1.NetworkPolicy) {
			p.Annotations[PolicyAnnotationRelease] = "other-release"
		},
		"wrong namespace annotation": func(p *networkingv1.NetworkPolicy) {
			p.Annotations[PolicyAnnotationNamespace] = "other-namespace"
		},
		"wrong release label": func(p *networkingv1.NetworkPolicy) {
			p.Labels["app.kubernetes.io/instance"] = "other-release"
		},
		"selector extra label": func(p *networkingv1.NetworkPolicy) {
			p.Spec.PodSelector.MatchLabels["extra"] = "label"
		},
		"selector expression": func(p *networkingv1.NetworkPolicy) {
			p.Spec.PodSelector.MatchExpressions = []metav1.LabelSelectorRequirement{{
				Key: "x", Operator: metav1.LabelSelectorOpExists,
			}}
		},
		"ingress policy type": func(p *networkingv1.NetworkPolicy) {
			p.Spec.PolicyTypes = append(p.Spec.PolicyTypes, networkingv1.PolicyTypeIngress)
		},
		"ingress rule present": func(p *networkingv1.NetworkPolicy) {
			p.Spec.Ingress = []networkingv1.NetworkPolicyIngressRule{{}}
		},
		"two egress rules": func(p *networkingv1.NetworkPolicy) {
			p.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{}, {}}
		},
		"broad existing CIDR": func(p *networkingv1.NetworkPolicy) {
			p.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{
				To: []networkingv1.NetworkPolicyPeer{{
					IPBlock: &networkingv1.IPBlock{CIDR: "10.0.0.0/8"},
				}},
				Ports: []networkingv1.NetworkPolicyPort{{
					Protocol: protocolPtr(corev1.ProtocolTCP),
					Port:     portPtr(443),
				}},
			}}
		},
		"foreign UDP rule": func(p *networkingv1.NetworkPolicy) {
			p.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{
				To: []networkingv1.NetworkPolicyPeer{{
					IPBlock: &networkingv1.IPBlock{CIDR: "93.184.216.34/32"},
				}},
				Ports: []networkingv1.NetworkPolicyPort{{
					Protocol: protocolPtr(corev1.ProtocolUDP),
					Port:     portPtr(53),
				}},
			}}
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			config := validSyncConfig(t)
			policy := ownedPolicy(config.PolicyRelease)
			mutate(policy)
			store := &fakePolicyStore{policy: policy}
			reconciler := NewReconciler(config, store, nil)
			changed, err := reconciler.Apply(
				context.Background(), "model.example.internal", 443,
				[]netip.Addr{netip.MustParseAddr("93.184.216.34")},
			)
			if err == nil || changed {
				t.Fatalf("Apply() = %v, %v; want refusal", changed, err)
			}
			if store.updateCalls != 0 {
				t.Fatalf("foreign/unexpected policy was updated %d times", store.updateCalls)
			}
		})
	}
}

func TestReconcilerMissingPolicyDoesNotCreate(t *testing.T) {
	t.Parallel()
	config := validSyncConfig(t)
	store := &fakePolicyStore{}
	reconciler := NewReconciler(config, store, nil)
	changed, err := reconciler.Apply(context.Background(), "", 443, nil)
	if err == nil || changed {
		t.Fatalf("Apply() with missing policy = %v, %v; want error", changed, err)
	}
	if store.updateCalls != 0 || store.updates != 0 {
		t.Fatalf("missing policy triggered writes: %+v", store)
	}
}

func TestReconcilerRetriesResourceVersionConflict(t *testing.T) {
	t.Parallel()
	config := validSyncConfig(t)
	store := &fakePolicyStore{
		policy:     ownedPolicy(config.PolicyRelease),
		updateErrs: []error{apierrors.NewConflict(schema.GroupResource{Group: "networking.k8s.io", Resource: "networkpolicies"}, "yce-model-egress", errors.New("changed"))},
	}
	reconciler := NewReconciler(config, store, nil)
	changed, err := reconciler.Apply(
		context.Background(), "model.example.internal", 443,
		[]netip.Addr{netip.MustParseAddr("93.184.216.34")},
	)
	if err != nil || !changed {
		t.Fatalf("Apply() after conflict = %v, %v", changed, err)
	}
	if store.gets != 2 || store.updateCalls != 2 || store.updates != 1 {
		t.Fatalf("conflict retry counts = gets:%d calls:%d updates:%d", store.gets, store.updateCalls, store.updates)
	}
}

func TestReconcilerValidatesPortAndAddresses(t *testing.T) {
	t.Parallel()
	config := validSyncConfig(t)
	store := &fakePolicyStore{policy: ownedPolicy(config.PolicyRelease)}
	reconciler := NewReconciler(config, store, nil)
	if _, err := reconciler.Apply(
		context.Background(), "model.example.internal", 22,
		[]netip.Addr{netip.MustParseAddr("93.184.216.34")},
	); err == nil {
		t.Fatal("Apply accepted an unapproved port")
	}
	if _, err := reconciler.Apply(
		context.Background(), "model.example.internal", 443,
		[]netip.Addr{{}},
	); err == nil {
		t.Fatal("Apply accepted an invalid address")
	}
	if store.updateCalls != 0 {
		t.Fatal("invalid Apply performed an update")
	}
}

func protocolPtr(protocol corev1.Protocol) *corev1.Protocol {
	return &protocol
}

func portPtr(port int32) *intstr.IntOrString {
	value := intstr.FromInt32(port)
	return &value
}
