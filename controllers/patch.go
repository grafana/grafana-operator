package controllers

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/grafana/grafana-operator/v5/api/v1beta1"
	"github.com/itchyny/gojq"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	LogMsgParsingPatches    = "failed to parse patch scripts"
	LogMsgResolvingPatchEnv = "failed to resolve patch environment"
	LogMsgApplyingPatch     = "failed to apply patch"
	LogMsgPreparingPatch    = "failed to prepare patch"
)

func ParsePatches(p *v1beta1.Patch) ([]*gojq.Query, error) {
	if p == nil {
		return []*gojq.Query{}, nil
	}

	patches := make([]*gojq.Query, len(p.Scripts))
	for idx, s := range p.Scripts {
		q, err := gojq.Parse(s)
		if err != nil {
			return []*gojq.Query{}, fmt.Errorf("script %d failed to parse: %w", idx, err)
		}

		patches[idx] = q
	}

	return patches, nil
}

type patchEnvResolver func(*v1beta1.Grafana) (string, error)

// tokenRefreshFraction is the share of a token's lifetime after which a new token is requested.
// Matches the threshold the kubelet uses for projected ServiceAccount tokens.
const tokenRefreshFraction = 0.8

type cachedToken struct {
	token     string
	refreshAt time.Time
	expiresAt time.Time
}

// tokenRefreshAt returns the point after which a token issued at `issued` and valid until `expires` should be replaced.
func tokenRefreshAt(issued, expires time.Time) time.Time {
	return issued.Add(time.Duration(float64(expires.Sub(issued)) * tokenRefreshFraction))
}

// TokenCache keeps issued ServiceAccount tokens in memory so the rendered model stays stable between refreshes.
// Tokens are never persisted. A restart of the operator simply requests new ones.
type TokenCache struct {
	mu     sync.Mutex
	tokens map[string]cachedToken
}

func NewTokenCache() *TokenCache {
	return &TokenCache{tokens: map[string]cachedToken{}}
}

// get returns a cached token that has not reached its refresh threshold yet.
func (c *TokenCache) get(key string, now time.Time) (cachedToken, bool) {
	if c == nil {
		return cachedToken{}, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	cached, ok := c.tokens[key]
	if !ok || !now.Before(cached.refreshAt) {
		return cachedToken{}, false
	}

	return cached, true
}

// put stores a token and drops entries that have expired, so the cache does not grow with deleted resources.
func (c *TokenCache) put(key string, token cachedToken, now time.Time) {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	for k, t := range c.tokens {
		if !now.Before(t.expiresAt) {
			delete(c.tokens, k)
		}
	}

	c.tokens[key] = token
}

func tokenCacheKey(namespace string, src *v1beta1.ServiceAccountTokenSource) string {
	audiences := slices.Clone(src.Audiences)
	slices.Sort(audiences)

	var expiration int64
	if src.ExpirationSeconds != nil {
		expiration = *src.ExpirationSeconds
	}

	return fmt.Sprintf("%s/%s/%d/%s", namespace, src.Name, expiration, strings.Join(audiences, ","))
}

// validateTokenAudiences checks the requested audiences against the operator-wide allow and deny lists.
// When an allow list is configured it takes precedence and the deny list is ignored.
func validateTokenAudiences(cfg *Config, audiences []string) error {
	if len(audiences) == 0 {
		return fmt.Errorf("at least one audience is required")
	}

	if cfg == nil {
		return nil
	}

	if len(cfg.AllowedTokenAudiences) > 0 {
		for _, aud := range audiences {
			if !slices.Contains(cfg.AllowedTokenAudiences, aud) {
				return fmt.Errorf("audience %q is not in the list of allowed audiences", aud)
			}
		}

		return nil
	}

	for _, aud := range audiences {
		if slices.Contains(cfg.DisallowedTokenAudiences, aud) {
			return fmt.Errorf("audience %q is disallowed", aud)
		}
	}

	return nil
}

// getServiceAccountToken returns a token for the referenced ServiceAccount, reusing a cached one while it is
// below the refresh threshold. The returned time is when the token should be refreshed next.
func getServiceAccountToken(ctx context.Context, cl client.Client, cfg *Config, namespace string, src *v1beta1.ServiceAccountTokenSource) (string, time.Time, error) {
	if err := validateTokenAudiences(cfg, src.Audiences); err != nil {
		return "", time.Time{}, err
	}

	key := tokenCacheKey(namespace, src)
	now := time.Now()
	cache := cfg.tokenCache()

	if cached, ok := cache.get(key, now); ok {
		return cached.token, cached.refreshAt, nil
	}

	sa := &corev1.ServiceAccount{}
	sa.Namespace = namespace
	sa.Name = src.Name

	req := &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			Audiences:         src.Audiences,
			ExpirationSeconds: src.ExpirationSeconds,
		},
	}

	if err := cl.SubResource("token").Create(ctx, sa, req); err != nil {
		return "", time.Time{}, fmt.Errorf("requesting token for serviceaccount %s/%s: %w", namespace, src.Name, err)
	}

	expires := req.Status.ExpirationTimestamp.Time
	issued := cachedToken{
		token:     req.Status.Token,
		refreshAt: tokenRefreshAt(now, expires),
		expiresAt: expires,
	}
	cache.put(key, issued, now)

	return issued.token, issued.refreshAt, nil
}

