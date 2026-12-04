/*
Copyright 2023 SPIRE Authors.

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
	"regexp"

	"github.com/spiffe/spire-controller-manager/pkg/namespace"
	"github.com/spiffe/spire-controller-manager/pkg/reconciler"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// EndpointSliceReconciler reconciles an EndpointSlice object
type EndpointSliceReconciler struct {
	client.Client
	Scheme           *runtime.Scheme
	Triggerer        reconciler.Triggerer
	IgnoreNamespaces []*regexp.Regexp
}

//+kubebuilder:rbac:groups=spire.spiffe.io,resources=clusterspiffeids,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=spire.spiffe.io,resources=clusterspiffeids/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=spire.spiffe.io,resources=clusterspiffeids/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
//+kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *EndpointSliceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, err error) {
	if namespace.IsIgnored(r.IgnoreNamespaces, req.Namespace) {
		return ctrl.Result{}, nil
	}

	log.FromContext(ctx).V(1).Info("Triggering reconciliation")
	r.Triggerer.Trigger()

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *EndpointSliceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&discoveryv1.EndpointSlice{}).
		Complete(r)
}

// endpointSlicePodUIDs returns the UIDs of the Pods referenced by the
// endpoints of an EndpointSlice. It mirrors the set of Pods that the
// deprecated Endpoints API lists under addresses and notReadyAddresses:
// terminating endpoints are skipped unless they are still ready, which is
// only the case when the Service publishes not-ready addresses.
func endpointSlicePodUIDs(endpointSlice *discoveryv1.EndpointSlice) []string {
	var podUIDs []string
	seen := make(map[string]struct{})
	for _, endpoint := range endpointSlice.Endpoints {
		if endpoint.TargetRef == nil || endpoint.TargetRef.Kind != "Pod" || endpoint.TargetRef.UID == "" {
			continue
		}
		if isTrue(endpoint.Conditions.Terminating) && !isTrue(endpoint.Conditions.Ready) {
			continue
		}
		uid := string(endpoint.TargetRef.UID)
		if _, ok := seen[uid]; ok {
			continue
		}
		seen[uid] = struct{}{}
		podUIDs = append(podUIDs, uid)
	}
	return podUIDs
}

func isTrue(b *bool) bool {
	return b != nil && *b
}
