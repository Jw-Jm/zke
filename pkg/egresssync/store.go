package egresssync

import (
	"context"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// PolicyStore is the only Kubernetes mutation surface the synchronizer uses.
// There is deliberately no create or delete method: the policy is pre-created
// by Helm and only get/update are granted.
type PolicyStore interface {
	Get(ctx context.Context, namespace, name string) (*networkingv1.NetworkPolicy, error)
	Update(ctx context.Context, policy *networkingv1.NetworkPolicy) (*networkingv1.NetworkPolicy, error)
}

type KubePolicyStore struct {
	client kubernetes.Interface
}

func NewKubePolicyStore(client kubernetes.Interface) *KubePolicyStore {
	return &KubePolicyStore{client: client}
}

func (store *KubePolicyStore) Get(
	ctx context.Context,
	namespace, name string,
) (*networkingv1.NetworkPolicy, error) {
	return store.client.NetworkingV1().NetworkPolicies(namespace).Get(
		ctx, name, metav1.GetOptions{},
	)
}

func (store *KubePolicyStore) Update(
	ctx context.Context,
	policy *networkingv1.NetworkPolicy,
) (*networkingv1.NetworkPolicy, error) {
	return store.client.NetworkingV1().NetworkPolicies(policy.Namespace).Update(
		ctx, policy, metav1.UpdateOptions{},
	)
}
