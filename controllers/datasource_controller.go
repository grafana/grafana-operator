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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	"github.com/grafana/grafana-openapi-client-go/client/datasources"
	"github.com/grafana/grafana-openapi-client-go/models"
	"github.com/itchyny/gojq"
	"github.com/spyzhov/ajson"

	genapi "github.com/grafana/grafana-openapi-client-go/client"
	"github.com/grafana/grafana-openapi-client-go/client/enterprise"
	grafanaclient "github.com/grafana/grafana-operator/v5/controllers/client"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/grafana/grafana-operator/v5/api/v1beta1"
)

const (
	conditionDatasourceSynchronized = "DatasourceSynchronized"
	conditionReasonInvalidModel     = "InvalidModel"

	LogMsgBuildingDatasourceAPIModel = "building datasource model"
	LogMsgDeletingOldDatasourceUID   = "failed to delete datasource with the old uid"
)

// GrafanaDatasourceReconciler reconciles a GrafanaDatasource object
type GrafanaDatasourceReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Cfg    *Config
}

func (r *GrafanaDatasourceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithName("GrafanaDatasourceReconciler")
	ctx = logf.IntoContext(ctx, log)

	cr := &v1beta1.GrafanaDatasource{}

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

	instances, err := GetScopedMatchingInstances(ctx, r.Client, cr)
	if err != nil {
		cr.Status.NoMatchingInstances = true
		setNoMatchingInstancesCondition(&cr.Status.Conditions, cr.Generation, err)
		meta.RemoveStatusCondition(&cr.Status.Conditions, conditionDatasourceSynchronized)
		log.Error(err, LogMsgGettingInstances)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgGettingInstances, err)
	}

	if len(instances) == 0 {
		cr.Status.NoMatchingInstances = true
		setNoMatchingInstancesCondition(&cr.Status.Conditions, cr.Generation, err)
		meta.RemoveStatusCondition(&cr.Status.Conditions, conditionDatasourceSynchronized)
		log.Error(ErrNoMatchingInstances, LogMsgNoMatchingInstances)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgNoMatchingInstances, ErrNoMatchingInstances)
	}

	cr.Status.NoMatchingInstances = false
	removeNoMatchingInstance(&cr.Status.Conditions)
	log.V(1).Info(DbgMsgFoundMatchingInstances, "count", len(instances))

	uid := cr.GetGrafanaUID()
	log = log.WithValues("uid", uid)
	ctx = logf.IntoContext(ctx, log)

	if cr.IsUpdatedUID() {
		log.Info(LogMsgDeletingOldDatasourceUID, "uid", cr.Status.UID)

		if err := r.deleteOldDatasource(ctx, cr); err != nil {
			log.Error(err, "failed to delete datasource with the old uid", "uid", cr.Status.UID)
			return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgDeletingOldDatasourceUID, err)
		}

		// Clean up uid, so further reconcilications can track changes there
		cr.Status.UID = ""

		// Requeue after a short delay to let the cache observe the status update
		return ctrl.Result{RequeueAfter: RequeueDelay}, nil
	}

	model, err := r.buildDatasourceModel(ctx, cr)
	if err != nil {
		setInvalidSpec(&cr.Status.Conditions, cr.Generation, conditionReasonInvalidModel, err.Error())
		meta.RemoveStatusCondition(&cr.Status.Conditions, conditionDatasourceSynchronized)
		log.Error(err, LogMsgBuildingDatasourceAPIModel)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgBuildingDatasourceAPIModel, err)
	}

	patches, patchEnvironment, err := r.preparePatch(ctx, cr)
	if err != nil {
		setInvalidSpec(&cr.Status.Conditions, cr.Generation, conditionReasonInvalidPatch, err.Error())
		meta.RemoveStatusCondition(&cr.Status.Conditions, conditionDatasourceSynchronized)
		log.Error(err, LogMsgPreparingPatch)

		return ctrl.Result{}, err
	}

	removeInvalidSpec(&cr.Status.Conditions)

	pluginErrors := make(map[string]string)
	applyErrors := make(map[string]string)

	var hash string

	for _, grafana := range instances {
		if grafana.IsInternal() {
			// first reconcile the plugins
			// append the requested datasources to a configmap from where the
			// grafana reconciler will pick them up
			err = ReconcilePlugins(ctx, r.Client, r.Scheme, &grafana, cr.Spec.Plugins, cr.GetPluginConfigMapKey(), cr.GetPluginConfigMapDeprecatedKey())
			if err != nil {
				pluginErrors[fmt.Sprintf("%s/%s", grafana.Namespace, grafana.Name)] = err.Error()
			}
		}

		var datasource *models.UpdateDataSourceCommand

		datasource, hash, err = renderDatasource(log, &grafana, cr, model, patches, patchEnvironment)
		if err != nil {
			applyErrors[fmt.Sprintf("%s/%s", grafana.Namespace, grafana.Name)] = err.Error()

			continue
		}

		// then import the datasource into the matching grafana instances
		err = r.onDatasourceCreated(ctx, &grafana, cr, datasource, hash)
		if err != nil {
			applyErrors[fmt.Sprintf("%s/%s", grafana.Namespace, grafana.Name)] = err.Error()
		}
	}

	if len(pluginErrors) > 0 {
		err := fmt.Errorf(FmtStrApplyErrors, pluginErrors)
		log.Error(err, "failed to apply plugins to all instances")
	}

	allApplyErrors := mergeReconcileErrors(applyErrors, pluginErrors)

	condition := buildSynchronizedCondition("Datasource", conditionDatasourceSynchronized, cr.Generation, allApplyErrors, len(instances))
	meta.SetStatusCondition(&cr.Status.Conditions, condition)

	if len(allApplyErrors) > 0 {
		err = fmt.Errorf(FmtStrApplyErrors, allApplyErrors)
		log.Error(err, LogMsgApplyErrors)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgApplyErrors, err)
	}

	cr.Status.Hash = hash
	cr.Status.LastMessage = "" //nolint:staticcheck
	cr.Status.UID = cr.GetGrafanaUID()
	cr.Status.CacheManaged = cr.Spec.Cache != nil

	return ctrl.Result{RequeueAfter: r.Cfg.requeueAfter(cr.Spec.ResyncPeriod)}, nil
}

