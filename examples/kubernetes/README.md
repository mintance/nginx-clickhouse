# Kubernetes Deployment Examples

Example manifests for deploying nginx-clickhouse in Kubernetes. Two deployment modes are provided:

## Sidecar Mode

Runs nginx-clickhouse alongside NGINX in the same pod, reading logs from a shared `emptyDir` volume. The manifest sets `CHECKPOINT_PATH=/var/lib/nginx-clickhouse/checkpoint.json` on the same `emptyDir` volume; it survives container restarts.

```sh
kubectl apply -f sidecar-deployment.yaml
```

Best for: per-pod log collection, application-level NGINX instances.

You will need to create a ConfigMap with your `config.yml` (see [`config-sample.yml`](../../config-sample.yml)) and a Secret for ClickHouse credentials. Both are referenced in the manifest.

## DaemonSet Mode

Runs one nginx-clickhouse instance per node, reading from a `hostPath` log directory. The manifest sets `CHECKPOINT_PATH=/var/lib/nginx-clickhouse/checkpoint.json` on a `hostPath` volume mounted at the same path.

```sh
kubectl apply -f daemonset.yaml
```

Best for: node-level NGINX (ingress controllers), centralized log collection.

## Kubernetes Metadata Enrichment

The manifests inject pod metadata via the [Downward API](https://kubernetes.io/docs/concepts/workloads/pods/downward-api/) as `ENRICHMENT_*` env vars. Any `ENRICHMENT_` env var not matching a known field (`HOSTNAME`, `ENVIRONMENT`, `SERVICE`) is automatically added to the enrichment extra map:

| Env Var | Source | Extra Key |
|---|---|---|
| `ENRICHMENT_HOSTNAME` | `metadata.name` | (sets hostname) |
| `ENRICHMENT_POD_NAMESPACE` | `metadata.namespace` | `pod_namespace` |
| `ENRICHMENT_NODE_NAME` | `spec.nodeName` | `node_name` |
| `ENRICHMENT_POD_IP` | `status.podIP` | `pod_ip` |

Map these to ClickHouse columns via `_extra.<key>` in the column mapping:

```yaml
columns:
  PodNamespace: _extra.pod_namespace
  NodeName: _extra.node_name
  PodIP: _extra.pod_ip
```

## Health Checks

Both manifests use `/livez` for the liveness probe and `/healthz` for the readiness probe. `/livez` returns 200 while the process runs. `/healthz` returns 200 when ClickHouse is reachable and connects if there is no connection yet.

## Prometheus Integration

All manifests include pod annotations for annotation-based scraping:

```yaml
prometheus.io/scrape: "true"
prometheus.io/port: "2112"
prometheus.io/path: "/metrics"
```

For Prometheus Operator, create a [ServiceMonitor](https://prometheus-operator.dev/docs/api-reference/api/#monitoring.coreos.com/v1.ServiceMonitor) targeting the `metrics` port (2112).

## Customization

- **Resources**: Uncomment and adjust `resources` blocks in the Deployment/DaemonSet.
- **Node selection**: Uncomment `nodeSelector` and `tolerations` in the DaemonSet.
- **TLS**: Add TLS env vars to the container spec (see main [README](../../README.md#tls--secure-connections)).
- **Disk buffer**: Add a `PersistentVolumeClaim` volume and set `BUFFER_TYPE=disk` + `BUFFER_DISK_PATH`. Also set `strategy: {type: Recreate}` on the Deployment. Only one pod can use the buffer at a time, so a rolling update would never finish. The checkpoint defaults to `<disk_path>/checkpoint.json`, so it lives on the same volume.