// CollectPatchEnv resolves the environment for patch scripts. The returned duration is the time until the first
// ServiceAccount token needs to be refreshed, or zero when no token source is used.
func CollectPatchEnv(ctx context.Context, cl client.Client, cfg *Config, namespace string, refs []v1beta1.PatchEnvVar) ([]patchEnvResolver, time.Duration, error) {
	out := make([]patchEnvResolver, len(refs))

	var nextRefresh time.Time

	for idx, r := range refs {
		switch {
		case r.ValueFrom.SecretKeyRef != nil:
			value, _, err := getSecretValue(ctx, cl, namespace, r.ValueFrom.SecretKeyRef)
			if err != nil {
				return nil, 0, err
			}

			out[idx] = func(g *v1beta1.Grafana) (string, error) {
				return fmt.Sprintf("%s=%s", r.Name, value), nil
			}
		case r.ValueFrom.ConfigMapKeyRef != nil:
			value, _, err := getConfigMapValue(ctx, cl, namespace, r.ValueFrom.ConfigMapKeyRef)
			if err != nil {
				return nil, 0, err
			}

			out[idx] = func(g *v1beta1.Grafana) (string, error) {
				return fmt.Sprintf("%s=%s", r.Name, value), nil
			}
		case r.ValueFrom.GrafanaRef != nil:
			out[idx] = func(g *v1beta1.Grafana) (string, error) {
				value, err := getGrafanaRefValue(g, r.ValueFrom.GrafanaRef)
				if err != nil {
					return "", fmt.Errorf("getting grafana field value: %w", err)
				}

				return fmt.Sprintf("%s=%s", r.Name, value), nil
			}
		case r.ValueFrom.ServiceAccountTokenRef != nil:
			value, refreshAt, err := getServiceAccountToken(ctx, cl, cfg, namespace, r.ValueFrom.ServiceAccountTokenRef)
			if err != nil {
				return nil, 0, fmt.Errorf("env %s: %w", r.Name, err)
			}

			if nextRefresh.IsZero() || refreshAt.Before(nextRefresh) {
				nextRefresh = refreshAt
			}

			out[idx] = func(g *v1beta1.Grafana) (string, error) {
				return fmt.Sprintf("%s=%s", r.Name, value), nil
			}
		}
	}

	var untilRefresh time.Duration
	if !nextRefresh.IsZero() {
		untilRefresh = max(time.Until(nextRefresh), time.Second)
	}

	return out, untilRefresh, nil
}

func ApplyPatch(patches []*gojq.Query, resource map[string]any, env []string) (map[string]any, error) {
	var work map[string]any

	work = resource

	for _, q := range patches {
		code, err := gojq.Compile(q, gojq.WithEnvironLoader(func() []string {
			return env
		}))
		if err != nil {
			return nil, fmt.Errorf("compiling query: %w", err)
		}

		iter := code.Run(work)
		for {
			v, ok := iter.Next()
			if !ok {
				break
			}

			if err, ok := v.(error); ok {
				if IsErrorType[*gojq.HaltError](err) {
					break
				}

				return nil, fmt.Errorf("evaluating expression: %w", err)
			}

			typed, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("invalid return type: %t", v)
			}

			work = typed
		}
	}

	return work, nil
}
