package controllers

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	genapi "github.com/grafana/grafana-openapi-client-go/client"
	"github.com/grafana/grafana-openapi-client-go/models"
	"github.com/grafana/grafana-operator/v5/api/v1beta1"
	grafanaclient "github.com/grafana/grafana-operator/v5/controllers/client"
	"github.com/grafana/grafana-operator/v5/pkg/tk8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	. "github.com/onsi/ginkgo/v2"
)

func TestGetDatasourceContent(t *testing.T) {
	r := &GrafanaDatasourceReconciler{
		Client: cl,
	}

	t.Run("secureJsonData is preserved", func(t *testing.T) {
		secureJSONData := []byte(`{"httpHeaderValue1": "Bearer ${PROMETHEUS_TOKEN}"}`)
		secureJSONDataRaw := (*json.RawMessage)(&secureJSONData)
		// Here, we only check if contents of secureJsonData is preserved, not secrets replacement
		want := "Bearer ${PROMETHEUS_TOKEN}"

		cr := &v1beta1.GrafanaDatasource{
			Spec: v1beta1.GrafanaDatasourceSpec{
				Datasource: &v1beta1.GrafanaDatasourceInternal{
					SecureJSONData: *secureJSONDataRaw,
				},
			},
		}

		content, hash, err := r.buildDatasourceModel(testCtx, cr)
		got := content.SecureJSONData["httpHeaderValue1"]

		require.NoError(t, err)
		assert.NotEmpty(t, hash)
		assert.Equal(t, want, got)
	})

	t.Run("cache config changes the hash", func(t *testing.T) {
		cr := &v1beta1.GrafanaDatasource{
			Spec: v1beta1.GrafanaDatasourceSpec{
				Datasource: &v1beta1.GrafanaDatasourceInternal{
					Name: "prometheus",
					Type: "prometheus",
				},
			},
		}

		_, withoutCache, err := r.buildDatasourceModel(testCtx, cr)
		require.NoError(t, err)

		cr.Spec.Cache = &v1beta1.GrafanaDatasourceCache{
			Enabled:      new(true),
			TTLQueriesMs: 60000,
		}

		_, withCache, err := r.buildDatasourceModel(testCtx, cr)
		require.NoError(t, err)
		assert.NotEqual(t, withoutCache, withCache)

		cr.Spec.Cache.TTLQueriesMs = 120000

		_, withChangedTTL, err := r.buildDatasourceModel(testCtx, cr)
		require.NoError(t, err)
		assert.NotEqual(t, withCache, withChangedTTL)
	})
}

var _ = Describe("Datasource reconciler: Exists", func() {
	t := GinkgoT()

	var gClient *genapi.GrafanaHTTPAPI

	BeforeEach(func() {
		var err error

		gClient, err = grafanaclient.NewGeneratedGrafanaClient(testCtx, cl, externalGrafanaCr)
		require.NoError(t, err)
	})

	create := func(uid, name string) {
		_, err := gClient.Datasources.AddDataSource(&models.AddDataSourceCommand{ //nolint:errcheck
			UID:    uid,
			Name:   name,
			Type:   "prometheus",
			Access: "proxy",
		})
		require.NoError(t, err)

		DeferCleanup(func() {
			_, err := gClient.Datasources.DeleteDataSourceByUID(uid) //nolint:errcheck
			require.NoError(t, err)
		})
	}

	r := &GrafanaDatasourceReconciler{}

	It("finds a datasource by uid even when its name differs", func() {
		create("exists-by-uid", "exists-renamed-in-grafana")

		exists, uid, err := r.Exists(gClient, "exists-by-uid", "exists-by-uid-name")
		require.NoError(t, err)
		assert.True(t, exists)
		assert.Equal(t, "exists-by-uid", uid)
	})

	It("adopts a datasource by name when the uid is unknown", func() {
		create("exists-remote-uid", "exists-by-name")

		exists, uid, err := r.Exists(gClient, "exists-unknown-uid", "exists-by-name")
		require.NoError(t, err)
		assert.True(t, exists)
		assert.Equal(t, "exists-remote-uid", uid)
	})

	It("prefers the uid match over a name match on another datasource", func() {
		create("exists-uid-wins", "exists-uid-wins")
		create("exists-name-loses", "exists-shared-name")

		exists, uid, err := r.Exists(gClient, "exists-uid-wins", "exists-shared-name")
		require.NoError(t, err)
		assert.True(t, exists)
		assert.Equal(t, "exists-uid-wins", uid)
	})

	It("reports a missing datasource", func() {
		exists, uid, err := r.Exists(gClient, "exists-missing-uid", "exists-missing-name")
		require.NoError(t, err)
		assert.False(t, exists)
		assert.Empty(t, uid)
	})

	It("returns an error instead of reporting missing when Grafana fails", func() {
		exists, uid, err := r.Exists(unreachableGrafanaClient(), "exists-by-uid", "exists-by-uid-name")
		require.ErrorContains(t, err, "fetching data source by uid")
		assert.False(t, exists)
		assert.Empty(t, uid)
	})
})

