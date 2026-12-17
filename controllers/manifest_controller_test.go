package controllers

import (
	"testing"

	"github.com/grafana/grafana-openapi-client-go/client/playlists"
	"github.com/grafana/grafana-operator/v5/api/v1beta1"
	grafanaclient "github.com/grafana/grafana-operator/v5/controllers/client"
	"github.com/grafana/grafana-operator/v5/pkg/tk8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	. "github.com/onsi/ginkgo/v2"
)

var _ = Describe("Manifest reconciler", func() {
	t := GinkgoT()

	playlistSpec := []byte(`{
"interval": "5m",
"items": [
  {
    "type":  "dashboard_by_tag",
		"value": "test"
	}
],
"title": "playlist-test"
}`)

	It("successfully creates playlist from manifest", func() {
		cr := &v1beta1.GrafanaManifest{
			Namespace: "default",
			Name:      "playlist-test",
			Spec: v1beta1.GrafanaManifestSpec{
				GrafanaCommonSpec: commonSpecSynchronized,
				Template: v1beta1.GrafanaManifestTemplate{
					Metadata: v1beta1.RequiredObjectMeta{
						Name: "manifest-test",
					},
					RequiredTypeMeta: v1beta1.RequiredTypeMeta{
						APIVersion: "playlist.grafana.app/v0alpha1",
						Kind:       "Playlist",
					},
					Spec: &apiextensionsv1.JSON{
						Raw: playlistSpec,
					},
				},
			},
		}
		r := GrafanaManifestReconciler{Client: cl, Scheme: cl.Scheme()}
		req := tk8s.GetRequest(t, cr)

		gClient, err := grafanaclient.NewGeneratedGrafanaClient(testCtx, cl, externalGrafanaCr)
		require.NoError(t, err)

		// Create playlist
		err = cl.Create(testCtx, cr)
		require.NoError(t, err)

		_, err = r.Reconcile(testCtx, req)
		require.NoError(t, err)
		playlists, err := gClient.Playlists.SearchPlaylists(playlists.NewSearchPlaylistsParams())
		require.NoError(t, err)
		require.Len(t, playlists.Payload, 1)
	})

	It("successfully adds and removes invalid patch condition", func() {
		cr := &v1beta1.GrafanaManifest{
			Namespace: "default",
			Name:      "manifest-invalid-condition-test",
			Spec: v1beta1.GrafanaManifestSpec{
				GrafanaCommonSpec: commonSpecSynchronized,
				Template: v1beta1.GrafanaManifestTemplate{
					Metadata: v1beta1.RequiredObjectMeta{
						Name: "manifest-invalid-condition-test",
					},
					RequiredTypeMeta: v1beta1.RequiredTypeMeta{
						APIVersion: "playlist.grafana.app/v0alpha1",
						Kind:       "Playlist",
					},
					Spec: &apiextensionsv1.JSON{
						Raw: playlistSpec,
					},
				},
				Patch: &v1beta1.Patch{
					Scripts: []string{"."},
					Env: []v1beta1.PatchEnvVar{
						{
							Name: "MISSING",
							ValueFrom: v1beta1.PatchValueFromSource{
								SecretKeyRef: &corev1.SecretKeySelector{
									Name: "does-not-exist",
									Key:  "value",
								},
							},
						},
					},
				},
			},
		}

		r := GrafanaManifestReconciler{Client: cl, Scheme: cl.Scheme()}
		req := tk8s.GetRequest(t, cr)

		// Scenario 1: invalid patch condition gets added
		err := cl.Create(testCtx, cr)
		require.NoError(t, err)

		_, err = r.Reconcile(testCtx, req)
		require.Error(t, err)

		err = r.Get(testCtx, req.NamespacedName, cr)
		require.NoError(t, err)

		want := metav1.Condition{
			Type:   conditionInvalidSpec,
			Reason: conditionReasonInvalidPatch,
		}

		hasCondition := tk8s.HasCondition(t, cr, want)
		assert.True(t, hasCondition)

		// Scenario 2: invalid patch condition gets removed
		cr.Spec.Patch = nil

		err = cl.Update(testCtx, cr)
		require.NoError(t, err)

		_, err = r.Reconcile(testCtx, req)
		require.NoError(t, err)

		err = r.Get(testCtx, req.NamespacedName, cr)
		require.NoError(t, err)

		hasCondition = tk8s.HasCondition(t, cr, want)
		assert.False(t, hasCondition)

		err = cl.Delete(testCtx, cr)
		require.NoError(t, err)

		_, err = r.Reconcile(testCtx, req)
		require.NoError(t, err)
	})
})