func (r *GrafanaDatasourceReconciler) deleteOldDatasource(ctx context.Context, cr *v1beta1.GrafanaDatasource) error {
	log := logf.FromContext(ctx)
	log.Info("Finalizing GrafanaDatasource")

	instances, err := GetScopedMatchingInstances(ctx, r.Client, cr)
	if err != nil {
		log.Error(err, LogMsgGettingInstances)
		return fmt.Errorf("%s: %w", LogMsgGettingInstances, err)
	}

	for _, grafana := range instances {
		found, uid := grafana.Status.Datasources.Find(cr.Namespace, cr.Name)
		if !found {
			continue
		}

		gClient, err := grafanaclient.NewGeneratedGrafanaClient(ctx, r.Client, &grafana)
		if err != nil {
			return err
		}

		_, err = gClient.Datasources.DeleteDataSourceByUID(*uid) //nolint
		if err != nil {
			if IsNotErrorType[*datasources.DeleteDataSourceByUIDNotFound](err) {
				return fmt.Errorf("deleting datasource to update uid %s: %w", *uid, err)
			}
		}
	}

	return nil
}

func (r *GrafanaDatasourceReconciler) finalize(ctx context.Context, cr *v1beta1.GrafanaDatasource) error {
	log := logf.FromContext(ctx)
	log.Info("Finalizing GrafanaDatasource")

	instances, err := GetScopedMatchingInstances(ctx, r.Client, cr)
	if err != nil {
		return fmt.Errorf("%s: %w", LogMsgGettingInstances, err)
	}

	uid := cr.GetGrafanaUID()

	for _, grafana := range instances {
		gClient, err := grafanaclient.NewGeneratedGrafanaClient(ctx, r.Client, &grafana)
		if err != nil {
			return err
		}

		_, err = gClient.Datasources.DeleteDataSourceByUID(uid) //nolint:errcheck
		if err != nil {
			if IsNotErrorType[*datasources.DeleteDataSourceByUIDNotFound](err) {
				return fmt.Errorf("deleting datasource %s: %w", uid, err)
			}
		}

		if grafana.IsInternal() {
			err = ReconcilePlugins(ctx, r.Client, r.Scheme, &grafana, nil, cr.GetPluginConfigMapKey(), cr.GetPluginConfigMapDeprecatedKey())
			if err != nil {
				return fmt.Errorf("reconciling plugins: %w", err)
			}
		}

		// Update grafana instance Status
		err = grafana.RemoveNamespacedResource(ctx, r.Client, cr)
		if err != nil {
			return err
		}
	}

	return nil
}