// unreachableGrafanaClient returns a client for an address nothing listens on, so every request fails without a 404.
func unreachableGrafanaClient() *genapi.GrafanaHTTPAPI {
	ts := httptest.NewServer(nil)
	ts.Close()

	return genapi.NewHTTPClientWithConfig(nil, &genapi.TransportConfig{
		Schemes:  []string{"http"},
		Host:     ts.Listener.Addr().String(),
		BasePath: "/api",
	})
}

func TestDatasourceIndexing(t *testing.T) {
	r := &GrafanaDatasourceReconciler{
		Client: cl,
	}

	t.Run("secretIndexer returns correct secret references", func(t *testing.T) {
		cr := &v1beta1.GrafanaDatasource{
			Namespace: "test-namespace",
			Name:      "test-datasource",
			Spec: v1beta1.GrafanaDatasourceSpec{
				ValuesFrom: []v1beta1.ValueFrom{
					{
						ValueFrom: v1beta1.ValueFromSource{
							SecretKeyRef: tk8s.GetSecretKeySelector(t, "secret1", "key1"),
						},
					},
					{
						ValueFrom: v1beta1.ValueFromSource{
							SecretKeyRef: tk8s.GetSecretKeySelector(t, "secret2", "key2"),
						},
					},
					{
						ValueFrom: v1beta1.ValueFromSource{
							ConfigMapKeyRef: tk8s.GetConfigMapKeySelector(t, "configmap1", "key1"),
						},
					},
				},
			},
		}

		indexFunc := r.secretIndexer()
		result := indexFunc(cr)

		expected := []string{"test-namespace/secret1", "test-namespace/secret2"}
		require.Equal(t, expected, result)
	})

	t.Run("configMapIndexer returns correct configmap references", func(t *testing.T) {
		cr := &v1beta1.GrafanaDatasource{
			Namespace: "test-namespace",
			Name:      "test-datasource",
			Spec: v1beta1.GrafanaDatasourceSpec{
				ValuesFrom: []v1beta1.ValueFrom{
					{
						ValueFrom: v1beta1.ValueFromSource{
							SecretKeyRef: tk8s.GetSecretKeySelector(t, "secret1", "key1"),
						},
					},
					{
						ValueFrom: v1beta1.ValueFromSource{
							ConfigMapKeyRef: tk8s.GetConfigMapKeySelector(t, "configmap1", "key1"),
						},
					},
					{
						ValueFrom: v1beta1.ValueFromSource{
							ConfigMapKeyRef: tk8s.GetConfigMapKeySelector(t, "configmap2", "key2"),
						},
					},
				},
			},
		}

		indexFunc := r.configMapIndexer()
		result := indexFunc(cr)

		expected := []string{"test-namespace/configmap1", "test-namespace/configmap2"}
		require.Equal(t, expected, result)
	})

	t.Run("secretIndexer returns empty slice when no secret references", func(t *testing.T) {
		cr := &v1beta1.GrafanaDatasource{
			Namespace: "test-namespace",
			Name:      "test-datasource",
			Spec: v1beta1.GrafanaDatasourceSpec{
				ValuesFrom: []v1beta1.ValueFrom{
					{
						ValueFrom: v1beta1.ValueFromSource{
							ConfigMapKeyRef: tk8s.GetConfigMapKeySelector(t, "configmap1", "key1"),
						},
					},
				},
			},
		}

		indexFunc := r.secretIndexer()
		result := indexFunc(cr)

		require.Empty(t, result)
	})

	t.Run("configMapIndexer returns empty slice when no configmap references", func(t *testing.T) {
		cr := &v1beta1.GrafanaDatasource{
			Namespace: "test-namespace",
			Name:      "test-datasource",
			Spec: v1beta1.GrafanaDatasourceSpec{
				ValuesFrom: []v1beta1.ValueFrom{
					{
						ValueFrom: v1beta1.ValueFromSource{
							SecretKeyRef: tk8s.GetSecretKeySelector(t, "secret1", "key1"),
						},
					},
				},
			},
		}

		indexFunc := r.configMapIndexer()
		result := indexFunc(cr)

		require.Empty(t, result)
	})
}

