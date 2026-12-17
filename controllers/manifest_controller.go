/*
Copyright 2022.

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

package controllers

import (
	"context"
	"fmt"

	grafanaclient "github.com/grafana/grafana-operator/v5/controllers/client"
	"github.com/itchyny/gojq"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/grafana/grafana-operator/v5/api/v1beta1"
)

const (
	conditionManifestSynchronized = "ManifestSynchronized"
)

// GrafanaManifestReconciler reconciles a GrafanaManifest object
type GrafanaManifestReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Cfg      *Config
	Recorder events.EventRecorder
}

func (r *GrafanaManifestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithName("GrafanaManifestReconciler")
	ctx = logf.IntoContext(ctx, log)

	cr := &v1beta1.GrafanaManifest{}

	err := r.Get(ctx, req.NamespacedName, cr)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		log.Error(err, LogMsgGettingCR)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgGettingCR, err)
	}

	if cr.GetDeletionTimestamp() != nil {
		// Check if resource needs clean up
		if controllerutil.ContainsFinalizer(cr, grafanaFinalizer) {
			if err := r.finalize(ctx, cr); err != nil {
				log.Error(err, LogMsgRunningFinalizer)
				return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgRunningFinalizer, err)
			}

			if err := removeFinalizer(ctx, r.Client, cr); err != nil {
				log.Error(err, LogMsgRemoveFinalizer)
				return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgRemoveFinalizer, err)
			}
		}

		return ctrl.Result{}, nil
	}

	defer UpdateStatus(ctx, r.Client, cr)

	if cr.Spec.Suspend {
		setSuspended(&cr.Status.Conditions, cr.Generation, conditionReasonApplySuspended)
		return ctrl.Result{}, nil
	}

	removeSuspended(&cr.Status.Conditions)

	patches, err := ParsePatches(cr.Spec.Patch)
	if err != nil {
		setInvalidSpec(&cr.Status.Conditions, cr.Generation, conditionReasonInvalidPatch, err.Error())
		meta.RemoveStatusCondition(&cr.Status.Conditions, conditionManifestSynchronized)

		log.Error(ErrCyclicFolder, LogMsgParsingPatches)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgParsingPatches, err)
	}

	patchEnvironment := []patchEnvResolver{}
	if cr.Spec.Patch != nil {
		patchEnvironment, err = CollectPatchEnv(ctx, r.Client, cr.Namespace, cr.Spec.Patch.Env)
		if err != nil {
			setInvalidSpec(&cr.Status.Conditions, cr.Generation, conditionReasonInvalidPatch, err.Error())
			meta.RemoveStatusCondition(&cr.Status.Conditions, conditionManifestSynchronized)

			log.Error(ErrCyclicFolder, LogMsgResolvingPatchEnv)

			return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgResolvingPatchEnv, err)
		}
	}

	removeInvalidSpec(&cr.Status.Conditions)

	instances, err := GetScopedMatchingInstances(ctx, r.Client, cr)
	if err != nil {
		setNoMatchingInstancesCondition(&cr.Status.Conditions, cr.Generation, err)
		meta.RemoveStatusCondition(&cr.Status.Conditions, conditionManifestSynchronized)

		log.Error(err, LogMsgGettingInstances)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgGettingInstances, err)
	}

	if len(instances) == 0 {
		setNoMatchingInstancesCondition(&cr.Status.Conditions, cr.Generation, err)
		meta.RemoveStatusCondition(&cr.Status.Conditions, conditionManifestSynchronized)

		log.Error(ErrNoMatchingInstances, LogMsgNoMatchingInstances)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgNoMatchingInstances, ErrNoMatchingInstances)
	}

	removeNoMatchingInstance(&cr.Status.Conditions)

	applyErrors := make(map[string]string)

	for _, grafana := range instances {
		err := r.reconcileWithInstance(ctx, &grafana, cr, patches, patchEnvironment)
		if err != nil {
			applyErrors[fmt.Sprintf("%s/%s", grafana.Namespace, grafana.Name)] = err.Error()
		}
	}

	condition := buildSynchronizedCondition("Manifest", conditionManifestSynchronized, cr.Generation, applyErrors, len(instances))
	meta.SetStatusCondition(&cr.Status.Conditions, condition)

	if len(applyErrors) > 0 {
		err = fmt.Errorf(FmtStrApplyErrors, applyErrors)
		log.Error(err, LogMsgApplyErrors)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgApplyErrors, err)
	}

	return ctrl.Result{RequeueAfter: r.Cfg.requeueAfter(cr.Spec.ResyncPeriod)}, nil
}

func (r *GrafanaManifestReconciler) finalize(ctx context.Context, cr *v1beta1.GrafanaManifest) error {
	log := logf.FromContext(ctx)
	log.Info("Finalizing GrafanaManifest")

	instances, err := GetScopedMatchingInstances(ctx, r.Client, cr)
	if err != nil {
		log.Error(err, LogMsgGettingInstances)
		return fmt.Errorf("%s: %w", LogMsgGettingInstances, err)
	}

	for _, instance := range instances {
		cl, err := grafanaclient.NewDynamicClient(ctx, r.Client, &instance)
		if err != nil {
			return fmt.Errorf("building grafana api client: %w", err)
		}

		err = cl.DeleteObj(ctx, cr.Spec.Template.ToUnstructured())
		if err != nil {
			return fmt.Errorf(" resource: %w", err)
		}

		if err := instance.RemoveNamespacedResource(ctx, r.Client, cr); err != nil {
			return fmt.Errorf("removing manifest from Grafana CR status: %w", err)
		}
	}

	return nil
}

func (r *GrafanaManifestReconciler) reconcileWithInstance(ctx context.Context, instance *v1beta1.Grafana, cr *v1beta1.GrafanaManifest, patches []*gojq.Query, env []patchEnvResolver) error {
	log := logf.FromContext(ctx)

	cl, err := grafanaclient.NewDynamicClient(ctx, r.Client, instance)
	if err != nil {
		return fmt.Errorf("building grafana api client: %w", err)
	}

	template := cr.Spec.Template.ToUnstructured()

	resolvedEnv := make([]string, len(env))
	for idx, resolve := range env {
		resolvedEnv[idx], err = resolve(instance)
		if err != nil {
			return fmt.Errorf("resolving environment: %w", err)
		}
	}

	patchedRaw, err := ApplyPatch(patches, template.Object, resolvedEnv)
	if err != nil {
		return fmt.Errorf("failed to apply patch: %w", err)
	}

	patched := &unstructured.Unstructured{
		Object: patchedRaw,
	}

	recordProhibitedPatch := func(name string) {
		log.Info("Prevented prohibited patch of restricted field", "field", name)
		r.Recorder.Eventf(cr, nil, corev1.EventTypeWarning, "ProhibitedPatchDetected", "ReplacedMetadata", "Patch modified a restricted field '%s', restored original value", name)
	}

	if patched.GetName() != template.GetName() {
		recordProhibitedPatch("metadata.name")
		patched.SetName(template.GetName())
	}

	if patched.GetNamespace() != template.GetNamespace() {
		recordProhibitedPatch("metadata.namespace")
		patched.SetNamespace(template.GetNamespace())
	}

	if patched.GetAPIVersion() != template.GetAPIVersion() {
		recordProhibitedPatch("apiVersion")
		patched.SetAPIVersion(template.GetAPIVersion())
	}

	if patched.GetKind() != template.GetKind() {
		recordProhibitedPatch("kind")
		patched.SetKind(template.GetKind())
	}

	if err := cl.Apply(ctx, patched); err != nil {
		return fmt.Errorf("applying resource: %w", err)
	}
	// Update grafana instance Status
	return instance.AddNamespacedResource(ctx, r.Client, cr, cr.NamespacedResource())
}

// SetupWithManager sets up the controller with the Manager.
func (r *GrafanaManifestReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	const (
		secretIndexKey    string = ".metadata.secret"
		configMapIndexKey string = ".metadata.configMap"
	)

	if err := mgr.GetCache().IndexField(ctx, &v1beta1.GrafanaManifest{}, secretIndexKey,
		r.indexSecretSource()); err != nil {
		return fmt.Errorf("failed setting secret index fields: %w", err)
	}

	if err := mgr.GetCache().IndexField(ctx, &v1beta1.GrafanaManifest{}, configMapIndexKey,
		r.indexConfigMapSource()); err != nil {
		return fmt.Errorf("failed setting configmap index fields: %w", err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.GrafanaManifest{}).
		WithEventFilter(ignoreStatusUpdates()).
		Watches(
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.requestsForChangeByField(configMapIndexKey)),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.requestsForChangeByField(secretIndexKey)),
		).
		Complete(r)
}

func (r *GrafanaManifestReconciler) indexConfigMapSource() func(o client.Object) []string {
	return func(o client.Object) []string {
		cr, ok := o.(*v1beta1.GrafanaManifest)
		if !ok {
			panic(fmt.Sprintf("Expected a GrafanaManifest, got %T", o))
		}

		if cr.Spec.Patch == nil {
			return []string{}
		}

		var configMapRefs []string

		for _, e := range cr.Spec.Patch.Env {
			if e.ValueFrom.ConfigMapKeyRef != nil {
				ref := fmt.Sprintf("%s/%s", cr.Namespace, e.ValueFrom.ConfigMapKeyRef.Name)
				configMapRefs = append(configMapRefs, ref)
			}
		}

		return configMapRefs
	}
}

func (r *GrafanaManifestReconciler) indexSecretSource() func(o client.Object) []string {
	return func(o client.Object) []string {
		cr, ok := o.(*v1beta1.GrafanaManifest)
		if !ok {
			panic(fmt.Sprintf("Expected a GrafanaManifest, got %T", o))
		}

		if cr.Spec.Patch == nil {
			return []string{}
		}

		var secretRefs []string

		for _, e := range cr.Spec.Patch.Env {
			if e.ValueFrom.SecretKeyRef != nil {
				ref := fmt.Sprintf("%s/%s", cr.Namespace, e.ValueFrom.SecretKeyRef.Name)
				secretRefs = append(secretRefs, ref)
			}
		}

		return secretRefs
	}
}

func (r *GrafanaManifestReconciler) requestsForChangeByField(indexKey string) handler.MapFunc {
	return func(ctx context.Context, o client.Object) []reconcile.Request {
		var list v1beta1.GrafanaManifestList
		if err := r.List(ctx, &list, client.MatchingFields{
			indexKey: fmt.Sprintf("%s/%s", o.GetNamespace(), o.GetName()),
		}); err != nil {
			logf.FromContext(ctx).Error(err, "failed to list manifests for watch mapping")
			return nil
		}

		var reqs []reconcile.Request
		for _, cr := range list.Items {
			reqs = append(reqs, reconcile.Request{
				Namespace: cr.Namespace,
				Name:      cr.Name,
			})
		}

		return reqs
	}
}
