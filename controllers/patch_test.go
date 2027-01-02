package controllers

import (
	"testing"
	"time"

	"github.com/grafana/grafana-operator/v5/api/v1beta1"
	"github.com/itchyny/gojq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestParsePatches(t *testing.T) {
	tests := []struct {
		p    *v1beta1.Patch
		want any
	}{
		{
			p:    &v1beta1.Patch{},
			want: nil,
		},
		{
			p: &v1beta1.Patch{
				Scripts: []string{
					`.spec.title="foo"`,
				},
			},
			want: nil,
		},
		{
			p: &v1beta1.Patch{
				Scripts: []string{
					".spec.title=-",
				},
			},
			want: &gojq.ParseError{},
		},
	}
	for _, tt := range tests {
		_, err := ParsePatches(tt.p)
		if tt.want == nil {
			assert.NoError(t, err)
		} else {
			assert.ErrorAs(t, err, &tt.want)
		}
	}
}

func TestApplyPatches(t *testing.T) {
	tests := []struct {
		patches  []string
		env      []string
		original map[string]any
		want     map[string]any
	}{
		{
			patches:  []string{`.foo="bar"`},
			env:      nil,
			original: map[string]any{},
			want:     map[string]any{"foo": "bar"},
		},
		{
			patches:  []string{`.foo="baz"`},
			env:      nil,
			original: map[string]any{"foo": "bar"},
			want:     map[string]any{"foo": "baz"},
		},
		{
			patches:  []string{`.foo="bar"`, `.foo="baz"`},
			env:      nil,
			original: map[string]any{"foo": "start"},
			want:     map[string]any{"foo": "baz"},
		},
		{
			patches:  []string{`.foo=env.E`},
			env:      []string{"E=bar"},
			original: map[string]any{},
			want:     map[string]any{"foo": "bar"},
		},
		{
			patches:  []string{`.foo=env.E`},
			env:      nil,
			original: map[string]any{},
			want:     map[string]any{"foo": nil},
		},
	}
	for _, tt := range tests {
		compiled, err := ParsePatches(&v1beta1.Patch{
			Scripts: tt.patches,
		})
		require.NoError(t, err)
		got, err := ApplyPatch(compiled, tt.original, tt.env)
		require.NoError(t, err)
		assert.Equal(t, tt.want, got)
	}
}

func TestValidateTokenAudiences(t *testing.T) {
	tests := []struct {
		name      string
		cfg       *Config
		audiences []string
		wantErr   bool
	}{
		{
			name:      "no audiences is rejected",
			cfg:       &Config{},
			audiences: nil,
			wantErr:   true,
		},
		{
			name:      "nil config accepts any audience",
			cfg:       nil,
			audiences: []string{"thanos"},
			wantErr:   false,
		},
		{
			name:      "disallowed audience is rejected",
			cfg:       &Config{DisallowedTokenAudiences: []string{"https://kubernetes.default.svc.cluster.local"}},
			audiences: []string{"thanos", "https://kubernetes.default.svc.cluster.local"},
			wantErr:   true,
		},
		{
			name:      "audience outside deny list is accepted",
			cfg:       &Config{DisallowedTokenAudiences: []string{"https://kubernetes.default.svc.cluster.local"}},
			audiences: []string{"thanos"},
			wantErr:   false,
		},
		{
			name:      "allow list rejects unknown audience",
			cfg:       &Config{AllowedTokenAudiences: []string{"thanos"}},
			audiences: []string{"loki"},
			wantErr:   true,
		},
		{
			name:      "allow list accepts listed audience",
			cfg:       &Config{AllowedTokenAudiences: []string{"thanos", "loki"}},
			audiences: []string{"loki"},
			wantErr:   false,
		},
		{
			name:      "allow list takes precedence over deny list",
			cfg:       &Config{AllowedTokenAudiences: []string{"thanos"}, DisallowedTokenAudiences: []string{"thanos"}},
			audiences: []string{"thanos"},
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateTokenAudiences(tt.cfg, tt.audiences)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestTokenRefreshAt(t *testing.T) {
	issued := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	assert.Equal(t, issued.Add(48*time.Minute), tokenRefreshAt(issued, issued.Add(time.Hour)))
}

func TestTokenCacheKey(t *testing.T) {
	exp := int64(3600)
	a := tokenCacheKey("ns", &v1beta1.ServiceAccountTokenSource{Name: "sa", Audiences: []string{"b", "a"}, ExpirationSeconds: &exp})
	b := tokenCacheKey("ns", &v1beta1.ServiceAccountTokenSource{Name: "sa", Audiences: []string{"a", "b"}, ExpirationSeconds: &exp})
	c := tokenCacheKey("other", &v1beta1.ServiceAccountTokenSource{Name: "sa", Audiences: []string{"a", "b"}, ExpirationSeconds: &exp})

	assert.Equal(t, a, b, "audience order must not matter")
	assert.NotEqual(t, a, c, "namespace must be part of the key")
}

func TestRequeueAfterWithRefresh(t *testing.T) {
	cfg := &Config{ResyncPeriod: 10 * time.Minute}

	tests := []struct {
		name    string
		resync  *metav1.Duration
		refresh time.Duration
		want    time.Duration
	}{
		{
			name:    "no token source keeps resync period",
			resync:  nil,
			refresh: 0,
			want:    10 * time.Minute,
		},
		{
			name:    "later refresh keeps resync period",
			resync:  nil,
			refresh: time.Hour,
			want:    10 * time.Minute,
		},
		{
			name:    "earlier refresh wins",
			resync:  nil,
			refresh: 8 * time.Minute,
			want:    8 * time.Minute,
		},
		{
			name:    "CR resync shorter than refresh wins",
			resync:  &metav1.Duration{Duration: 2 * time.Minute},
			refresh: 8 * time.Minute,
			want:    2 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, cfg.requeueAfterWithRefresh(tt.resync, tt.refresh))
		})
	}
}

func TestTokenCache(t *testing.T) {
	issued := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	expires := issued.Add(time.Hour)
	tok := cachedToken{token: "x", refreshAt: tokenRefreshAt(issued, expires), expiresAt: expires}

	t.Run("nil cache never hits and ignores writes", func(t *testing.T) {
		var c *TokenCache
		c.put("k", tok, issued)
		_, ok := c.get("k", issued)
		assert.False(t, ok)
	})

	t.Run("returns token before refresh threshold", func(t *testing.T) {
		c := NewTokenCache()
		c.put("k", tok, issued)
		got, ok := c.get("k", issued.Add(47*time.Minute))
		require.True(t, ok)
		assert.Equal(t, "x", got.token)
	})

	t.Run("misses at and after refresh threshold", func(t *testing.T) {
		c := NewTokenCache()
		c.put("k", tok, issued)
		_, ok := c.get("k", issued.Add(48*time.Minute))
		assert.False(t, ok)
	})

	t.Run("put prunes expired entries", func(t *testing.T) {
		c := NewTokenCache()
		c.put("old", tok, issued)
		c.put("new", tok, expires)
		_, ok := c.tokens["old"]
		assert.False(t, ok, "expired entry should be removed")
		_, ok = c.tokens["new"]
		assert.True(t, ok)
	})
}
