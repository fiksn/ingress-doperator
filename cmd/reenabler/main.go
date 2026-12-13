/*
Copyright 2026.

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

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"go.uber.org/zap/zapcore"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/fiksn/ingress-doperator/internal/controller"
	"github.com/fiksn/ingress-doperator/internal/translator"
	"github.com/fiksn/ingress-doperator/internal/utils"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

type trackedBool struct {
	value bool
	set   bool
}

func (b *trackedBool) Set(s string) error {
	b.set = true
	v, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	b.value = v
	return nil
}

func (b *trackedBool) String() string {
	return strconv.FormatBool(b.value)
}

func (b *trackedBool) IsBoolFlag() bool { return true }

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(gatewayv1.Install(scheme))
}

func main() {
	var namespace string
	var verbosity int
	var removeDerivedResources bool
	var restore trackedBool
	var restoreClass trackedBool
	var restoreExternalDNS trackedBool
	var dangerouslyDeleteIngresses bool
	var preventFurtherReconciliation bool
	var markIgnoreIngress bool
	var ingressNamePattern string
	var externalDNSAnnotationPrefix string
	var dnsTargetValue string

	flag.CommandLine.SetOutput(os.Stderr)
	flag.StringVar(&namespace, "namespace", "", "If set, only process Ingresses in this namespace")
	flag.StringVar(&ingressNamePattern, "ingress-name", "",
		"If set, only process Ingresses whose name matches any of the glob patterns (comma-separated, e.g., 'api-*,web-?')")
	flag.BoolVar(&removeDerivedResources, "remove-derived-resources", false,
		"If true, remove managed HTTPRoutes and automatic SnippetsFilters derived from the Ingress")
	restore.value = true
	flag.Var(&restore, "restore",
		"If true, restore both ingress class and external-dns annotations")
	flag.Var(&restoreClass, "restore-class",
		"If true, restore ingress class settings saved by ingress-doperator")
	flag.Var(&restoreExternalDNS, "restore-external-dns",
		"If true, restore external-dns annotations saved by ingress-doperator")
	flag.BoolVar(&dangerouslyDeleteIngresses, "dangerously-delete-ingresses", false,
		"If true, delete disabled Ingresses managed by ingress-doperator")
	flag.BoolVar(&preventFurtherReconciliation, "prevent-further-reconciliation", false,
		"If true, mark restored Ingresses as disabled to stop future reconciles")
	flag.BoolVar(&markIgnoreIngress, "mark-ignore-ingress", false,
		"If true, add ingress-doperator.fiction.si/ignore-ingress=true to restored Ingresses")
	flag.StringVar(&externalDNSAnnotationPrefix, "external-dns-annotation-prefix",
		controller.DefaultExternalDNSAnnotationPrefix,
		"Annotation prefix understood by external-dns (must match the operator setting)")
	flag.StringVar(&dnsTargetValue, "dns-target", "",
		"If set to 'ingress' or 'httproute', make external-dns publish the selected Ingresses' hostnames "+
			"from that resource, whatever the operator's --ingress-postprocessing mode; "+
			"cannot be combined with other actions")
	flag.IntVar(&verbosity, "v", 0, "Log verbosity (0 = info, higher = more verbose)")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	if verbosity > 0 {
		opts.Development = false
		opts.Level = zapcore.Level(-verbosity)
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if externalDNSAnnotationPrefix == "" {
		_, _ = fmt.Fprintln(os.Stderr, "Invalid flag: --external-dns-annotation-prefix must not be empty")
		os.Exit(1)
	}
	controller.SetExternalDNSAnnotationPrefix(externalDNSAnnotationPrefix)

	target, err := parseDNSTarget(dnsTargetValue)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Invalid flag: %v\n", err)
		os.Exit(1)
	}
	if target != "" {
		if restore.set || restoreClass.set || restoreExternalDNS.set || removeDerivedResources ||
			dangerouslyDeleteIngresses || preventFurtherReconciliation || markIgnoreIngress {
			_, _ = fmt.Fprintln(os.Stderr,
				"Invalid flag combination: --dns-target cannot be combined with restore, removal or marking flags")
			os.Exit(1)
		}
		restore.value = false
	}

	if dangerouslyDeleteIngresses {
		if restoreClass.set || restoreExternalDNS.set {
			_, _ = fmt.Fprintln(os.Stderr,
				"Invalid flag combination: --dangerously-delete-ingresses cannot be combined with restore flags")
			setupLog.Error(fmt.Errorf("invalid flag combination"),
				"--dangerously-delete-ingresses cannot be combined with restore flags")
			os.Exit(1)
		}
		if removeDerivedResources {
			_, _ = fmt.Fprintln(os.Stderr,
				"Invalid flag combination: --dangerously-delete-ingresses cannot be combined with --remove-derived-resources")
			setupLog.Error(fmt.Errorf("invalid flag combination"),
				"--dangerously-delete-ingresses cannot be combined with --remove-derived-resources")
			os.Exit(1)
		}
		restore.value = false
	}

	if removeDerivedResources && (restoreClass.set || restoreExternalDNS.set || restore.value) {
		_, _ = fmt.Fprintln(os.Stderr,
			"Invalid flag combination: --remove-derived-resources cannot be combined with restore flags")
		setupLog.Error(fmt.Errorf("invalid flag combination"),
			"--remove-derived-resources cannot be combined with restore flags")
		os.Exit(1)
	}

	if restoreClass.set || restoreExternalDNS.set {
		restore.value = false
	}

	if restore.value {
		restoreClass.value = true
		restoreExternalDNS.value = true
	}

	cfg := ctrl.GetConfigOrDie()
	cli, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		setupLog.Error(err, "unable to create Kubernetes client")
		os.Exit(1)
	}

	reenablerOpts := reenablerOptions{
		removeDerivedResources:       removeDerivedResources,
		restoreClass:                 restoreClass.value,
		restoreExternalDNS:           restoreExternalDNS.value,
		dangerouslyDeleteIngresses:   dangerouslyDeleteIngresses,
		preventFurtherReconciliation: preventFurtherReconciliation,
		markIgnoreIngress:            markIgnoreIngress,
		dnsTarget:                    target,
	}
	if err := runReenabler(context.Background(), cli, namespace, ingressNamePattern, reenablerOpts); err != nil {
		setupLog.Error(err, "reenabler failed")
		os.Exit(1)
	}
}

func runReenabler(
	ctx context.Context,
	cli client.Client,
	namespace string,
	ingressNamePattern string,
	opts reenablerOptions,
) error {
	ingresses, err := listIngresses(ctx, cli, namespace, ingressNamePattern)
	if err != nil {
		return err
	}

	manager := utils.HTTPRouteManager{Client: cli}
	var errCount int
	var lastErr error

	if opts.dangerouslyDeleteIngresses {
		if err := preflightDelete(ctx, cli, &manager, ingresses); err != nil {
			return err
		}
	}

	for i := range ingresses {
		ingress := &ingresses[i]
		process := processIngress
		if opts.dnsTarget != "" {
			process = switchDNSTarget
		}
		if err := process(ctx, cli, &manager, ingress, opts); err != nil {
			setupLog.Error(err, "failed to process ingress",
				"namespace", ingress.Namespace,
				"name", ingress.Name)
			lastErr = err
			errCount++
		}
	}

	if errCount > 0 {
		return fmt.Errorf("reenabler completed with %d errors (last: %w)", errCount, lastErr)
	}
	return nil
}

type reenablerOptions struct {
	removeDerivedResources       bool
	restoreClass                 bool
	restoreExternalDNS           bool
	dangerouslyDeleteIngresses   bool
	preventFurtherReconciliation bool
	markIgnoreIngress            bool
	dnsTarget                    dnsTarget
}

func listIngresses(
	ctx context.Context,
	cli client.Client,
	namespace, namePattern string,
) ([]networkingv1.Ingress, error) {
	list := &networkingv1.IngressList{}
	if namespace != "" {
		if err := cli.List(ctx, list, client.InNamespace(namespace)); err != nil {
			return nil, err
		}
	} else {
		if err := cli.List(ctx, list); err != nil {
			return nil, err
		}
	}
	if namePattern == "" {
		return list.Items, nil
	}
	filtered, err := filterIngressesByName(list.Items, namePattern)
	if err != nil {
		return nil, err
	}
	return filtered, nil
}

func filterIngressesByName(ingresses []networkingv1.Ingress, pattern string) ([]networkingv1.Ingress, error) {
	patterns := utils.ParseCommaSeparatedList(pattern)
	if len(patterns) == 0 {
		return ingresses, nil
	}
	matches := make([]networkingv1.Ingress, 0, len(ingresses))
	for _, ingress := range ingresses {
		for _, item := range patterns {
			ok, err := filepath.Match(item, ingress.Name)
			if err != nil {
				return nil, fmt.Errorf("invalid ingress-name pattern %q: %w", item, err)
			}
			if ok {
				matches = append(matches, ingress)
				break
			}
		}
	}
	return matches, nil
}

func preflightDelete(
	ctx context.Context,
	cli client.Client,
	manager *utils.HTTPRouteManager,
	ingresses []networkingv1.Ingress,
) error {
	for i := range ingresses {
		ingress := &ingresses[i]
		ok, reason, err := checkDeleteEligibility(ctx, cli, manager, ingress)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("refusing to delete ingress %s/%s: %s", ingress.Namespace, ingress.Name, reason)
		}
	}
	return nil
}

func processIngress(
	ctx context.Context,
	cli client.Client,
	manager *utils.HTTPRouteManager,
	ingress *networkingv1.Ingress,
	opts reenablerOptions,
) error {
	disabled := isDisabledIngress(ingress)
	if opts.restoreExternalDNS {
		hasRoute, _, err := hasManagedResources(ctx, cli, manager, ingress)
		if err != nil {
			return err
		}
		if hasRoute {
			if err := disableExternalDNSForDerived(ctx, cli, manager, ingress); err != nil {
				setupLog.Info("Skipping derived external-dns update; proceeding with ingress-only restore",
					"namespace", ingress.Namespace,
					"name", ingress.Name,
					"error", err)
			}
		}
	}
	if opts.dangerouslyDeleteIngresses && shouldDeleteIngress(ingress) {
		return deleteIngressIfEligible(ctx, cli, manager, ingress)
	}
	if !shouldRestoreIngress(ingress, disabled, opts.restoreExternalDNS) {
		return nil
	}
	if err := restoreIngressState(ctx, cli, ingress, disabled && opts.restoreClass, opts.restoreExternalDNS); err != nil {
		return err
	}
	if opts.preventFurtherReconciliation && (opts.restoreClass || opts.restoreExternalDNS) {
		if err := markIngressDisabled(ctx, cli, ingress, opts.restoreClass); err != nil {
			return err
		}
	}
	if opts.markIgnoreIngress && (opts.restoreClass || opts.restoreExternalDNS) {
		if err := markIngressIgnored(ctx, cli, ingress); err != nil {
			return err
		}
	}
	if disabled && opts.restoreClass && opts.removeDerivedResources {
		if err := removeManagedHTTPRoutes(ctx, manager, ingress); err != nil {
			return err
		}
		if err := removeAutomaticFilter(ctx, cli, ingress, utils.SnippetsFilterKind,
			utils.SnippetsFilterCRDName, utils.AutomaticSnippetsFilterName(ingress.Name)); err != nil {
			return err
		}
		if err := removeAutomaticFilter(ctx, cli, ingress, utils.SnippetsFilterKind,
			utils.SnippetsFilterCRDName, utils.ForwardedProtoSnippetsFilterName(ingress.Name)); err != nil {
			return err
		}
		if err := removeAutomaticFilter(ctx, cli, ingress, utils.AuthenticationFilterKind,
			utils.AuthenticationFilterCRDName, utils.BasicAuthFilterName(ingress.Name)); err != nil {
			return err
		}
		if err := removeManagedGatewaysIfEmpty(ctx, cli, ingress); err != nil {
			return err
		}
	} else if disabled && opts.restoreClass {
		setupLog.Info("Leaving derived resources in place (remove-derived-resources=false)",
			"namespace", ingress.Namespace,
			"name", ingress.Name)
	}
	if disabled && opts.restoreClass {
		setupLog.Info("Re-enabled Ingress",
			"namespace", ingress.Namespace,
			"name", ingress.Name)
	} else {
		setupLog.Info("Restored external-dns annotations for Ingress",
			"namespace", ingress.Namespace,
			"name", ingress.Name)
	}
	return nil
}

func markIngressDisabled(
	ctx context.Context,
	cli client.Client,
	ingress *networkingv1.Ingress,
	useNormal bool,
) error {
	if ingress == nil {
		return nil
	}
	return updateIngressWithRetry(ctx, cli, ingress, func(updated *networkingv1.Ingress) (bool, error) {
		if updated.Annotations == nil {
			updated.Annotations = map[string]string{}
		}
		if useNormal {
			updated.Annotations[controller.IngressDisabledAnnotation] = controller.IngressDisabledReasonNormal
		} else {
			updated.Annotations[controller.IngressDisabledAnnotation] = controller.IngressDisabledReasonExternalDNS
		}
		return true, nil
	})
}

func markIngressIgnored(ctx context.Context, cli client.Client, ingress *networkingv1.Ingress) error {
	if ingress == nil {
		return nil
	}
	return updateIngressWithRetry(ctx, cli, ingress, func(updated *networkingv1.Ingress) (bool, error) {
		if updated.Annotations == nil {
			updated.Annotations = map[string]string{}
		}
		updated.Annotations[controller.IgnoreIngressAnnotation] = fmt.Sprintf("%t", true)
		return true, nil
	})
}

func deleteIngressIfEligible(
	ctx context.Context,
	cli client.Client,
	manager *utils.HTTPRouteManager,
	ingress *networkingv1.Ingress,
) error {
	ok, reason, err := checkDeleteEligibility(ctx, cli, manager, ingress)
	if err != nil {
		return err
	}
	if !ok {
		setupLog.Info("Skipping ingress deletion due to failed checks",
			"namespace", ingress.Namespace,
			"name", ingress.Name,
			"reason", reason)
		return nil
	}
	orphan := metav1.DeletePropagationOrphan
	if err := cli.Delete(ctx, ingress, &client.DeleteOptions{PropagationPolicy: &orphan}); err != nil {
		return err
	}
	setupLog.Info("Deleted disabled Ingress",
		"namespace", ingress.Namespace,
		"name", ingress.Name)
	return nil
}

func shouldRestoreIngress(ingress *networkingv1.Ingress, disabled bool, restoreExternalDNS bool) bool {
	if disabled {
		return true
	}
	if !restoreExternalDNS {
		return false
	}
	if ingress != nil && ingress.Annotations != nil &&
		ingress.Annotations[controller.IngressDisabledAnnotation] == controller.IngressDisabledReasonExternalDNS {
		return true
	}
	return needsExternalDNSRestore(ingress)
}

func isDisabledIngress(ingress *networkingv1.Ingress) bool {
	if ingress == nil {
		return false
	}
	if ingress.Annotations == nil {
		return false
	}
	if ingress.Annotations[controller.IngressDisabledAnnotation] == "" {
		return false
	}
	if ingress.Spec.IngressClassName != nil &&
		*ingress.Spec.IngressClassName == controller.DisabledIngressClassName {
		return true
	}
	if ingress.Annotations[controller.IngressClassAnnotation] == controller.DisabledIngressClassName {
		return true
	}
	return false
}

func restoreIngressState(
	ctx context.Context,
	cli client.Client,
	ingress *networkingv1.Ingress,
	restoreClass bool,
	restoreExternalDNS bool,
) error {
	if ingress == nil {
		return nil
	}
	return updateIngressWithRetry(ctx, cli, ingress, func(updated *networkingv1.Ingress) (bool, error) {
		annotations := updated.Annotations
		if annotations == nil {
			annotations = map[string]string{}
		}

		modified := false
		if restoreClass {
			originalClassName := annotations[controller.OriginalIngressClassNameAnnotation]
			originalClassAnnotation := annotations[controller.OriginalIngressClassAnnotation]

			if originalClassName != "" {
				updated.Spec.IngressClassName = &originalClassName
			} else {
				updated.Spec.IngressClassName = nil
			}

			if originalClassAnnotation != "" {
				annotations[controller.IngressClassAnnotation] = originalClassAnnotation
			} else {
				delete(annotations, controller.IngressClassAnnotation)
			}

			delete(annotations, controller.IngressDisabledAnnotation)
			delete(annotations, controller.OriginalIngressClassNameAnnotation)
			delete(annotations, controller.OriginalIngressClassAnnotation)
			modified = true
		}

		if restoreExternalDNS && restoreExternalDNSAnnotations(annotations) {
			modified = true
		}

		updated.Annotations = annotations
		return modified, nil
	})
}

// restoreExternalDNSAnnotations undoes controller.DisableExternalDNS on an Ingress's annotations:
// it puts back the saved hostname and ingress-hostname-source and drops the disabled=external-dns
// marker. It reports whether anything changed.
func restoreExternalDNSAnnotations(annotations map[string]string) bool {
	modified := false
	if originalHostname, ok := annotations[controller.OriginalExternalDNSHostname]; ok {
		if originalHostname != "" {
			annotations[controller.ExternalDNSHostnameAnnotation] = originalHostname
		} else {
			delete(annotations, controller.ExternalDNSHostnameAnnotation)
		}
		delete(annotations, controller.OriginalExternalDNSHostname)
		modified = true
	}

	if originalSource, ok := annotations[controller.OriginalExternalDNSIngressHostnameSource]; ok {
		if originalSource != "" {
			annotations[controller.ExternalDNSIngressHostnameSource] = originalSource
		} else {
			delete(annotations, controller.ExternalDNSIngressHostnameSource)
		}
		delete(annotations, controller.OriginalExternalDNSIngressHostnameSource)
		modified = true
	} else if _, exists := annotations[controller.ExternalDNSIngressHostnameSource]; exists {
		delete(annotations, controller.ExternalDNSIngressHostnameSource)
		modified = true
	}

	if annotations[controller.IngressDisabledAnnotation] == controller.IngressDisabledReasonExternalDNS {
		delete(annotations, controller.IngressDisabledAnnotation)
		modified = true
	}
	return modified
}

func updateIngressWithRetry(
	ctx context.Context,
	cli client.Client,
	ingress *networkingv1.Ingress,
	mutate func(*networkingv1.Ingress) (bool, error),
) error {
	if ingress == nil {
		return nil
	}
	key := types.NamespacedName{Namespace: ingress.Namespace, Name: ingress.Name}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		current := &networkingv1.Ingress{}
		if err := cli.Get(ctx, key, current); err != nil {
			return err
		}
		updated := current.DeepCopy()
		modified, err := mutate(updated)
		if err != nil {
			return err
		}
		if !modified {
			return nil
		}
		if err := cli.Update(ctx, updated); err != nil {
			if apierrors.IsConflict(err) {
				lastErr = err
				continue
			}
			return err
		}
		return nil
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("failed to update ingress %s/%s after retries", ingress.Namespace, ingress.Name)
}

func needsExternalDNSRestore(ingress *networkingv1.Ingress) bool {
	if ingress == nil || ingress.Annotations == nil {
		return false
	}
	if _, ok := ingress.Annotations[controller.OriginalExternalDNSHostname]; ok {
		return true
	}
	if _, ok := ingress.Annotations[controller.OriginalExternalDNSIngressHostnameSource]; ok {
		return true
	}
	_, ok := ingress.Annotations[controller.ExternalDNSIngressHostnameSource]
	return ok
}

func isManagedByUsForIngressWithReason(route *gatewayv1.HTTPRoute, ingressNamespace, ingressName string) bool {
	if route == nil {
		return false
	}
	annotations := route.GetAnnotations()
	if annotations == nil {
		setupLog.Info("Skipping HTTPRoute not managed by ingress-doperator (missing annotations)",
			"namespace", route.Namespace,
			"name", route.Name)
		return false
	}
	if annotations[utils.ManagedByAnnotation] != utils.ManagedByValue {
		setupLog.Info("Skipping HTTPRoute not managed by ingress-doperator (managed-by mismatch)",
			"namespace", route.Namespace,
			"name", route.Name,
			"managedBy", annotations[utils.ManagedByAnnotation])
		return false
	}
	source := annotations[utils.SourceAnnotation]
	if source == "" {
		setupLog.Info("Skipping HTTPRoute not managed by ingress-doperator (missing source annotation)",
			"namespace", route.Namespace,
			"name", route.Name)
		return false
	}
	expected := fmt.Sprintf("%s/%s", ingressNamespace, ingressName)
	if source != expected {
		setupLog.Info("Skipping HTTPRoute not managed by ingress-doperator (source mismatch)",
			"namespace", route.Namespace,
			"name", route.Name,
			"expected", expected,
			"actual", source)
		return false
	}
	return true
}

func shouldDeleteIngress(ingress *networkingv1.Ingress) bool {
	if ingress == nil || ingress.Annotations == nil {
		return false
	}
	disabledValue := ingress.Annotations[controller.IngressDisabledAnnotation]
	if disabledValue == "" {
		return false
	}
	switch disabledValue {
	case controller.IngressDisabledReasonNormal:
		return isDisabledIngress(ingress)
	case controller.IngressDisabledReasonExternalDNS:
		if ingress.Annotations[controller.ExternalDNSIngressHostnameSource] == "" {
			return false
		}
		if _, ok := ingress.Annotations[controller.OriginalExternalDNSHostname]; ok {
			return true
		}
		if _, ok := ingress.Annotations[controller.OriginalExternalDNSIngressHostnameSource]; ok {
			return true
		}
		return false
	default:
		return false
	}
}

func checkDeleteEligibility(
	ctx context.Context,
	cli client.Client,
	manager *utils.HTTPRouteManager,
	ingress *networkingv1.Ingress,
) (bool, string, error) {
	if ingress == nil {
		return false, "missing ingress", nil
	}
	if ingress.Annotations == nil || ingress.Annotations[controller.IngressDisabledAnnotation] == "" {
		return false, "missing ingress-doperator disabled annotation", nil
	}
	if !shouldDeleteIngress(ingress) {
		return false, "disabled annotation does not satisfy delete criteria", nil
	}

	hasRoute, hasGateway, err := hasManagedResources(ctx, cli, manager, ingress)
	if err != nil {
		return false, "", err
	}
	if !hasRoute && !hasGateway {
		return false, "missing managed HTTPRoute and Gateway", nil
	}
	if !hasRoute {
		return false, "missing managed HTTPRoute", nil
	}
	if !hasGateway {
		return false, "missing managed Gateway", nil
	}
	return true, "", nil
}

func removeManagedHTTPRoutes(
	ctx context.Context,
	manager *utils.HTTPRouteManager,
	ingress *networkingv1.Ingress,
) error {
	if manager == nil || ingress == nil {
		return nil
	}
	routes, err := manager.GetHTTPRoutesWithPrefix(ctx, ingress.Namespace, ingress.Name)
	if err != nil {
		return err
	}

	for _, route := range routes {
		httpRoute := route
		if !utils.IsManagedByUsForIngress(&httpRoute, ingress.Namespace, ingress.Name) {
			continue
		}
		if err := manager.Client.Delete(ctx, &httpRoute); err != nil {
			return err
		}
	}

	return nil
}

func removeManagedGatewaysIfEmpty(ctx context.Context, cli client.Client, ingress *networkingv1.Ingress) error {
	if ingress == nil {
		return nil
	}

	allRoutes := &gatewayv1.HTTPRouteList{}
	if err := cli.List(ctx, allRoutes); err != nil {
		return err
	}
	parentCounts := map[string]int{}
	for i := range allRoutes.Items {
		route := &allRoutes.Items[i]
		for _, parent := range route.Spec.ParentRefs {
			key, ok := parentRefKey(route.Namespace, parent)
			if !ok {
				continue
			}
			parentCounts[key]++
		}
	}

	gateways := &gatewayv1.GatewayList{}
	if err := cli.List(ctx, gateways); err != nil {
		return err
	}
	for i := range gateways.Items {
		gateway := &gateways.Items[i]
		if !utils.IsManagedByUsWithIngress(gateway, ingress.Namespace, ingress.Name) {
			continue
		}
		key := fmt.Sprintf("%s/%s", gateway.Namespace, gateway.Name)
		if parentCounts[key] > 0 {
			continue
		}
		if hasForeignListeners(gateway) {
			setupLog.Info("Keeping managed Gateway without HTTPRoutes: it has listeners not managed by ingress-doperator",
				"namespace", gateway.Namespace,
				"name", gateway.Name)
			continue
		}
		if err := cli.Delete(ctx, gateway); err != nil {
			return err
		}
		setupLog.Info("Deleted managed Gateway without HTTPRoutes",
			"namespace", gateway.Namespace,
			"name", gateway.Name)
	}

	return nil
}

// hasForeignListeners reports whether a Gateway has listeners someone else added (e.g. for a
// TCPRoute), which would be lost if the Gateway were deleted.
func hasForeignListeners(gateway *gatewayv1.Gateway) bool {
	for _, listener := range gateway.Spec.Listeners {
		if !translator.IsOperatorListener(listener) {
			return true
		}
	}
	return false
}

func hasManagedResources(
	ctx context.Context,
	cli client.Client,
	manager *utils.HTTPRouteManager,
	ingress *networkingv1.Ingress,
) (bool, bool, error) {
	if manager == nil || ingress == nil {
		return false, false, nil
	}
	routes, err := manager.GetHTTPRoutesWithPrefix(ctx, ingress.Namespace, ingress.Name)
	if err != nil {
		return false, false, err
	}
	hasRoute := false
	for _, route := range routes {
		httpRoute := route
		if utils.IsManagedByUsForIngress(&httpRoute, ingress.Namespace, ingress.Name) {
			hasRoute = true
			break
		}
	}
	if !hasRoute {
		return false, false, nil
	}

	gateways := &gatewayv1.GatewayList{}
	if err := cli.List(ctx, gateways); err != nil {
		return false, false, err
	}
	for i := range gateways.Items {
		gateway := &gateways.Items[i]
		if utils.IsManagedByUsWithIngress(gateway, ingress.Namespace, ingress.Name) {
			return true, true, nil
		}
	}

	return hasRoute, false, nil
}

func disableExternalDNSForDerived(
	ctx context.Context,
	cli client.Client,
	manager *utils.HTTPRouteManager,
	ingress *networkingv1.Ingress,
) error {
	if ingress == nil || manager == nil {
		return nil
	}
	managedRoutes, err := managedRoutesForIngress(ctx, manager, ingress)
	if err != nil {
		return err
	}

	allRoutes := &gatewayv1.HTTPRouteList{}
	if err := cli.List(ctx, allRoutes); err != nil {
		return err
	}
	parentTotals := map[string]int{}
	parentManaged := map[string]int{}
	parentUpdated := map[string]int{}
	for i := range allRoutes.Items {
		route := &allRoutes.Items[i]
		managed := utils.IsManagedByUs(route)
		for _, parent := range route.Spec.ParentRefs {
			key, ok := parentRefKey(route.Namespace, parent)
			if !ok {
				continue
			}
			parentTotals[key]++
			if managed {
				parentManaged[key]++
			}
		}
	}

	if len(managedRoutes) == 0 {
		return fmt.Errorf("missing managed derived resources (httproutes=0)")
	}

	for _, route := range managedRoutes {
		httpRoute := route
		updated := httpRoute.DeepCopy()
		annotations, modified, warning := applyExternalDNSDisableAnnotations(
			updated.Annotations,
			controller.ExternalDNSGatewayHostnameSource,
			controller.OriginalExternalDNSGatewayHostnameSource,
		)
		if annotations[controller.IngressDisabledAnnotation] == "" {
			annotations[controller.IngressDisabledAnnotation] = controller.IngressDisabledReasonExternalDNS
			modified = true
		}
		updated.Annotations = annotations
		if warning {
			setupLog.Info("external-dns hostname annotation present on HTTPRoute; storing original value",
				"namespace", updated.Namespace,
				"name", updated.Name)
		}
		if modified {
			if err := cli.Update(ctx, updated); err != nil {
				return err
			}
			for _, parent := range updated.Spec.ParentRefs {
				key, ok := parentRefKey(updated.Namespace, parent)
				if ok {
					parentUpdated[key]++
				}
			}
		}
	}

	gateways := &gatewayv1.GatewayList{}
	if err := cli.List(ctx, gateways); err != nil {
		return err
	}
	for i := range gateways.Items {
		gateway := &gateways.Items[i]
		if !utils.IsManagedByUsWithIngress(gateway, ingress.Namespace, ingress.Name) {
			continue
		}
		key := fmt.Sprintf("%s/%s", gateway.Namespace, gateway.Name)
		if parentTotals[key] == 0 ||
			parentUpdated[key] != parentTotals[key] ||
			parentManaged[key] != parentTotals[key] {
			setupLog.Info("Skipping external-dns disable on Gateway; not all HTTPRoutes were updated this run",
				"namespace", gateway.Namespace,
				"name", gateway.Name)
			continue
		}
		updated := gateway.DeepCopy()
		annotations, modified, warning := applyExternalDNSDisableAnnotations(
			updated.Annotations,
			controller.ExternalDNSGatewayHostnameSource,
			controller.OriginalExternalDNSGatewayHostnameSource,
		)
		updated.Annotations = annotations
		if warning {
			setupLog.Info("external-dns hostname annotation present on Gateway; storing original value",
				"namespace", updated.Namespace,
				"name", updated.Name)
		}
		if modified {
			if err := cli.Update(ctx, updated); err != nil {
				return err
			}
		}
	}

	return nil
}

// managedRoutesForIngress returns the HTTPRoutes ingress-doperator generated from the Ingress.
func managedRoutesForIngress(
	ctx context.Context,
	manager *utils.HTTPRouteManager,
	ingress *networkingv1.Ingress,
) ([]gatewayv1.HTTPRoute, error) {
	routes, err := manager.GetHTTPRoutesWithPrefix(ctx, ingress.Namespace, ingress.Name)
	if err != nil {
		return nil, err
	}
	managedRoutes := make([]gatewayv1.HTTPRoute, 0, len(routes))
	for _, route := range routes {
		httpRoute := route
		if isManagedByUsForIngressWithReason(&httpRoute, ingress.Namespace, ingress.Name) {
			managedRoutes = append(managedRoutes, httpRoute)
		}
	}
	return managedRoutes, nil
}

func applyExternalDNSDisableAnnotations(
	annotations map[string]string,
	sourceKey string,
	originalSourceKey string,
) (map[string]string, bool, bool) {
	if annotations == nil {
		annotations = map[string]string{}
	}
	modified := false
	warning := false
	prevSource, hadSource := annotations[sourceKey]
	changedSource := false
	if prevSource != controller.ExternalDNSHostnameSourceAnnotationOnly {
		annotations[sourceKey] = controller.ExternalDNSHostnameSourceAnnotationOnly
		modified = true
		changedSource = true
	}

	if changedSource {
		if hostname, exists := annotations[controller.ExternalDNSHostnameAnnotation]; exists && hostname != "" {
			if _, saved := annotations[controller.OriginalExternalDNSHostname]; !saved {
				annotations[controller.OriginalExternalDNSHostname] = hostname
				modified = true
				warning = true
			}
		}

		if hadSource {
			if _, saved := annotations[originalSourceKey]; !saved {
				annotations[originalSourceKey] = prevSource
				modified = true
			}
		}
	}

	return annotations, modified, warning
}

func parentRefKey(defaultNamespace string, ref gatewayv1.ParentReference) (string, bool) {
	if ref.Name == "" {
		return "", false
	}
	namespace := defaultNamespace
	if ref.Namespace != nil && *ref.Namespace != "" {
		namespace = string(*ref.Namespace)
	}
	return fmt.Sprintf("%s/%s", namespace, ref.Name), true
}

// removeAutomaticFilter deletes the NGINX Gateway Fabric filter of the given kind that
// ingress-doperator generated for the Ingress, if it exists.
func removeAutomaticFilter(
	ctx context.Context,
	cli client.Client,
	ingress *networkingv1.Ingress,
	kind, crdName, filterName string,
) error {
	if ingress == nil {
		return nil
	}
	version, ok, err := utils.GetCRDVersion(ctx, cli, crdName)
	if err != nil || !ok {
		return err
	}
	filter := &unstructured.Unstructured{}
	filter.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   utils.NginxGatewayGroup,
		Version: version,
		Kind:    kind,
	})
	if err := cli.Get(ctx, client.ObjectKey{Namespace: ingress.Namespace, Name: filterName}, filter); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !utils.IsManagedByUs(filter) {
		return nil
	}
	return cli.Delete(ctx, filter)
}
