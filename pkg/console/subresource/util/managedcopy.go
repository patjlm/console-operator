package util

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"

	"github.com/openshift/console-operator/pkg/console/placement"
)

// Operator-written copies of guest-side secrets: every copy the operator
// writes is marked (placement.ManagedCopyAnnotation — a cross-repo
// contract: CPO's opt-out cleanup deletes the carry Secret names only
// when it is present), and a copy is deleted only when it carries the
// mark.

// EnsureMarkedSecret applies the required operand Secret — create or
// update, upstream resourceapply-style — marking whatever it writes.
// existing is the lister's view of the target (nil when absent).
func EnsureMarkedSecret(ctx context.Context, client corev1client.SecretsGetter, existing, required *corev1.Secret) error {
	marked := required.DeepCopy()
	placement.MarkManagedCopy(marked)
	if existing == nil {
		_, err := client.Secrets(required.Namespace).Create(ctx, marked, metav1.CreateOptions{})
		return err
	}
	marked.ResourceVersion = existing.ResourceVersion
	_, err := client.Secrets(required.Namespace).Update(ctx, marked, metav1.UpdateOptions{})
	return err
}

// DeleteMarkedSecret removes the operand Secret only when it exists and
// carries the managed-copy mark; an unmarked or absent object is left
// alone.
func DeleteMarkedSecret(ctx context.Context, client corev1client.SecretsGetter, existing *corev1.Secret) error {
	if existing == nil || !placement.IsManagedCopy(existing) {
		return nil
	}
	err := client.Secrets(existing.Namespace).Delete(ctx, existing.Name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
