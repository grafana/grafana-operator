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
	"net/http"
	"reflect"
	"slices"
	"strings"
	"uuid"

	"github.com/go-logr/logr"
	genapi "github.com/grafana/grafana-openapi-client-go/client"
	"github.com/grafana/grafana-openapi-client-go/client/dashboards"
	"github.com/grafana/grafana-openapi-client-go/client/folders"
	"github.com/grafana/grafana-openapi-client-go/client/search"
	"github.com/grafana/grafana-openapi-client-go/models"
	"github.com/grafana/grafana-operator/v5/api/v1beta1"
	grafanaclient "github.com/grafana/grafana-operator/v5/controllers/client"
	"github.com/grafana/grafana-operator/v5/controllers/content"
	"github.com/itchyny/gojq"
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
)

const (
	conditionDashboardSynchronized        = "DashboardSynchronized"
	conditionReasonInvalidModelResolution = "InvalidModelResolution"

	LogMsgResolvingDashboardContents      = "error resolving dashboard contents"
	LogMsgGettingPublicSharing            = "failed to get existing public dashboard share configuration from Grafana"
	LogMsgSyncingPublicSharing            = "failed to sync public dashboard share configuration to Grafana"
	LogMsgDeletingPublicSharing           = "failed to delete public dashboard share from Grafana"
	LogMsgRemovingPublicSharingAnnotation = "removing 'operator.grafana.com/public-sharing' annotation from GrafanaDashboard CR"
	LogMsgParsingResourceUID              = "failed to parse .metadata.UID to use as the accessToken"

	// Used to track whether if a publicSharing configuration was proper finalized.
	// Removed once all instances have synchronized successfully.
	annotationSyncedPublicSharing = "operator.grafana.com/public-sharing"
)

// GrafanaDashboardReconciler reconciles a GrafanaDashboard object
type GrafanaDashboardReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Cfg    *Config
}