func TestGrafanaManifestIndexing(t *testing.T) {
	r := &GrafanaManifestReconciler{
		Client: cl,
	}

	t.Run("indexSecretSource returns correct secret references", func(t *testing.T) {
		cr := &v1beta1.GrafanaManifest{
			Namespace: "test-namespace",
			Name:      "test-manifest",
			Spec: v1beta1.GrafanaManifestSpec{
				Patch: &v1beta1.Patch{
					Env: []v1beta1.PatchEnvVar{
						{
							ValueFrom: v1beta1.PatchValueFromSource{
								SecretKeyRef: tk8s.GetSecretKeySelector(t, "secret1", "key1"),
							},
						},
						{
							ValueFrom: v1beta1.PatchValueFromSource{
								SecretKeyRef: tk8s.GetSecretKeySelector(t, "secret2", "key2"),
							},
						},
						{
							ValueFrom: v1beta1.PatchValueFromSource{
								ConfigMapKeyRef: tk8s.GetConfigMapKeySelector(t, "configmap1", "key1"),
							},
						},
					},
				},
			},
		}

		indexFunc := r.indexSecretSource()
		got := indexFunc(cr)

		want := []string{"test-namespace/secret1", "test-namespace/secret2"}
		require.Equal(t, want, got)
	})

	t.Run("indexConfigMapSource returns correct configmap references", func(t *testing.T) {
		cr := &v1beta1.GrafanaManifest{
			Namespace: "test-namespace",
			Name:      "test-manifest",
			Spec: v1beta1.GrafanaManifestSpec{
				Patch: &v1beta1.Patch{
					Env: []v1beta1.PatchEnvVar{
						{
							ValueFrom: v1beta1.PatchValueFromSource{
								SecretKeyRef: tk8s.GetSecretKeySelector(t, "secret1", "key1"),
							},
						},
						{
							ValueFrom: v1beta1.PatchValueFromSource{
								ConfigMapKeyRef: tk8s.GetConfigMapKeySelector(t, "configmap1", "key1"),
							},
						},
						{
							ValueFrom: v1beta1.PatchValueFromSource{
								ConfigMapKeyRef: tk8s.GetConfigMapKeySelector(t, "configmap2", "key2"),
							},
						},
					},
				},
			},
		}

		indexFunc := r.indexConfigMapSource()
		got := indexFunc(cr)

		want := []string{"test-namespace/configmap1", "test-namespace/configmap2"}
		require.Equal(t, want, got)
	})

	t.Run("indexSecretSource returns empty slice when no secret references", func(t *testing.T) {
		cr := &v1beta1.GrafanaManifest{
			Namespace: "test-namespace",
			Name:      "test-manifest",
			Spec: v1beta1.GrafanaManifestSpec{
				Patch: &v1beta1.Patch{
					Env: []v1beta1.PatchEnvVar{
						{
							ValueFrom: v1beta1.PatchValueFromSource{
								ConfigMapKeyRef: tk8s.GetConfigMapKeySelector(t, "configmap1", "key1"),
							},
						},
					},
				},
			},
		}

		indexFunc := r.indexSecretSource()
		got := indexFunc(cr)

		require.Empty(t, got)
	})

	t.Run("indexConfigMapSource returns empty slice when no configmap references", func(t *testing.T) {
		cr := &v1beta1.GrafanaManifest{
			Namespace: "test-namespace",
			Name:      "test-manifest",
			Spec: v1beta1.GrafanaManifestSpec{
				Patch: &v1beta1.Patch{
					Env: []v1beta1.PatchEnvVar{
						{
							ValueFrom: v1beta1.PatchValueFromSource{
								SecretKeyRef: tk8s.GetSecretKeySelector(t, "secret1", "key1"),
							},
						},
					},
				},
			},
		}

		indexFunc := r.indexConfigMapSource()
		got := indexFunc(cr)

		require.Empty(t, got)
	})
}
