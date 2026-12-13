/*
Copyright Gregor Pogacnik 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"testing"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestKeepEmptyGateways_KeepsGatewayWithoutRoutesUnchanged(t *testing.T) {
	r := newReleaseReconciler(t, testGateway("app-api", true, "api.example.com"))
	r.KeepEmptyGateways = true

	updated, err := r.reconcileGatewayListeners(context.Background(), "app-api", nil)

	if err != nil {
		t.Fatalf("reconcileGatewayListeners() error: %v", err)
	}
	if updated {
		t.Error("reconcileGatewayListeners() reported an update for a kept Gateway")
	}
	gw, ok := getGateway(t, r, "app-api")
	if !ok {
		t.Fatal("Gateway without HTTPRoutes was deleted despite KeepEmptyGateways")
	}
	// Gateway API requires a listener, so the last one stays.
	if len(gw.Spec.Listeners) != 1 || string(*gw.Spec.Listeners[0].Hostname) != "api.example.com" {
		t.Errorf("listeners = %+v, want the last listener left in place", gw.Spec.Listeners)
	}
}

func TestKeepEmptyGateways_KeepsGatewayWithOnlyHTTPListener(t *testing.T) {
	gw := testGateway("nginx", true, "web.example.com")
	gw.Spec.Listeners = append([]gatewayv1.Listener{{
		Name: httpListenerName, Port: httpListenerPort, Protocol: gatewayv1.HTTPProtocolType,
	}}, gw.Spec.Listeners...)
	r := newRedirectReconciler(t, gw, desiredHTTPSRedirectRoute(gw))
	r.KeepEmptyGateways = true

	if _, err := r.reconcileGatewayListeners(context.Background(), "nginx", nil); err != nil {
		t.Fatalf("reconcileGatewayListeners() error: %v", err)
	}

	got, ok := getGateway(t, r, "nginx")
	if !ok {
		t.Fatal("Gateway without HTTPRoutes was deleted despite KeepEmptyGateways")
	}
	if len(got.Spec.Listeners) != 1 || got.Spec.Listeners[0].Name != httpListenerName {
		t.Errorf("listeners = %+v, want only the http listener (the unused HTTPS listener removed)", got.Spec.Listeners)
	}
}