func (r *GrafanaDashboardReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) { //nolint:gocyclo
	log := logf.FromContext(ctx).WithName("GrafanaDashboardReconciler")
	ctx = logf.IntoContext(ctx, log)

	cr := &v1beta1.GrafanaDashboard{}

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
		meta.RemoveStatusCondition(&cr.Status.Conditions, conditionDashboardSynchronized)
		log.Error(err, LogMsgGettingInstances)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgGettingInstances, err)
	}

	if len(instances) == 0 {
		cr.Status.NoMatchingInstances = true
		setNoMatchingInstancesCondition(&cr.Status.Conditions, cr.Generation, err)
		meta.RemoveStatusCondition(&cr.Status.Conditions, conditionDashboardSynchronized)
		log.Error(ErrNoMatchingInstances, LogMsgNoMatchingInstances)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgNoMatchingInstances, ErrNoMatchingInstances)
	}

	cr.Status.NoMatchingInstances = false
	removeNoMatchingInstance(&cr.Status.Conditions)
	log.V(1).Info(DbgMsgFoundMatchingInstances, "count", len(instances))

	// Retrieving the model before the loop ensures to exit early in case of failure and not fail once per matching instance
	resolver := content.NewResolver(cr, r.Client)

	dashboardModel, hash, err := resolver.Resolve(ctx)
	if err != nil {
		// Resolve has a lot of failure cases.
		// fetch content errors could be a temporary network issue but would result in an InvalidSpec condition
		setInvalidSpec(&cr.Status.Conditions, cr.Generation, conditionReasonInvalidModelResolution, err.Error())
		meta.RemoveStatusCondition(&cr.Status.Conditions, conditionDashboardSynchronized)
		log.Error(err, LogMsgResolvingDashboardContents)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgResolvingDashboardContents, err)
	}

	// v2 documents contain "apiVersion" or "kind" at the root; classic dashboards never do.
	// Accepting them would silently delete the existing dashboard. Use GrafanaManifest instead.
	for _, key := range []string{"apiVersion", "kind"} {
		if _, found := dashboardModel[key]; found {
			msg := fmt.Sprintf("spec.json contains %q indicating a v2 resource; GrafanaDashboard only accepts classic dashboard JSON, use GrafanaManifest for v2 resources", key)
			setInvalidSpec(&cr.Status.Conditions, cr.Generation, conditionReasonInvalidModelResolution, msg)
			meta.RemoveStatusCondition(&cr.Status.Conditions, conditionDashboardSynchronized)
			log.Error(fmt.Errorf("%s", msg), "unsupported dashboard format")

			return ctrl.Result{}, nil
		}
	}

	dto, err := r.getPublicSharingDTO(cr)
	if err != nil {
		// Should almost never happen
		log.Error(err, LogMsgParsingResourceUID)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgParsingResourceUID, err)
	}

	removeInvalidSpec(&cr.Status.Conditions)

	uid := fmt.Sprintf("%s", dashboardModel["uid"])
	log = log.WithValues("uid", uid)
	ctx = logf.IntoContext(ctx, log)

	// Garbage collection for a case where dashboard uid get changed, dashboard creation is expected to happen in a separate reconcilication cycle
	if content.IsUpdatedUID(cr, uid) {
		log.Info("dashboard uid got updated, deleting dashboards with the old uid")

		if err := r.finalize(ctx, cr); err != nil {
			return ctrl.Result{}, err
		}

		// Clean up uid, so further reconciliations can track changes there
		cr.Status.UID = ""

		// Requeue after a short delay to let the cache observe the status update
		return ctrl.Result{RequeueAfter: RequeueDelay}, nil
	}

	folderUID, err := getFolderUID(ctx, r.Client, cr)
	if err != nil {
		log.Error(err, LogMsgResolvingFolderUID)
		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgResolvingFolderUID, err)
	}

	patches, err := ParsePatches(cr.Spec.Patch)
	if err != nil {
		setInvalidSpec(&cr.Status.Conditions, cr.Generation, conditionReasonInvalidPatch, err.Error())
		meta.RemoveStatusCondition(&cr.Status.Conditions, conditionDashboardSynchronized)
		log.Error(err, LogMsgParsingPatches)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgParsingPatches, err)
	}

	patchEnvironment := []patchEnvResolver{}
	if cr.Spec.Patch != nil {
		patchEnvironment, err = CollectPatchEnv(ctx, r.Client, cr.Namespace, cr.Spec.Patch.Env)
		if err != nil {
			setInvalidSpec(&cr.Status.Conditions, cr.Generation, conditionReasonInvalidPatch, err.Error())
			meta.RemoveStatusCondition(&cr.Status.Conditions, conditionDashboardSynchronized)
			log.Error(err, LogMsgResolvingPatchEnv)

			return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgResolvingPatchEnv, err)
		}
	}

	applyHomeErrors := make(map[string]string)
	publicShareErrors := make(map[string]string)
	pluginErrors := make(map[string]string)
	applyErrors := make(map[string]string)

	for _, grafana := range instances {
		if grafana.IsInternal() {
			// first reconcile the plugins
			// append the requested dashboards to a configmap from where the
			// grafana reconciler will pick them up
			err = ReconcilePlugins(ctx, r.Client, r.Scheme, &grafana, cr.Spec.Plugins, cr.GetPluginConfigMapKey(), cr.GetPluginConfigMapDeprecatedKey())
			if err != nil {
				pluginErrors[fmt.Sprintf("%s/%s", grafana.Namespace, grafana.Name)] = err.Error()
			}
		}

		// then import the dashboard into the matching grafana instances
		err = r.reconcileWithInstance(ctx, &grafana, cr, dashboardModel, folderUID, patches, patchEnvironment)
		if err != nil {
			applyErrors[fmt.Sprintf("%s/%s", grafana.Namespace, grafana.Name)] = err.Error()
		}

		// then reconcile the public share config
		err = r.reconcilePublicSharing(ctx, &grafana, cr, dto, uid)
		if err != nil {
			publicShareErrors[fmt.Sprintf("%s/%s", grafana.Namespace, grafana.Name)] = err.Error()
		}

		if grafana.Spec.Preferences != nil && uid == grafana.Spec.Preferences.HomeDashboardUID {
			err = r.UpdateHomeDashboard(ctx, &grafana, uid, cr)
			if err != nil {
				applyHomeErrors[fmt.Sprintf("%s/%s", grafana.Namespace, grafana.Name)] = err.Error()
			}
		}
	}

	if len(pluginErrors) > 0 {
		err := fmt.Errorf(FmtStrApplyErrors, pluginErrors)
		log.Error(err, "failed to apply plugins to all instances")
	}

	if len(publicShareErrors) > 0 {
		err := fmt.Errorf(FmtStrApplyErrors, publicShareErrors)
		log.Error(err, "failed to apply public dashboard share to all instances")
	}

	if len(applyHomeErrors) > 0 {
		err := fmt.Errorf(FmtStrApplyErrors, applyHomeErrors)
		log.Error(err, "failed to apply home dashboards to all instances")
	}

	allApplyErrors := mergeReconcileErrors(applyErrors, pluginErrors, publicShareErrors, applyHomeErrors)

	condition := buildSynchronizedCondition("Dashboard", conditionDashboardSynchronized, cr.Generation, allApplyErrors, len(instances))
	meta.SetStatusCondition(&cr.Status.Conditions, condition)

	if len(allApplyErrors) > 0 {
		err = fmt.Errorf(FmtStrApplyErrors, allApplyErrors)
		log.Error(err, LogMsgApplyErrors)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgApplyErrors, err)
	}

	// Delete annotation from GrafanaDashboard
	if cr.Spec.PublicSharing == nil && cr.Annotations != nil {
		err := removeAnnotation(ctx, r.Client, cr, annotationSyncedPublicSharing)
		if err != nil {
			log.Error(err, LogMsgRemovingPublicSharingAnnotation)

			return ctrl.Result{}, fmt.Errorf("%s: %w", LogMsgRemovingPublicSharingAnnotation, err)
		}
	}

	cr.Status.Hash = hash
	cr.Status.UID = uid

	if cr.Spec.PublicSharing != nil {
		cr.Status.PublicSharingPath = fmt.Sprintf("/public-dashboards/%s", dto.AccessToken)
	}

	if err := resolver.UpdateCache(dashboardModel); err != nil {
		log.Error(err, LogMsgUpdateCache)
	}

	return ctrl.Result{RequeueAfter: r.Cfg.requeueAfter(cr.Spec.ResyncPeriod)}, nil
}