func (r *GrafanaDatasourceReconciler) onDatasourceCreated(ctx context.Context, grafana *v1beta1.Grafana, cr *v1beta1.GrafanaDatasource, datasource *models.UpdateDataSourceCommand, hash string) error {
	if grafana.IsExternal() && cr.Spec.Plugins != nil {
		return fmt.Errorf("external grafana instances don't support plugins, please remove spec.plugins from your datasource cr")
	}

	if cr.Spec.Datasource == nil {
		return nil
	}

	gClient, err := grafanaclient.NewGeneratedGrafanaClient(ctx, r.Client, grafana)
	if err != nil {
		return err
	}

	exists, uid, err := r.Exists(gClient, datasource.UID, datasource.Name)
	if err != nil {
		return err
	}

	if exists && cr.Unchanged(hash) {
		return nil
	}

	encoded, err := json.Marshal(datasource)
	if err != nil {
		return fmt.Errorf("representing datasource as JSON: %w", err)
	}

	if exists {
		var body models.UpdateDataSourceCommand
		if err := json.Unmarshal(encoded, &body); err != nil {
			return fmt.Errorf("representing data source as update command: %w", err)
		}

		datasource.UID = uid
		_, err := gClient.Datasources.UpdateDataSourceByUID(datasource.UID, &body) //nolint
		if err != nil {
			return err
		}
	} else {
		var body models.AddDataSourceCommand
		if err := json.Unmarshal(encoded, &body); err != nil {
			return fmt.Errorf("representing data source as create command: %w", err)
		}
		_, err = gClient.Datasources.AddDataSource(&body) //nolint
		if err != nil {
			return err
		}
	}

	if err := r.applyCacheConfig(ctx, gClient, cr, datasource); err != nil {
		return err
	}

	// Update grafana instance Status
	return grafana.AddNamespacedResource(ctx, r.Client, cr, cr.NamespacedResource())
}

func (r *GrafanaDatasourceReconciler) applyCacheConfig(ctx context.Context, gClient *genapi.GrafanaHTTPAPI, cr *v1beta1.GrafanaDatasource, datasource *models.UpdateDataSourceCommand) error {
	var dsType *string
	if datasource.Type != "" {
		dsType = &datasource.Type
	}

	cache := cr.Spec.Cache
	if cache == nil {
		if !cr.Status.CacheManaged {
			return nil
		}

		params := enterprise.NewDisableDataSourceCacheParamsWithContext(ctx).
			WithDataSourceUID(datasource.UID).
			WithDataSourceType(dsType)

		_, err := gClient.Enterprise.DisableDataSourceCache(params) //nolint:errcheck
		if err != nil {
			return fmt.Errorf("disabling datasource cache: %w", err)
		}

		return nil
	}

	params := enterprise.NewSetDataSourceCacheConfigParamsWithContext(ctx).
		WithDataSourceUID(datasource.UID).
		WithDataSourceType(dsType).
		WithBody(&models.CacheConfigSetter{
			DataSourceUID:  datasource.UID,
			Enabled:        cache.Enabled,
			UseDefaultTTL:  cache.UseDefaultTTL,
			TTLQueriesMs:   cache.TTLQueriesMs,
			TTLResourcesMs: cache.TTLResourcesMs,
		})

	_, err := gClient.Enterprise.SetDataSourceCacheConfig(params) //nolint:errcheck
	if err != nil {
		return fmt.Errorf("configuring datasource cache: %w", err)
	}

	return nil
}

