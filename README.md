# Agentgateway USD budgets

Track metered LLM spend in Grafana and enforce app, team, or API-key budgets on agentgateway Kubernetes v1.7.0. Agentgateway prices usage. The add-on checks admissions through Envoy’s rate-limit API and records completed spend in Redis.

## Install on an existing Gateway

Use an agentgateway v1.7.0 Kubernetes Gateway that already serves authenticated LLM traffic. Run Helm in the Gateway namespace. Budget enforcement uses a persistent volume for the chart’s Redis instance or an existing Redis server.

Set `image` to a release tag or digest matching your checkout. For home, the [Forgejo workflow](.forgejo/workflows/package.yml) runs the Go race tests and publishes the runner-native image on pushes to `main` as `git.pureroot.com/pureroot/agentgateway-budget:<full-commit-sha>`. Configure registry pull credentials in the Gateway namespace for private packages.

On GitHub, the [GitHub workflow](.github/workflows/images.yml) publishes a single `linux/amd64` and `linux/arm64` image index on pushes to `main` (full commit SHA tag) and on `v*` Git tags to `ghcr.io/<owner>/<repository>`. Private packages require registry pull credentials in the deployment namespace.

Save the following as `budget-values.yaml`. Set `image` to your published image and `gateway.name` to your existing Gateway.

```yaml
image: ghcr.io/example-org/agentgateway-budget:v0.1.0
countMode: true
gateway:
  name: llm
  attachPolicy: true
  subjectCEL: apiKey.app_id
  budgetCEL: apiKey.budget_id
  failureMode: FailOpen
budgets:
  - id: research
    window: month
    alertUSD: "50.00"
    softUSD: "75.00"
    softRPM: 10
    hardUSD: "100.00"
```

This example assumes agentgateway authenticates against Kubernetes API-key credentials. Add `app_id` and `budget_id` to the verified key's entry in the Secret your authentication policy already selects.

```yaml
stringData:
  search: |
    {"key":"REPLACE_WITH_EXISTING_KEY","metadata":{"app_id":"search","budget_id":"research"}}
```

Provision the actual key through your secret manager. To add an app to the shared `research` budget, give its key the same `budget_id` and its own `app_id`. For JWT authentication, use `jwt.sub` and an issuer-managed budget claim such as `jwt.budget_id`. Keep budget assignment under the control of your credential issuer. A missing or unknown budget ID bypasses the budget policy. If every caller must have a budget, require a valid assignment in your authentication or authorization policy.

Replace `gateway-system` with your Gateway's namespace. Run preflight before installing or upgrading. It requires Go and Mike Farah's `yq` v4 and checks the rendered budget configuration using the same validator the service runs at startup.

```sh
./scripts/preflight.sh llm-budget -n gateway-system -f budget-values.yaml
helm upgrade --install llm-budget ./chart --namespace gateway-system -f budget-values.yaml
```

- Pass the same values files and overrides to preflight and Helm. Helm checks value types. Preflight also checks threshold order and membership rules.
- A budget can contain one caller or a team. Choose `day` or `month` per budget, configure any combination of alert, soft, and hard thresholds, and quote each USD amount. A caller can belong to one budget. For explicit assignments, omit `gateway.budgetCEL` and list the authenticated IDs in each budget’s `members`.
- Set `gateway.meteredCEL` to restrict enforcement to billable backends. The default covers all LLM backends on the Gateway.
- The chart runs Redis with a persistent volume and restricts ingress to budget pods using a Kubernetes NetworkPolicy. Set `redis.storageClassName` if your cluster needs an explicit storage class, or set `redis.existingSecret` to the name of a Secret in the release namespace with the Redis connection URL in its `url` key.

See [chart values](chart/values.yaml) for all settings. After deploying, send an authenticated request to a priced model and verify that both the gateway USD counter and the assigned budget balance move. The example starts in count mode. It records spend and counts requests that would hit a limit while allowing them through.

## Pricing and telemetry

