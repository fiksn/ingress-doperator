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

	networkingv1 "k8s.io/api/networking/v1"
)

// gatewayNameFor returns the shared Gateway for the Ingress's class.
func (r *IngressReconciler) gatewayNameFor(ingress *networkingv1.Ingress) string {
	return r.getGatewayNameForClass(r.getIngressClass(ingress))
}

// resolveGatewayName returns the Gateway for the Ingress's HTTPRoutes: its group Gateway
// (--gateway-group), else the shared Gateway for its class. retry tells that the group Gateway was
// not used because its NginxProxy is missing.
func (r *IngressReconciler) resolveGatewayName(ctx context.Context, ingress *networkingv1.Ingress) (string, bool) {
	name, retry := r.groupGatewayFor(ctx, ingress)
	if name == "" {
		name = r.gatewayNameFor(ingress)
	}
	return name, retry
}
