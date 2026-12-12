---
title: "GrafanaSSOSettings CRD"
linkTitle: "GrafanaSSSOSettings CRD"
---

## Summary

Add a new GrafanaSSOSettings CRD extending the operator with the ability to provision
[SSO Configurations](https://grafana.com/docs/grafana/latest/setup-grafana/configure-access/configure-authentication/) via the [SSO Settings HTTP API](https://grafana.com/docs/grafana/latest/developer-resources/api-reference/http-api/api-legacy/sso-settings/).

## Info

status: Accepted

## Motivation

The Grafana Operator currently supports configuring SSO for internal instances where modifying the grafana.ini is possible.
But external grafana instances does not have the that functionality, despite an API being available since Grafana v11.3.

Additionally, this unlocks an easier way to share SSO configurations across multiple Internal Grafana instances as the SSO settings won't be per Grafana CRD.

## Use Case

Control SSO settings centrally through the operator across a fleet of instances.


## Verification

- Integration tests verifying Grafana/K8s interactions.
- E2E tests for the operator creating GrafanaSilence from baseline definition.


## Proposal

Add a GrafanaSSOSettings CRD that declaratively manages a singular provider per CR.
While adhering to and implementing existing common fields: `instanceSelector`. `suspend`, `resyncPeriod`, `patch`.

### Example Custom Resources

```yaml
---
apiVersion: grafana.integreatly.org/v1beta1
kind: GrafanaSSOSettings
metadata:
  name: github-example
  namespace: grafana
spec:
  instanceSelector:
    matchLabels:
      app: my-grafana-instance
  provider: github
  settings:
    enabled: true
    apiUrl: "https://api.github.com/user"
    scopes: "user:email,read:org"
    # clientId:
    # clientSecret:
  patch:
    scripts:
    - .settings.clientId=env(CLIENT_ID)'
    - .settings.clientSecret=env(CLIENT_SECRET)'
    env:
      - name: CLIENT_ID
        valueFrom:
          secretKeyRef:
            name: github-oauth-credentials
            key: client-id
      - name: CLIENT_SECRET
        valueFrom:
          secretKeyRef:
            name: github-oauth-credentials
            key: client-secret
---
apiVersion: grafana.integreatly.org/v1beta1
kind: GrafanaSSOSettings
metadata:
  name: ldap-example
  namespace: grafana
spec:
  instanceSelector:
    matchLabels:
      app: my-grafana-instance
  provider: ldap
  settings:
    enabled: true
    config:
      servers: [
        - host: "ldap.example.com"
          port: 636
          use_ssl: true
          start_tls: false
          ssl_skip_verify: false
          root_ca_cert: "/etc/grafana/ca.pem"
          bind_dn: "cn=grafana,ou=svc,dc=example,dc=com"
          bind_password: "placeholder"
          timeout: 10
          search_filter: "(uid=%s)"
          search_base_dns: ["ou=users,dc=example,dc=com"]
          attributes:
            name: "givenName"
            surname: "sn"
            username: "uid"
            member_of: "memberOf"
            email: "mail"
          group_mappings:
            - group_dn: "cn=grafana-admins,ou=groups,dc=example,dc=com"
              org_role: "Admin"
              org_id: 1
              grafana_admin: true
            - group_dn: "cn=grafana-editors,ou=groups,dc=example,dc=com"
              org_role: "Editor"
              org_id: 1
            - group_dn: "*"
              org_role: "Viewer"
              org_id: 1
  patch:
    scripts:
    - '.settings.config.servers[0].bind_password=env(BIND_PASSWORD)'
    env:
      - name: BIND_PASSWORD
        valueFrom:
          secretKeyRef:
            name: bind-credentials
            key: bind-pass
```

### Implementation notes

`.spec.settings` should support any valid yaml config and convert it to json.
As shown in the ldap example, the settings objects can have nested objects. Which would be difficult to support.
With how broad the surface is for SSO settings, any validation is likely to be outdated quickly, so allowing everything is easier tonmaintain for is and the users.

`.spec.provider` Should probably not be validated either. I do not expect the list to change much, but if it does, it's mainly a detriment to users not being able to use new options, similar to what we saw with `GrafanaContactPoint#.spec.type`

Since a Grafana instance can have multiple providers, but is limited to one of each. Defining multiple CRs with the same provider, but different `.spec.settings`, could end up in a reconciliation race.
This could be an argument for implementing protection against overwriting existing providers on instances that already contain one with the same `.spec.provider`
Likely similar to how `GrafanaNotificationPolicy` is tracked in the `metadata.annotations` on the matching `Grafana` CRs.