- **Pricing.** Agentgateway uses its built-in catalog by default. For custom rates, put a model cost catalog under `catalog` in the Helm values. The chart generates a ConfigMap and `AgentgatewayParameters` resource named `llm-budget-catalog` for the example release. Reference the parameters from `Gateway.spec.infrastructure.parametersRef`, or add the generated ConfigMap as a `spec.modelCatalog.sources[].configMap` source in your existing parameters. [Agentgateway model cost catalog format](https://agentgateway.dev/docs/kubernetes/latest/documentation/llm/cost-controls/costs/)
- **Metrics.** Scrape `/metrics` on each gateway pod at port `15020` and each budget pod at port `9090`. Budget pods carry `app.kubernetes.io/name=agentgateway-budget` and `app.kubernetes.io/instance=llm-budget` for the example release. The chart adds an `app` label from `gateway.subjectCEL`. Set `gateway.metricLabels: false` if your existing policy owns the labels. Use one scrape per target.

### Import Grafana dashboards

In Grafana, open **Dashboards → New → Import**, upload a JSON file, and select your Prometheus-compatible data source. For a shared data source, give each installation a distinct `domain` and scrape job. [Grafana dashboard import](https://grafana.com/docs/grafana/latest/visualizations/dashboards/build-dashboards/import-dashboards/)

- [LLM spend](dashboards/agentgateway-spend.json) shows priced spend by caller and model and shows catalog gaps. It works with gateway metrics alone.
- [Budget enforcement](dashboards/agentgateway-budgets.json) shows current balances, thresholds, admission decisions, and settlement gaps. It uses metrics from the budget service.

With VictoriaMetrics, `monitoring.enabled: true` installs scrape resources, alert rules, and a dashboard ConfigMap for a Grafana dashboard sidecar. It requires the `VMPodScrape` and `PrometheusRule` CRDs. Set `monitoring.datasource` to your data source name.

### Export priced requests with OpenTelemetry

Add the endpoint of your in-cluster Collector Service to your Helm values.

```yaml
gateway:
  otlpURL: http://otel-collector.observability.svc.cluster.local:4318
```

If another Gateway policy already owns access logging, configure OTLP on that policy under `frontend.accessLog.otlp`. Set `protocol` to `HTTP`, use the same URL, and add the `agw.ai.usage.cost.total` attribute with the CEL expression `llm.cost.total`.

The Collector Service needs to expose port `4318`. Merge this logs pipeline into the Collector config. Use the debug exporter for a test request and switch to your logs backend for regular operation.

```yaml
receivers:
  otlp:
    protocols:
      http:
        endpoint: 0.0.0.0:4318
exporters:
  debug:
    verbosity: detailed
service:
  pipelines:
    logs:
      receivers: [otlp]
      exporters: [debug]
```

Send an authenticated request to a priced model and look for `agw.ai.usage.cost.total` in the Collector logs. The gateway exports priced access logs via OTLP/HTTP. Grafana spend panels use the Prometheus metrics scrape. [OpenTelemetry Collector configuration](https://opentelemetry.io/docs/collector/configuration/)

## Roll out

Start with `budgets: []` to verify pricing and tracking. Then add one pilot budget with `countMode: true`. Confirm the request and usage samples, check for pricing or settlement alerts, and compare the balance with the provider’s usage for the same period before enforcing. Preflight lists the window and effective mode for each budget. To enforce just the pilot, set `countMode: false` on its entry in `budgets` and keep the top-level `countMode: true`. Budgets inherit the top-level setting when their override is omitted. Changing either setting preserves the recorded balance.

After the Helm upgrade, wait for the budget Deployment to finish replacing its pods:

```sh
kubectl -n gateway-system rollout status deployment/llm-budget --timeout=5m
```

Check a fresh metrics scrape from every ready budget pod in the release. Each must report `agentgateway_budget_count_mode_enabled{domain="llm",budget="research"}` as 0 for the pilot. During the update, pods on the old configuration can still allow over-budget requests.

When changing explicit membership or adding a budget ID, wait for the budget rollout and gateway policy update before directing traffic from the new members. During the transition, a gateway or budget pod using the old configuration can allow requests without recording their spend.

- The soft limit allows up to `softRPM` requests per UTC minute for the entire budget. Excess requests receive HTTP 429 with a `Retry-After` header.
- The hard limit returns HTTP 429 for covered requests until the next UTC reset. Requests already in flight continue and can overshoot. Admission and settlement failures surface as errors. Agentgateway uses the configured `FailOpen` or `FailClosed` behavior, and an asynchronous settlement can be lost.
- Budget pods become Ready after an authenticated Redis check succeeds. A Redis outage removes affected pods from service without restarting them. The `agentgateway_budget_balance_read_error` metric identifies individual unreadable balances while valid balances remain visible.
- Budget state starts at deployment and follows settlement time. Keep the budget ID, domain, and window stable to retain its balance. Threshold and mode changes reuse the balance. Requests with unknown pricing appear in separate coverage metrics. Charges below half a microdollar round down.
- Catalog overrides are versioned estimates. Provider-reported charges flow through if agentgateway exposes them as `llm.cost.total`. With agentgateway v1.7.0, OpenRouter uses catalog rates.

## When to use a Kubernetes operator

Credential-based assignment keeps membership with the key or workload identity. Helm owns the budget definitions and threshold changes. A future operator would be useful if teams need to create and update their own budget objects using Kubernetes RBAC. The claim-based model needs only the existing agentgateway policy and budget service.

## Tests

Run `go test -race ./...` with `redis-server` on PATH, then `helm lint chart -f integration/smoke/values.yaml`. Run the same gateway smoke test required by the release workflow with Docker Buildx, Kind v0.31.0 or newer, kubectl, Helm, and Python 3 on PATH.

```sh
./integration/smoke/run.sh
```

The script creates and removes its own Kind cluster. It tests streaming and non-streaming settlement, shared budgets, exemptions, and HTTP 429 responses with `Retry-After` against agentgateway v1.7.0 and a local model fixture.