func (r *GrafanaDatasourceReconciler) Exists(gClient *genapi.GrafanaHTTPAPI, uid, name string) (bool, string, error) {
	items, err := gClient.Datasources.GetDataSources()
	if err != nil {
		return false, "", fmt.Errorf("fetching data sources: %w", err)
	}

	for _, datasource := range items.Payload {
		if datasource.UID == uid || datasource.Name == name {
			return true, datasource.UID, nil
		}
	}

	return false, "", nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *GrafanaDatasourceReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// Index the datasources by the Secret references they (may) point at.
	if err := mgr.GetCache().IndexField(ctx, &v1beta1.GrafanaDatasource{}, secretIndexKey,
		r.secretIndexer()); err != nil {
		return fmt.Errorf("failed setting secret index fields: %w", err)
	}

	// Index the datasources by the ConfigMap references they (may) point at.
	if err := mgr.GetCache().IndexField(ctx, &v1beta1.GrafanaDatasource{}, configMapIndexKey,
		r.configMapIndexer()); err != nil {
		return fmt.Errorf("failed setting configmap index fields: %w", err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.GrafanaDatasource{}, builder.WithPredicates(
			ignoreStatusUpdates(),
		)).
		Watches(
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(
				r.generateRequestsForRelatedCRs(configMapIndexKey),
			),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(
				r.generateRequestsForRelatedCRs(secretIndexKey),
			),
		).
		Complete(r)
}

func (r *GrafanaDatasourceReconciler) secretIndexer() func(o client.Object) []string {
	return func(o client.Object) []string {
		datasource, ok := o.(*v1beta1.GrafanaDatasource)
		if !ok {
			panic(fmt.Sprintf("Expected a GrafanaDatasource, got %T", o))
		}

		var secretRefs []string

		for _, valueFrom := range datasource.Spec.ValuesFrom {
			if valueFrom.ValueFrom.SecretKeyRef != nil {
				secretRefs = append(secretRefs, fmt.Sprintf("%s/%s", datasource.Namespace, valueFrom.ValueFrom.SecretKeyRef.Name))
			}
		}

		return secretRefs
	}
}

func (r *GrafanaDatasourceReconciler) configMapIndexer() func(o client.Object) []string {
	return func(o client.Object) []string {
		datasource, ok := o.(*v1beta1.GrafanaDatasource)
		if !ok {
			panic(fmt.Sprintf("Expected a GrafanaDatasource, got %T", o))
		}

		var configMapRefs []string

		for _, valueFrom := range datasource.Spec.ValuesFrom {
			if valueFrom.ValueFrom.ConfigMapKeyRef != nil {
				configMapRefs = append(configMapRefs, fmt.Sprintf("%s/%s", datasource.Namespace, valueFrom.ValueFrom.ConfigMapKeyRef.Name))
			}
		}

		return configMapRefs
	}
}

func (r *GrafanaDatasourceReconciler) generateRequestsForRelatedCRs(indexKey string) handler.MapFunc {
	return func(ctx context.Context, o client.Object) []reconcile.Request {
		var list v1beta1.GrafanaDatasourceList
		if err := r.List(ctx, &list, client.MatchingFields{
			indexKey: fmt.Sprintf("%s/%s", o.GetNamespace(), o.GetName()),
		}); err != nil {
			logf.FromContext(ctx).Error(err, "failed to list datasources for watch mapping")
			return nil
		}

		reqs := make([]reconcile.Request, 0, len(list.Items))
		for _, cr := range list.Items {
			reqs = append(reqs, reconcile.Request{
				Namespace: cr.Namespace,
				Name:      cr.Name,
			})
		}

		return reqs
	}
}

func (r *GrafanaDatasourceReconciler) buildDatasourceModel(ctx context.Context, cr *v1beta1.GrafanaDatasource) (map[string]any, error) {
	log := logf.FromContext(ctx)
	// Overwrite OrgID to ensure the field is useless
	cr.Spec.Datasource.OrgID = nil

	initialBytes, err := json.Marshal(cr.Spec.Datasource)
	if err != nil {
		return nil, fmt.Errorf("encoding existing datasource model as json: %w", err)
	}

	jsonRoot, err := ajson.Unmarshal(initialBytes)
	if err != nil {
		return nil, fmt.Errorf("parsing marshaled json as abstract json: %w", err)
	}

	if err := jsonRoot.AppendObject("uid", ajson.StringNode("", cr.GetGrafanaUID())); err != nil {
		return nil, fmt.Errorf("overriding uid: %w", err)
	}

	for _, override := range cr.Spec.ValuesFrom {
		val, key, err := getReferencedValue(ctx, r.Client, cr.Namespace, override.ValueFrom)
		if err != nil {
			return nil, fmt.Errorf("getting referenced value: %w", err)
		}

		nodes, err := jsonRoot.JSONPath("$." + override.TargetPath)
		if err != nil {
			return nil, fmt.Errorf("getting nodes to override: %w", err)
		}

		for _, n := range nodes {
			currentValue, err := n.GetString()
			if err != nil {
				return nil, fmt.Errorf("cannot replace non string field: %w", err)
			}

			substitution := strings.ReplaceAll(currentValue, fmt.Sprintf("${%v}", key), val)
			substitution = strings.ReplaceAll(substitution, fmt.Sprintf("$%v", key), val)

			log.V(1).Info("overriding value", "key", override.TargetPath)

			if err := n.SetString(substitution); err != nil {
				return nil, fmt.Errorf("setting new value for field: %w", err)
			}
		}
	}

	newBytes, err := ajson.Marshal(jsonRoot)
	if err != nil {
		return nil, fmt.Errorf("encoding expanded datasource model as json: %w", err)
	}

	var model map[string]any
	if err := json.Unmarshal(newBytes, &model); err != nil {
		return nil, fmt.Errorf("deserializing expanded datasource model: %w", err)
	}

	return model, nil
}

func (r *GrafanaDatasourceReconciler) preparePatch(ctx context.Context, cr *v1beta1.GrafanaDatasource) ([]*gojq.Query, []patchEnvResolver, error) {
	patches, err := ParsePatches(cr.Spec.Patch)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", LogMsgParsingPatches, err)
	}

	if cr.Spec.Patch == nil {
		return patches, []patchEnvResolver{}, nil
	}

	resolvers, err := CollectPatchEnv(ctx, r.Client, cr.Namespace, cr.Spec.Patch.Env)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", LogMsgResolvingPatchEnv, err)
	}

	return patches, resolvers, nil
}

