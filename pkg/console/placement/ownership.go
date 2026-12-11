package placement

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ManagedCopyAnnotation is the ownership mark on the operator-written
// custom-certificate carries and their staged mirrors — the only copies
// that carry it (the custom-logo and OIDC provider CA ConfigMap copies
// are unmarked fixed-name applies; the hypershift side removes those by
// name at opt-out). It is a CROSS-REPO CONTRACT with the hypershift
// side: CPO's opt-out cleanup deletes the carry Secret names only when
// this annotation is present. The exact key and value must stay
// identical on both sides.
const (
	ManagedCopyAnnotation = "console.operator.openshift.io/managed-copy"
	managedCopyValue      = "true"
)

// MarkManagedCopy marks obj as an operator-written copy of a guest-side
// object. Marks are written at creation and preserved across updates.
func MarkManagedCopy(obj metav1.Object) {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[ManagedCopyAnnotation] = managedCopyValue
	obj.SetAnnotations(annotations)
}

// IsManagedCopy reports whether obj carries the operator's managed-copy
// mark: the copy machinery deletes only marked copies.
func IsManagedCopy(obj metav1.Object) bool {
	return obj.GetAnnotations()[ManagedCopyAnnotation] == managedCopyValue
}