var _ = Describe("Datasource: substitute reference values", func() {
	t := GinkgoT()

	It("Correctly substitutes valuesFrom", func() {
		cm := &corev1.ConfigMap{
			Namespace: "default",
			Name:      "ds-valuesfrom-configmap",
			Data: map[string]string{
				"customTraceId": "substituted",
			},
		}
		sc := &corev1.Secret{
			Namespace: "default",
			Name:      "ds-values-from-secret",
			StringData: map[string]string{
				"PROMETHEUS_TOKEN": "secret_token",
				"URL":              "https://demo.promlabs.com",
			},
		}
		ds := &v1beta1.GrafanaDatasource{
			Namespace: "default",
			Name:      "substitute-reference-values",
			Spec: v1beta1.GrafanaDatasourceSpec{
				GrafanaCommonSpec: v1beta1.GrafanaCommonSpec{
					InstanceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"dashboards": "grafana",
						},
					},
				},
				CustomUID: "substitute",
				ValuesFrom: []v1beta1.ValueFrom{
					{
						TargetPath: "secureJsonData.httpHeaderValue1",
						ValueFrom: v1beta1.ValueFromSource{
							SecretKeyRef: tk8s.GetSecretKeySelector(t, sc.Name, "PROMETHEUS_TOKEN"),
						},
					},
					{
						TargetPath: "url",
						ValueFrom: v1beta1.ValueFromSource{
							SecretKeyRef: tk8s.GetSecretKeySelector(t, sc.Name, "URL"),
						},
					},
					{
						TargetPath: "jsonData.exemplarTraceIdDestinations[1].name",
						ValueFrom: v1beta1.ValueFromSource{
							ConfigMapKeyRef: tk8s.GetConfigMapKeySelector(t, cm.Name, "customTraceId"),
						},
					},
				},
				Datasource: &v1beta1.GrafanaDatasourceInternal{
					Name:   "substitute-prometheus",
					Type:   "prometheus",
					Access: "proxy",
					URL:    "${URL}",
					JSONData: json.RawMessage([]byte(`{
						"tlsSkipVerify": true,
						"timeInterval": "10s",
						"httpHeaderName1": "Authorization",
						"exemplarTraceIdDestinations": [
							{"name": "traceID"},
							{"name": "${customTraceId}"}
						]
					}`)),
					SecureJSONData: json.RawMessage([]byte(`{
						"httpHeaderValue1": "Bearer ${PROMETHEUS_TOKEN}"
					}`)),
				},
			},
		}

		err := cl.Create(testCtx, cm)
		require.NoError(t, err)

		err = cl.Create(testCtx, sc)
		require.NoError(t, err)

		err = cl.Create(testCtx, ds)
		require.NoError(t, err)

		r := GrafanaDatasourceReconciler{Client: cl, Scheme: cl.Scheme()}
		req := tk8s.GetRequest(t, ds)

		_, err = r.Reconcile(testCtx, req)
		require.NoError(t, err)

		cr := &v1beta1.GrafanaDatasource{
			ObjectMeta: *ds.ObjectMeta.DeepCopy(),
		}

		condition := metav1.Condition{
			Type:   conditionDatasourceSynchronized,
			Reason: conditionReasonApplySuccessful,
		}

		err = r.Get(testCtx, req.NamespacedName, cr)
		require.NoError(t, err)

		hasCondition := tk8s.HasCondition(t, cr, condition)
		assert.True(t, hasCondition)

		gClient, err := grafanaclient.NewGeneratedGrafanaClient(testCtx, cl, externalGrafanaCr)
		require.NoError(t, err)

		model, err := gClient.Datasources.GetDataSourceByUID(ds.Spec.CustomUID)
		require.NoError(t, err)

		assert.Equal(t, "https://demo.promlabs.com", model.Payload.URL)
		assert.True(t, model.Payload.SecureJSONFields["httpHeaderValue1"])

		// Serialize and Derserialize jsonData
		b, err := json.Marshal(model.Payload.JSONData)
		require.NoError(t, err)

		type ExemplarTraceIDDestination struct {
			Name string `json:"name"`
		}

		type SubstitutedJSONData struct {
			ExemplarTraceIDDestinations []ExemplarTraceIDDestination `json:"exemplarTraceIdDestinations"`
		}

		var jsonData SubstitutedJSONData // map with array of

		err = json.Unmarshal(b, &jsonData)
		require.NoError(t, err)

		assert.Equal(t, "substituted", jsonData.ExemplarTraceIDDestinations[1].Name)
	})
})

