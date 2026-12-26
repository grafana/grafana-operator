package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/grafana/grafana-operator/v5/api/v1beta1"
	"github.com/itchyny/gojq"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	LogMsgParsingPatches    = "failed to parse patch scripts"
	LogMsgResolvingPatchEnv = "failed to resolve patch environment"
	LogMsgApplyingPatch     = "failed to apply patch"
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

func CollectPatchEnv(ctx context.Context, cl client.Client, namespace string, refs []v1beta1.PatchEnvVar) ([]patchEnvResolver, error) {
	out := make([]patchEnvResolver, len(refs))
	for idx, r := range refs {
		switch {
		case r.ValueFrom.SecretKeyRef != nil:
			value, _, err := getSecretValue(ctx, cl, namespace, r.ValueFrom.SecretKeyRef)
			if err != nil {
				return nil, err
			}

			out[idx] = func(g *v1beta1.Grafana) (string, error) {
				return fmt.Sprintf("%s=%s", r.Name, value), nil
			}
		case r.ValueFrom.ConfigMapKeyRef != nil:
			value, _, err := getConfigMapValue(ctx, cl, namespace, r.ValueFrom.ConfigMapKeyRef)
			if err != nil {
				return nil, err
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
		}
	}

	return out, nil
}

// gojq only evaluates JSON-native types ([]any, map[string]any), hence
// the input is wrapped encoded/decoded in json before and after the patch.
func ApplyPatchStructs[Out any](patches []*gojq.Query, resource Out, env []string) (Out, error) {
	var zero Out

	docs, err := jsonRoundTrip[any](resource)
	if err != nil {
		return zero, fmt.Errorf("encode before patching: %w", err)
	}

	patched, err := ApplyPatch(patches, docs, env)
	if err != nil {
		return zero, err
	}

	result, err := jsonRoundTrip[Out](patched)
	if err != nil {
		return zero, fmt.Errorf("decode after patching: %w", err)
	}

	return result, nil
}

// jsonRoundTrip marshals in to JSON and decodes it into Out.
// Numbers are kept as json.Number so precision is not lost.
func jsonRoundTrip[Out any](in any) (Out, error) {
	var out Out

	raw, err := json.Marshal(in)
	if err != nil {
		return out, fmt.Errorf("marshaling json: %w", err)
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("unmarshaling json: %w", err)
	}

	return out, nil
}

func ApplyPatch[T any](patches []*gojq.Query, resource T, env []string) (T, error) {
	var work, zero T

	work = resource

	for _, q := range patches {
		code, err := gojq.Compile(q, gojq.WithEnvironLoader(func() []string {
			return env
		}))
		if err != nil {
			return zero, fmt.Errorf("compiling query: %w", err)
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

				return zero, fmt.Errorf("evaluating expression: %w", err)
			}

			typed, ok := v.(T)
			if !ok {
				return zero, fmt.Errorf("invalid return type: %T", v)
			}

			work = typed
		}
	}

	return work, nil
}
