---
title: "ServiceAccount token"
linkTitle: "ServiceAccount token"
tags:
  - Patch
---

This example shows how to authenticate a data source against an in-cluster service protected by Kubernetes RBAC,
such as Thanos Querier or a Prometheus behind `kube-rbac-proxy`, without a long-lived `ServiceAccount` token `Secret`.

The operator requests a short-lived token through the TokenRequest API and refreshes it after 80% of its lifetime.
The token is injected with a jq patch via `spec.patch`:

```yaml
  patch:
    scripts:
      - '.secureJsonData.httpHeaderValue1 = "Bearer " + env.THANOS_TOKEN'
    env:
      - name: THANOS_TOKEN
        valueFrom:
          serviceAccountTokenRef:
            name: grafana-thanos
            audiences:
              - thanos-querier
            expirationSeconds: 3600
```

The `ServiceAccount` must exist in the same namespace as the `GrafanaDatasource`. `audiences` is required, and the
operator can restrict which audiences may be requested, see the [security documentation](/docs/security/#serviceaccount-tokens).

{{< readfile file="resources.yaml" code="true" lang="yaml" >}}