var _ = Describe("Datasource Reconciler: Provoke Conditions", func() {
	t := GinkgoT()

	tests := []struct {
		name    string
		meta    metav1.ObjectMeta
		spec    v1beta1.GrafanaDatasourceSpec
		want    metav1.Condition
		wantErr string
	}{
		{
			name: ".spec.suspend=true",
			meta: objectMetaSuspended,
			spec: v1beta1.GrafanaDatasourceSpec{
				GrafanaCommonSpec: commonSpecSuspended,
				Datasource:        &v1beta1.GrafanaDatasourceInternal{},
			},
			want: metav1.Condition{
				Type:   conditionSuspended,
				Reason: conditionReasonApplySuspended,
			},
		},
		{
			name: "GetScopedMatchingInstances returns empty list",
			meta: objectMetaNoMatchingInstances,
			spec: v1beta1.GrafanaDatasourceSpec{
				GrafanaCommonSpec: commonSpecNoMatchingInstances,
				Datasource:        &v1beta1.GrafanaDatasourceInternal{},
			},
			want: metav1.Condition{
				Type:   conditionNoMatchingInstance,
				Reason: conditionReasonEmptyAPIReply,
			},
			wantErr: ErrNoMatchingInstances.Error(),
		},
		{
			name: "Failed to apply to instance",
			meta: objectMetaApplyFailed,
			spec: v1beta1.GrafanaDatasourceSpec{
				GrafanaCommonSpec: commonSpecApplyFailed,
				Datasource:        &v1beta1.GrafanaDatasourceInternal{},
			},
			want: metav1.Condition{
				Type:   conditionDatasourceSynchronized,
				Reason: conditionReasonApplyFailed,
			},
			wantErr: LogMsgApplyErrors,
		},
		{
			name: "Referenced secret does not exist",
			meta: objectMetaInvalidSpec,
			spec: v1beta1.GrafanaDatasourceSpec{
				GrafanaCommonSpec: commonSpecInvalidSpec,
				Datasource:        &v1beta1.GrafanaDatasourceInternal{},
				ValuesFrom: []v1beta1.ValueFrom{{
					TargetPath: "secureJsonData.httpHeaderValue1",
					ValueFrom: v1beta1.ValueFromSource{
						SecretKeyRef: tk8s.GetSecretKeySelector(t, "non-existent-secret", "PROMETHEUS_TOKEN"),
					},
				}},
			},
			want: metav1.Condition{
				Type:   conditionInvalidSpec,
				Reason: conditionReasonInvalidModel,
			},
			wantErr: "building datasource model",
		},
		{
			name: "Successfully applied resource to instance",
			meta: objectMetaSynchronized,
			spec: v1beta1.GrafanaDatasourceSpec{
				GrafanaCommonSpec: commonSpecSynchronized,
				Datasource: &v1beta1.GrafanaDatasourceInternal{
					Name:   "synced-prometheus",
					Type:   "prometheus",
					Access: "proxy",
					URL:    "https://demo.promlabs.com",
				},
			},
			want: metav1.Condition{
				Type:   conditionDatasourceSynchronized,
				Reason: conditionReasonApplySuccessful,
			},
		},
	}

	for _, tt := range tests {
		It(tt.name, func() {
			cr := &v1beta1.GrafanaDatasource{
				ObjectMeta: tt.meta,
				Spec:       tt.spec,
			}

			r := &GrafanaDatasourceReconciler{Client: cl, Scheme: cl.Scheme()}

			reconcileAndValidateCondition(r, cr, tt.want, tt.wantErr)
		})
	}
})
