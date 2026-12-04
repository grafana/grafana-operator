//go:build enterprise

package controllers

import (
	"github.com/grafana/grafana-openapi-client-go/client/enterprise"
	"github.com/grafana/grafana-operator/v5/api/v1beta1"
	grafanaclient "github.com/grafana/grafana-operator/v5/controllers/client"
	"github.com/grafana/grafana-operator/v5/pkg/tk8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	. "github.com/onsi/ginkgo/v2"
)

var _ = Describe("Datasource Reconciler: Enterprise cache config", func() {
	t := GinkgoT()

	It("applies, updates and removes spec.cache", func() {
		const uid = "cache-config"

		ds := &v1beta1.GrafanaDatasource{
			Namespace: "default",
			Name:      "cache-config",
			Spec: v1beta1.GrafanaDatasourceSpec{
				GrafanaCommonSpec: commonSpecSynchronized,
				CustomUID:         uid,
				Datasource: &v1beta1.GrafanaDatasourceInternal{
					Name:   "cache-config-prometheus",
					Type:   "prometheus",
					Access: "proxy",
					URL:    "http://prometheus:9090",
				},
				Cache: &v1beta1.GrafanaDatasourceCache{
					Enabled:        new(true),
					UseDefaultTTL:  new(false),
					TTLQueriesMs:   60000,
					TTLResourcesMs: 120000,
				},
			},
		}

		r := GrafanaDatasourceReconciler{Client: cl, Scheme: cl.Scheme()}
		req := tk8s.GetRequest(t, ds)

		gClient, err := grafanaclient.NewGeneratedGrafanaClient(testCtx, cl, externalGrafanaCr)
		require.NoError(t, err)

		getCacheConfig := func() (enabled, useDefaultTTL bool, ttlQueries, ttlResources int64) {
			GinkgoHelper()

			params := enterprise.NewGetDataSourceCacheConfigParamsWithContext(testCtx).
				WithDataSourceUID(uid).
				WithDataSourceType(&ds.Spec.Datasource.Type)

			resp, err := gClient.Enterprise.GetDataSourceCacheConfig(params)
			require.NoError(t, err)

			return resp.Payload.Enabled, resp.Payload.UseDefaultTTL, resp.Payload.TTLQueriesMs, resp.Payload.TTLResourcesMs
		}

		reconcileSynchronized := func() {
			GinkgoHelper()

			_, err := r.Reconcile(testCtx, req)
			require.NoError(t, err)

			err = cl.Get(testCtx, req.NamespacedName, ds)
			require.NoError(t, err)

			assert.True(t, tk8s.HasCondition(t, ds, metav1.Condition{
				Type:   conditionDatasourceSynchronized,
				Reason: conditionReasonApplySuccessful,
			}))
		}

		By("Creating the datasource with spec.cache")

		err = cl.Create(testCtx, ds)
		require.NoError(t, err)

		reconcileSynchronized()
		assert.True(t, ds.Status.CacheManaged)

		enabled, useDefaultTTL, ttlQueries, ttlResources := getCacheConfig()
		assert.True(t, enabled)
		assert.False(t, useDefaultTTL)
		assert.Equal(t, int64(60000), ttlQueries)
		assert.Equal(t, int64(120000), ttlResources)

		By("Disabling caching through spec.cache.enabled=false")

		ds.Spec.Cache.Enabled = new(false)
		err = cl.Update(testCtx, ds)
		require.NoError(t, err)

		reconcileSynchronized()
		assert.True(t, ds.Status.CacheManaged)

		enabled, _, _, _ = getCacheConfig()
		assert.False(t, enabled)

		By("Re-enabling caching with default TTLs")

		ds.Spec.Cache = &v1beta1.GrafanaDatasourceCache{
			Enabled:       new(true),
			UseDefaultTTL: new(true),
		}
		err = cl.Update(testCtx, ds)
		require.NoError(t, err)

		reconcileSynchronized()

		enabled, useDefaultTTL, _, _ = getCacheConfig()
		assert.True(t, enabled)
		assert.True(t, useDefaultTTL)

		By("Removing spec.cache disables caching again")

		ds.Spec.Cache = nil
		err = cl.Update(testCtx, ds)
		require.NoError(t, err)

		reconcileSynchronized()
		assert.False(t, ds.Status.CacheManaged)

		enabled, _, _, _ = getCacheConfig()
		assert.False(t, enabled)

		By("Cleaning up")

		err = cl.Delete(testCtx, ds)
		require.NoError(t, err)

		_, err = r.Reconcile(testCtx, req)
		require.NoError(t, err)
	})
})
