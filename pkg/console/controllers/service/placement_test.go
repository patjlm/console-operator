package service

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
)

func placementOptions() *placement.Options {
	return &placement.Options{
		Mode:                  placement.ModeControlPlane,
		ServingCertSecretName: "external-api-cert",
		ConsoleURL:            "https://console.example.com",
	}
}

// TestGetDefaultServicePlacement asserts the placement-mode service shape:
// ClusterIP, port 8443 -> 8443 (the platform router dials the Service's
// ClusterIP:8443 directly), and the service-CA serving-cert request removed
// with the "-"-suffix key (plain key deletion never takes effect through
// EnsureObjectMeta's merge-on-update).
func TestGetDefaultServicePlacement(t *testing.T) {
	// the downloads oauth-proxy TLS sidecar is part of the shape under test
	// (its presence selects the 8443 target for the downloads Service)
	t.Setenv("OAUTH_PROXY_IMAGE", "registry.example/oauth-proxy:latest")
	for _, serviceName := range []string{api.OpenShiftConsoleServiceName, api.DownloadsResourceName} {
		t.Run(serviceName, func(t *testing.T) {
			ctrl := &ServiceSyncController{serviceName: serviceName, placement: placementOptions()}
			svc := ctrl.getDefaultService(false)

			if svc.Spec.Type != corev1.ServiceTypeClusterIP {
				t.Errorf("expected ClusterIP, got %q", svc.Spec.Type)
			}
			if len(svc.Spec.Ports) != 1 {
				t.Fatalf("expected 1 port, got %v", svc.Spec.Ports)
			}
			port := svc.Spec.Ports[0]
			if port.Port != 8443 || port.TargetPort.IntValue() != 8443 {
				t.Errorf("expected port 8443 -> 8443, got %d -> %d", port.Port, port.TargetPort.IntValue())
			}
			if _, ok := svc.Annotations[servingCertSecretNameAnnotation]; ok {
				t.Errorf("expected the serving-cert annotation to be removed")
			}
			if v, ok := svc.Annotations[servingCertSecretNameAnnotation+"-"]; !ok || v != "" {
				t.Errorf("expected the %q removal key to be set", servingCertSecretNameAnnotation+"-")
			}
		})
	}
}

// TestGetDefaultServiceClusterUnchanged asserts the default and
// ingressDisabled branches are untouched by placement mode.
func TestGetDefaultServiceClusterUnchanged(t *testing.T) {
	ctrl := &ServiceSyncController{serviceName: api.OpenShiftConsoleServiceName}

	svc := ctrl.getDefaultService(false)
	if svc.Spec.Type != corev1.ServiceTypeClusterIP || svc.Spec.Ports[0].Port != 443 {
		t.Errorf("expected the default ClusterIP 443->8443 service, got %v", svc.Spec)
	}
	if _, ok := svc.Annotations[servingCertSecretNameAnnotation]; !ok {
		t.Errorf("expected the serving-cert annotation in cluster mode")
	}

	nodePort := ctrl.getDefaultService(true)
	if nodePort.Spec.Type != corev1.ServiceTypeNodePort {
		t.Errorf("expected NodePort in the ingressDisabled branch, got %q", nodePort.Spec.Type)
	}
}

// TestDownloadsServicePortFollowsTLSProxy asserts the downloads Service
// targets the port that is actually listening: 8443 with the oauth-proxy
// TLS sidecar (OAUTH_PROXY_IMAGE), plain 8080 without it — never 8443 with
// nothing listening there (the download-server serves plain HTTP :8080).
func TestDownloadsServicePortFollowsTLSProxy(t *testing.T) {
	ctrl := &ServiceSyncController{
		serviceName: api.DownloadsResourceName,
		placement:   placementOptions(),
	}

	t.Setenv("OAUTH_PROXY_IMAGE", "registry.example/oauth-proxy:latest")
	svc := ctrl.getDefaultService(false)
	if len(svc.Spec.Ports) != 1 {
		t.Fatalf("expected 1 port, got %v", svc.Spec.Ports)
	}
	if svc.Spec.Ports[0].Port != 8443 || svc.Spec.Ports[0].TargetPort.IntValue() != 8443 {
		t.Errorf("expected 8443 -> 8443 with the TLS sidecar, got %+v", svc.Spec.Ports[0])
	}
	if svc.Spec.Ports[0].Name != "https" {
		t.Errorf("expected the https port name with the TLS sidecar, got %q", svc.Spec.Ports[0].Name)
	}

	t.Setenv("OAUTH_PROXY_IMAGE", "")
	svc = ctrl.getDefaultService(false)
	if len(svc.Spec.Ports) != 1 {
		t.Fatalf("expected 1 port, got %v", svc.Spec.Ports)
	}
	if svc.Spec.Ports[0].Port != 8080 || svc.Spec.Ports[0].TargetPort.IntValue() != 8080 {
		t.Errorf("expected 8080 -> 8080 without the TLS sidecar, got %+v", svc.Spec.Ports[0])
	}
	if svc.Spec.Ports[0].Name != api.DownloadsPortName {
		t.Errorf("expected the http port name without the TLS sidecar, got %q", svc.Spec.Ports[0].Name)
	}
}

// TestConsoleServicePortUnaffectedByTLSProxy asserts the console Service
// keeps 8443 -> 8443 regardless of the downloads sidecar: the bridge always
// serves TLS itself.
func TestConsoleServicePortUnaffectedByTLSProxy(t *testing.T) {
	ctrl := &ServiceSyncController{
		serviceName: api.OpenShiftConsoleServiceName,
		placement:   placementOptions(),
	}
	t.Setenv("OAUTH_PROXY_IMAGE", "")
	svc := ctrl.getDefaultService(false)
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 8443 || svc.Spec.Ports[0].TargetPort.IntValue() != 8443 {
		t.Errorf("expected console 8443 -> 8443, got %+v", svc.Spec.Ports)
	}
}