func (r *GrafanaDashboardReconciler) finalize(ctx context.Context, cr *v1beta1.GrafanaDashboard) error {
	log := logf.FromContext(ctx)
	log.Info("Finalizing GrafanaDashboard")

	uid := content.GetGrafanaUID(cr, cr.Status.UID)

	instances, err := GetScopedMatchingInstances(ctx, r.Client, cr)
	if err != nil {
		log.Error(err, LogMsgGettingInstances)
		return fmt.Errorf("%s: %w", LogMsgGettingInstances, err)
	}

	for _, grafana := range instances {
		gClient, err := grafanaclient.NewGeneratedGrafanaClient(ctx, r.Client, &grafana)
		if err != nil {
			return fmt.Errorf("creating grafana http client: %w", err)
		}

		isCleanupInGrafanaRequired := true

		resp, err := gClient.Dashboards.GetDashboardByUID(uid)
		if err != nil {
			if IsNotErrorType[*dashboards.GetDashboardByUIDNotFound](err) {
				return fmt.Errorf("fetching dashboard from instance: %w", err)
			}

			isCleanupInGrafanaRequired = false
		}

		if isCleanupInGrafanaRequired {
			var dash *models.DashboardFullWithMeta
			if resp != nil {
				dash = resp.GetPayload()
			}

			_, err = gClient.Dashboards.DeleteDashboardByUID(uid) //nolint:errcheck
			if err != nil {
				if IsNotErrorType[*dashboards.DeleteDashboardByUIDNotFound](err) {
					return fmt.Errorf("deleting dashboard from instance: %w", err)
				}
			}

			if dash != nil && dash.Meta != nil && dash.Meta.FolderUID != "" && cr.Spec.FolderRef == "" && cr.Spec.FolderUID == "" {
				log.V(1).Info("Folder qualifies for deletion, checking if empty")

				resp, err := r.DeleteFolderIfEmpty(gClient, dash.Meta.FolderUID)
				if err != nil {
					return fmt.Errorf("deleting empty parent folder from instance: %w", err)
				}

				switch resp.StatusCode {
				case http.StatusOK:
					log.Info("unused folder successfully removed")
				case 432:
					log.Info("folder still in use by other dashboards, libraryPanels, or alertrules")
				}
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
			return fmt.Errorf("removing dashboard from grafana cr: %w", err)
		}
	}

	return nil
}

func (r *GrafanaDashboardReconciler) reconcileWithInstance(ctx context.Context, grafana *v1beta1.Grafana, cr *v1beta1.GrafanaDashboard, dashboardModel map[string]any, folderUID string, patches []*gojq.Query, patchEnvironment []patchEnvResolver) error {
	log := logf.FromContext(ctx)

	if grafana.IsExternal() && cr.Spec.Plugins != nil {
		return fmt.Errorf("external grafana instances don't support plugins, please remove spec.plugins from your dashboard cr")
	}

	// Captured before patching
	uid := fmt.Sprintf("%s", dashboardModel["uid"])

	resolvedEnv := make([]string, len(patchEnvironment))

	for idx, resolve := range patchEnvironment {
		var err error

		resolvedEnv[idx], err = resolve(grafana)
		if err != nil {
			return fmt.Errorf("%s: %w", LogMsgResolvingPatchEnv, err)
		}
	}

	dashboardModel, err := ApplyPatch(patches, dashboardModel, resolvedEnv)
	if err != nil {
		return fmt.Errorf("%s: %w", LogMsgApplyingPatch, err)
	}

	preventProhibitedPatch(log, dashboardModel, "uid", uid)

	gClient, err := grafanaclient.NewGeneratedGrafanaClient(ctx, r.Client, grafana)
	if err != nil {
		return fmt.Errorf("creating grafana http client: %w", err)
	}

	if folderUID == "" {
		folderUID, err = r.GetOrCreateFolder(gClient, cr)
		if err != nil {
			return err
		}
	}

	title := fmt.Sprintf("%s", dashboardModel["title"])

	remoteUID, dashWithMeta, err := r.getRemoteDashboard(gClient, uid, title, folderUID, cr.Spec.CustomUID == "")
	if err != nil {
		return err
	}

	exists := dashWithMeta != nil
	if exists && (remoteUID != uid || dashWithMeta.Payload.Meta.FolderUID != folderUID) {
		// If there's already a dashboard with the same title in the same folder, grafana preserves that dashboard's uid, so we should remove it first
		log.Info("found dashboard with the same title (in the same folder) but different uid, removing the dashboard before recreating it with a new uid")

		_, err = gClient.Dashboards.DeleteDashboardByUID(remoteUID) //nolint:errcheck
		if err != nil {
			if IsNotErrorType[*dashboards.DeleteDashboardByUIDNotFound](err) {
				return err
			}
		}

		exists = false
	}

	matchesStateInGrafana, err := r.matchesStateInGrafana(exists, dashboardModel, dashWithMeta)
	if err != nil {
		return err
	}

	if matchesStateInGrafana {
		log.V(1).Info("dashboard hasn't changed, skipping update")
		return grafana.AddNamespacedResource(ctx, r.Client, cr, cr.NamespacedResource(uid))
	}

	log.V(1).Info("updating dashboard in grafana instance")

	resp, err := gClient.Dashboards.PostDashboard(&models.SaveDashboardCommand{
		Dashboard: dashboardModel,
		FolderUID: folderUID,
		Overwrite: true,
	})
	if err != nil {
		log.Error(err, "failed to update dashboard in grafana instance")
		return err
	}

	payload := resp.GetPayload()

	if payload.Status == nil || *payload.Status != "success" {
		return apierrors.NewBadRequest(fmt.Sprintf("error creating dashboard, status was %v", payload.Status))
	}

	// Update grafana instance Status
	return grafana.AddNamespacedResource(ctx, r.Client, cr, cr.NamespacedResource(uid))
}

func preventProhibitedPatch(log logr.Logger, dashboardModel map[string]any, field string, original any) {
	if dashboardModel[field] == original {
		return
	}

	log.Info("Prevented prohibited patch of restricted field", "field", field)

	dashboardModel[field] = original
}

func (r *GrafanaDashboardReconciler) reconcilePublicSharing(ctx context.Context, grafana *v1beta1.Grafana, cr *v1beta1.GrafanaDashboard, dto *models.PublicDashboardDTO, dashUID string) error {
	log := logf.FromContext(ctx).WithName("PublicSharing")

	gClient, err := grafanaclient.NewGeneratedGrafanaClient(ctx, r.Client, grafana)
	if err != nil {
		return err
	}

	// Early check if public sharing should be deleted or ignored entirely
	if cr.Spec.PublicSharing == nil {
		if cr.Annotations == nil || cr.Annotations[annotationSyncedPublicSharing] == "" {
			log.V(1).Info("public dashboard share unchanged, skipping update")
			return nil
		}

		shareUID := cr.Annotations[annotationSyncedPublicSharing]
		log.Info("deleting public dashboard share from Grafana", "uid", shareUID)

		_, err := gClient.Dashboards.DeletePublicDashboardWithParams(&dashboards.DeletePublicDashboardParams{ //nolint:errcheck
			DashboardUID: dashUID,
			UID:          shareUID,
			Context:      ctx,
		})
		if err != nil {
			log.Error(err, LogMsgDeletingPublicSharing, "publicSharingUID", shareUID)
			return fmt.Errorf("%s: %w", LogMsgDeletingPublicSharing, err)
		}

		return nil
	}

	log.V(1).Info("retrieving public dashboard share from Grafana")

	exists := true

	shareMeta, err := gClient.Dashboards.GetPublicDashboardWithParams(&dashboards.GetPublicDashboardParams{
		DashboardUID: dashUID,
		Context:      ctx,
	})
	if err != nil {
		if IsNotErrorType[*dashboards.GetPublicDashboardNotFound](err) {
			log.Error(err, LogMsgGettingPublicSharing)
			return fmt.Errorf("%s: %w", LogMsgGettingPublicSharing, err)
		}

		exists = false
	}

	if exists {
		publicSharingMatchesStateInGrafana, requiresRecreate := r.publicSharingMatchesStateInGrafana(cr, dto, shareMeta)
		if publicSharingMatchesStateInGrafana {
			log.V(1).Info("skipping public dashboard share from Grafana")
			return addAnnotation(ctx, r.Client, cr, annotationSyncedPublicSharing, dto.UID)
		}

		// Update as only mutable fields changed
		if !requiresRecreate {
			log.Info("updating public dashboard share in Grafana")

			_, err = gClient.Dashboards.UpdatePublicDashboard(&dashboards.UpdatePublicDashboardParams{ //nolint:errcheck
				Body:         dto,
				UID:          dto.UID,
				DashboardUID: dashUID,
				Context:      ctx,
			})
			if err != nil {
				log.Error(err, LogMsgSyncingPublicSharing)
				return fmt.Errorf("%s: %w", LogMsgSyncingPublicSharing, err)
			}

			return addAnnotation(ctx, r.Client, cr, annotationSyncedPublicSharing, dto.UID)
		}

		log.Info("deleting public dashboard share from Grafana due to uid or accessToken mismatch")

		_, err = gClient.Dashboards.DeletePublicDashboardWithParams(&dashboards.DeletePublicDashboardParams{ //nolint:errcheck
			DashboardUID: dashUID,
			UID:          shareMeta.Payload.UID,
			Context:      ctx,
		})
		if err != nil {
			log.Error(err, LogMsgDeletingPublicSharing)
			return fmt.Errorf("%s: %w", LogMsgDeletingPublicSharing, err)
		}
	}

	log.Info("creating public dashboard share in Grafana")

	_, err = gClient.Dashboards.CreatePublicDashboardWithParams(&dashboards.CreatePublicDashboardParams{ //nolint:errcheck
		Body:         dto,
		DashboardUID: dashUID,
		Context:      ctx,
	})
	if err != nil {
		log.Error(err, LogMsgSyncingPublicSharing)
		return fmt.Errorf("%s: %w", LogMsgSyncingPublicSharing, err)
	}

	return addAnnotation(ctx, r.Client, cr, annotationSyncedPublicSharing, dto.UID)
}

func (r *GrafanaDashboardReconciler) getPublicSharingDTO(cr *v1beta1.GrafanaDashboard) (*models.PublicDashboardDTO, error) {
	pdash := cr.Spec.PublicSharing
	if pdash == nil {
		pdash = &v1beta1.GrafanaDashboardPublicSharing{}
	}

	token := pdash.AccessToken
	if token == "" {
		token = string(cr.UID)
	}

	// Get default accessToken from .metadata.UID
	tokenUUID, err := uuid.Parse(token)
	if err != nil {
		return nil, err
	}

	// Grafana expects access tokens to be UUIDs without the dashes
	shortTokenUUID := fmt.Sprintf("%x", tokenUUID[:])

	getDefault := func(b *bool, d bool) *bool {
		if b == nil {
			return &d
		}

		return b
	}

	return &models.PublicDashboardDTO{
		UID:                  string(cr.UID),
		AccessToken:          shortTokenUUID,
		IsEnabled:            getDefault(&pdash.Enabled, true),
		AnnotationsEnabled:   getDefault(&pdash.AnnotationsEnabled, false),
		TimeSelectionEnabled: getDefault(&pdash.TimeSelectionEnabled, false),
	}, nil
}

// getRemoteDashboard fetches the dashboard by uid.
// When it is not found and searchByTitle is set, it searches for a dashboard with the same title in the same folder instead.
// The returned dashboard is nil when nothing was found.
func (r *GrafanaDashboardReconciler) getRemoteDashboard(gClient *genapi.GrafanaHTTPAPI, uid, title, folderUID string, searchByTitle bool) (string, *dashboards.GetDashboardByUIDOK, error) {
	dash, err := gClient.Dashboards.GetDashboardByUID(uid)
	if err == nil {
		return uid, dash, nil
	}

	if IsNotErrorType[*dashboards.GetDashboardByUIDNotFound](err) {
		return "", nil, err
	}

	if !searchByTitle {
		return "", nil, nil
	}

	remoteUID, err := r.Exists(gClient, uid, title, folderUID)
	if err != nil || remoteUID == "" {
		return "", nil, err
	}

	return r.getRemoteDashboard(gClient, remoteUID, title, folderUID, false)
}

func (r *GrafanaDashboardReconciler) Exists(gClient *genapi.GrafanaHTTPAPI, uid, title, folderUID string) (string, error) {
	tvar := "dash-db"

	page := int64(1)

	limit := int64(1000)
	for {
		params := search.NewSearchParams().WithType(&tvar).WithLimit(&limit).WithPage(&page)

		resp, err := gClient.Search.Search(params)
		if err != nil {
			return "", err
		}

		hits := resp.GetPayload()

		for _, hit := range hits {
			if hit.UID == uid || (hit.Title == title && hit.FolderUID == folderUID) {
				return hit.UID, err
			}
		}

		if len(hits) < int(limit) {
			break
		}

		page++
	}

	return "", nil
}

// matchesStateInGrafana checks whether a dashboard exists in Grafana and its contents matches the model defined in the custom resources
func (r *GrafanaDashboardReconciler) matchesStateInGrafana(exists bool, model map[string]any, remoteDashboard *dashboards.GetDashboardByUIDOK) (bool, error) {
	if !exists {
		// if the dashboard doesn't exist, don't even request
		return false, nil
	}

	remoteModel, ok := remoteDashboard.GetPayload().Dashboard.(map[string]any)
	if !ok {
		return false, fmt.Errorf("remote dashboard is not a valid object")
	}

	keys := make([]string, 0, len(model))
	for key := range model {
		keys = append(keys, key)
	}

	skipKeys := []string{"id", "version"}
	for _, key := range keys {
		// we do not keep track of those keys in the custom resource
		if slices.Contains(skipKeys, key) {
			continue
		}

		localValue := model[key]

		remoteValue := remoteModel[key]
		if !reflect.DeepEqual(localValue, remoteValue) {
			return false, nil
		}
	}

	return true, nil
}

// publicSharingMatchesStateInGrafana checks whether a public dashboard share exists in Grafana and its contents matches the model defined in the custom resources
func (r *GrafanaDashboardReconciler) publicSharingMatchesStateInGrafana(cr *v1beta1.GrafanaDashboard, model *models.PublicDashboardDTO, remoteDashboard *dashboards.GetPublicDashboardOK) (matchesRemoteState, requiresRecreation bool) {
	if cr.Annotations != nil && cr.Annotations[annotationSyncedPublicSharing] != model.UID {
		return false, true
	}

	if remoteDashboard == nil {
		return false, true
	}

	remoteModel := remoteDashboard.GetPayload()
	if remoteModel == nil {
		return false, true
	}

	// Determine whether to update or recreate
	requiresRecreation = model.AccessToken != remoteModel.AccessToken ||
		model.UID != remoteModel.UID

	// Only when recreate is false should a PATCH be sent, otherwise delete and recreate
	matchesRemoteState = !requiresRecreation && *model.IsEnabled == remoteModel.IsEnabled &&
		*model.TimeSelectionEnabled == remoteModel.TimeSelectionEnabled &&
		*model.AnnotationsEnabled == remoteModel.AnnotationsEnabled

	return matchesRemoteState, requiresRecreation
}

func (r *GrafanaDashboardReconciler) GetOrCreateFolder(gClient *genapi.GrafanaHTTPAPI, cr *v1beta1.GrafanaDashboard) (string, error) {
	title := cr.Namespace
	if cr.Spec.FolderTitle != "" {
		title = cr.Spec.FolderTitle
	}

	exists, folderUID, err := r.GetFolderUID(gClient, title)
	if err != nil {
		return "", err
	}

	if exists {
		return folderUID, nil
	}

	// Folder wasn't found, let's create it
	body := &models.CreateFolderCommand{
		Title: title,
	}

	resp, err := gClient.Folders.CreateFolder(body)
	if err != nil {
		return "", err
	}

	folder := resp.GetPayload()
	if folder == nil {
		return "", fmt.Errorf("invalid payload returned")
	}

	return folder.UID, nil
}

func (r *GrafanaDashboardReconciler) GetFolderUID(
	gClient *genapi.GrafanaHTTPAPI,
	title string,
) (bool, string, error) {
	// Pre-existing folder that is not returned in Folder API
	if strings.EqualFold(title, "General") {
		return true, "", nil
	}

	page := int64(1)

	limit := int64(1000)
	for {
		params := folders.NewGetFoldersParams().WithPage(&page).WithLimit(&limit)

		foldersResp, err := gClient.Folders.GetFolders(params)
		if err != nil {
			return false, "", err
		}

		items := foldersResp.GetPayload()

		for _, remoteFolder := range items {
			if strings.EqualFold(remoteFolder.Title, title) {
				return true, remoteFolder.UID, nil
			}
		}

		if len(items) < int(limit) {
			break
		}

		page++
	}

	return false, "", nil
}

func (r *GrafanaDashboardReconciler) DeleteFolderIfEmpty(gClient *genapi.GrafanaHTTPAPI, folderUID string) (http.Response, error) {
	params := search.NewSearchParams().WithFolderUIDs([]string{folderUID})

	results, err := gClient.Search.Search(params)
	if err != nil {
		return http.Response{
			Status:     "internal grafana client error getting dashboards",
			StatusCode: http.StatusInternalServerError,
		}, err
	}

	if len(results.GetPayload()) > 0 {
		return http.Response{
			Status:     "resource is still in use",
			StatusCode: http.StatusLocked,
		}, err
	}

	deleteParams := folders.NewDeleteFolderParams().WithFolderUID(folderUID)
	if _, err = gClient.Folders.DeleteFolder(deleteParams); err != nil { //nolint:errcheck
		if IsNotErrorType[*folders.DeleteFolderNotFound](err) {
			return http.Response{
				Status:     "internal grafana client error deleting grafana folder",
				StatusCode: http.StatusInternalServerError,
			}, err
		}
	}

	return http.Response{
		Status:     "grafana folder deleted",
		StatusCode: http.StatusOK,
	}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *GrafanaDashboardReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	const (
		configMapIndexKey string = ".metadata.configMap"
	)

	// Index the dashboards by the ConfigMap references they (may) point at.
	if err := mgr.GetCache().IndexField(ctx, &v1beta1.GrafanaDashboard{}, configMapIndexKey,
		r.configMapIndexer()); err != nil {
		return fmt.Errorf("failed setting index fields: %w", err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.GrafanaDashboard{}, builder.WithPredicates(
			ignoreStatusUpdates(),
		)).
		Watches(
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.generateRequestsForRelatedCRs(configMapIndexKey)),
		).
		Complete(r)
}

func (r *GrafanaDashboardReconciler) configMapIndexer() func(o client.Object) []string {
	return func(o client.Object) []string {
		dashboard, ok := o.(*v1beta1.GrafanaDashboard)
		if !ok {
			panic(fmt.Sprintf("Expected a GrafanaDashboard, got %T", o))
		}

		if dashboard.Spec.ConfigMapRef != nil {
			return []string{fmt.Sprintf("%s/%s", dashboard.Namespace, dashboard.Spec.ConfigMapRef.Name)}
		}

		return nil
	}
}

func (r *GrafanaDashboardReconciler) generateRequestsForRelatedCRs(indexKey string) handler.MapFunc {
	return func(ctx context.Context, o client.Object) []reconcile.Request {
		var list v1beta1.GrafanaDashboardList
		if err := r.List(ctx, &list, client.MatchingFields{
			indexKey: fmt.Sprintf("%s/%s", o.GetNamespace(), o.GetName()),
		}); err != nil {
			return nil
		}

		var reqs []reconcile.Request
		for _, dashboard := range list.Items {
			reqs = append(reqs, reconcile.Request{
				Namespace: dashboard.Namespace,
				Name:      dashboard.Name,
			})
		}

		return reqs
	}
}

func (r *GrafanaDashboardReconciler) UpdateHomeDashboard(ctx context.Context, grafana *v1beta1.Grafana, uid string, dashboard *v1beta1.GrafanaDashboard) error {
	log := logf.FromContext(ctx)

	gClient, err := grafanaclient.NewGeneratedGrafanaClient(ctx, r.Client, grafana)
	if err != nil {
		return err
	}

	_, err = gClient.Org.UpdateOrgPreferences(&models.UpdatePrefsCmd{ //nolint:errcheck
		HomeDashboardUID: uid,
	})
	if err != nil {
		log.Error(err, "unable to update the home dashboard", "namespace", dashboard.Namespace, "name", dashboard.Name)
		return err
	}

	log.Info("home dashboard configured", "namespace", dashboard.Namespace, "name", dashboard.Name)

	return nil
}