func renderDatasource(log logr.Logger, instance *v1beta1.Grafana, cr *v1beta1.GrafanaDatasource, model map[string]any, patches []*gojq.Query, patchEnvironment []patchEnvResolver) (*models.UpdateDataSourceCommand, string, error) {
	resolvedEnv := make([]string, len(patchEnvironment))

	for idx, resolve := range patchEnvironment {
		var err error

		resolvedEnv[idx], err = resolve(instance)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", LogMsgResolvingPatchEnv, err)
		}
	}

	// Captured before patching
	originalUID := model["uid"]

	patched, err := ApplyPatch(patches, model, resolvedEnv)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", LogMsgApplyingPatch, err)
	}

	preventProhibitedPatch(log, patched, "uid", originalUID)

	return datasourceCommandFromModel(cr, patched)
}

func datasourceCommandFromModel(cr *v1beta1.GrafanaDatasource, model map[string]any) (*models.UpdateDataSourceCommand, string, error) {
	encoded, err := json.Marshal(model)
	if err != nil {
		return nil, "", fmt.Errorf("encoding patched datasource model as json: %w", err)
	}

	// TODO models.DataSource has SecureJsonData field now, verify if below is still true
	// We use UpdateDataSourceCommand here because models.DataSource lacks the SecureJsonData field
	var res models.UpdateDataSourceCommand
	if err = json.Unmarshal(encoded, &res); err != nil {
		return nil, "", fmt.Errorf("deserializing expanded datasource model from json: %w", err)
	}

	// TODO Remove hashing along with the Status.Hash field
	hash := sha256.New()
	hash.Write(encoded)

	// Cache settings are applied through a separate API, but changes to them must still trigger a resync
	if cr.Spec.Cache != nil {
		cacheBytes, err := json.Marshal(cr.Spec.Cache)
		if err != nil {
			return nil, "", fmt.Errorf("encoding datasource cache config as json: %w", err)
		}

		hash.Write(cacheBytes)
	}

	return &res, fmt.Sprintf("%x", hash.Sum(nil)), nil
}
