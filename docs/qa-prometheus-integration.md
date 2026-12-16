# QA guide: CAPX Prometheus integration

Use this with [infra-monitoring.md](infra-monitoring.md). Alert objects live in `config/prometheus/alerts.yaml`. The scrape object is `config/prometheus/monitor.yaml`.

Pulse CFS publishing is out of scope. Do not expect CAPX to forward Prometheus series into Pulse.

## 1. What you are proving

CAPX registers infrastructure counters and histograms on the controller-runtime registry at `https://:8443/metrics`. Machine gauges are **not** Inc/Dec in Reconcile. A custom collector lists `NutanixMachine` objects from the informer cache on every scrape.

Pass means:

- Counters move once per logical Prism attempt, not once per in-progress poll or lifecycle requeue.
- `outcome=terminal` appears only after `status.failureReason` is set.
- Gauges match the objects in the API after a scrape, including after a controller restart.
- `/metrics` never contains machine names, VM UUIDs, Prism task UUIDs, IPs, or error text as labels.
- Alerts fire for the first terminal sample, for sustained retryable failures, for slow p95 with enough samples, and for stuck machines.

## 2. Build and install under test

After `config/default` namePrefix `capx-`:

| Object | Name |
| --- | --- |
| Namespace | `capx-system` |
| Deployment | `capx-controller-manager` |
| Metrics Service | `capx-controller-manager-metrics-service` |
| Metrics port | `https` / `8443` |
| ClusterRole for GET `/metrics` | `capx-metrics-reader` |
| ServiceMonitor | `capx-controller-manager-metrics-monitor` |
| PrometheusRule | `capx-controller-manager-infra-alerts` |

`config/default/kustomization.yaml` leaves `- ../prometheus` commented. A plain kind cluster has no Prometheus Operator CRDs, so those two objects are not installed by `clusterctl init`. The `/metrics` endpoint still exists. On NKP, apply the ServiceMonitor and PrometheusRule after the operator CRDs exist.

The ServiceMonitor authenticates with the Prometheus pod's service account token. That token can scrape `/metrics` only after something binds that ServiceAccount to `capx-metrics-reader`. CAPX ships the ClusterRole and does not ship that binding, because the Prometheus ServiceAccount name is owned by the platform. NKP creates the binding for its Prometheus. Outside NKP, bind the Prometheus ServiceAccount you actually run. The QA account below is a separate identity; a successful scrape with it does not show that the ServiceMonitor's token is authorized.

`insecureSkipVerify: true` is required for this endpoint. controller-runtime generates a self-signed certificate for `:8443` and does not publish that CA. Prometheus cannot verify it with the cluster CA. Skipping verification does not authorize the scrape; the bearer token and `capx-metrics-reader` still do. Do not turn verification on until that serving CA is mounted into Prometheus.

Confirm the running image is the build under test:

```bash
kubectl -n capx-system get deploy capx-controller-manager \
  -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}'
kubectl -n capx-system get pods -l control-plane=controller-manager \
  -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.containerStatuses[0].imageID}{"\n"}{end}'
```

`imagePullPolicy` is often `IfNotPresent`. Use a new tag, or delete the pod after importing the image, and confirm `imageID` changed.

## 3. Scrape `/metrics`

The controller ServiceAccount does **not** have `capx-metrics-reader`. Bind a test account:

```bash
kubectl -n capx-system create sa capx-metrics-qa
kubectl create clusterrolebinding capx-metrics-qa \
  --clusterrole=capx-metrics-reader \
  --serviceaccount=capx-system:capx-metrics-qa
TOKEN=$(kubectl -n capx-system create token capx-metrics-qa --duration=1h)
kubectl -n capx-system port-forward svc/capx-controller-manager-metrics-service 8443:8443 &
curl -sk -H "Authorization: Bearer $TOKEN" https://127.0.0.1:8443/metrics | grep '^capx_infra_'
```

Expect at least:

```text
# HELP capx_infra_machines_ready
# TYPE capx_infra_machines_ready gauge
capx_infra_machines_ready <n>
# HELP capx_infra_machines_create_stuck
# TYPE capx_infra_machines_create_stuck gauge
capx_infra_machines_create_stuck <n>
```

`capx_infra_machines_failed` appears only when at least one machine has `status.failureReason`. Empty failed reasons are not pre-filled with zeros.

Forbidden in the scrape text as label values: machine names, cluster names, VM UUIDs, task UUIDs, IP addresses, Prism error sentences.

## 4. Gauge rules (scrape-time)

| Metric | Counts when |
| --- | --- |
| `capx_infra_machines_ready` | `status.ready=true`, not deleting, no failureReason |
| `capx_infra_machines_failed{failure_reason=...}` | `status.failureReason` set; label is `CreateError`, `PowerOnError`, or `other` |
| `capx_infra_machines_create_stuck` | start annotation older than 8 minutes, not Ready, no FailureReason/FailureMessage, not deleting, and VMProvisioned reason is not a pre-bootstrap wait |

Stuck clock:

- Starts when CAPX stamps `capx.nutanix.com/vm-create-started-at` after bootstrap data is available.
- Does **not** use `metadata.creationTimestamp`.
- Excludes `ClusterInfrastructureNotReady`. Excludes `ControlplaneNotInitialized` and `BootstrapDataNotReady` only while `spec.bootstrapRef` is unset: after that those reasons are stale, so a machine that waited for bootstrap data and then fails before VM creation (for example Prism Central unreachable) **is** stuck.
- If the cache List fails, that scrape omits the three gauges and increments `capx_infra_machines_collector_errors_total`; the rest of `/metrics` is still served.
- A machine in the 30-minute `capx.nutanix.com/vm-create-retry-after` backoff **is** stuck once the start annotation is older than 8 minutes.
- The 8-minute threshold is below a typical MHC `nodeStartupTimeout` of 10 minutes, so the stuck gauge can rise before MHC deletes the Machine.

Restart the controller pod. The gauges must still match the API. There is no in-memory Inc/Dec state to rebuild.

A machine whose provision success was recorded has `capx.nutanix.com/provision-recorded=true`. Clearing its `status` (as `clusterctl move` does) and letting CAPX re-adopt the VM must add `idempotent_accepts{reason="existing_vm"}` and no second `machine_provision_duration_seconds` sample.

## 5. Counter and histogram rules

`capx_infra_operations_total` uses `result=success|error`. It is not a success rate for every Prism call. Read the operation table in `docs/infra-monitoring.md` before dividing the two results. `pc_client_init` and `address_assign` have no success sample.

`capx_infra_operation_errors_total` uses `outcome=terminal|retryable`, `class`, and `http_status`.

| Rule | Expected |
| --- | --- |
| In-progress create poll (QUEUED/RUNNING/CANCELING) | No `operations_total` increment |
| Create attempts 1–3 that arm the 30-minute backoff | `class=task_failed`, `outcome=retryable` |
| Attempt that sets `FailureReason` | `outcome=terminal` once, after the status patch succeeds. A failed status patch does not record it. Later reconciles do not add another terminal sample. |
| Initial empty-NIC address wait | Not an operation error |
| Delayed reconcile while create backoff is active | Not an operation error |
| `Tasks.Get` 404 for a polled task UUID (annotation cleared, then VM lookup) | Not an operation error; **no** prism duration |
| `Tasks.Get` error that keeps the task annotation | Operation error; **no** prism duration; **no** `state=error` |
| Metro machine waiting for vHADomain Ready | Not an operation error (`category` is not incremented on each requeue) |
| Spec-build step repeated in the same create attempt | One `operations_total` success for that operation. The attempt is `vm-create-failure-count` |
| Power-on task failure | `state` comes from `Operation.Status`. An error string that contains `was canceled` does not by itself set `state=canceled` |
| Kubernetes patch 409 | `class=k8s_api`, `http_status=none` |
| HTTP 200 + Prism task FAILED | `class=task_failed`, `http_status=none` |
| `existing_vm` | Only when FindVM hits a VM with empty `status.vmUUID` and empty `vm-creation-task-id` |
| `already_absent` | Only on the first delete entry when CAPX may submit delete and the VM is already gone |

Histograms:

- `capx_infra_vm_create_duration_seconds` — one CreateVm attempt from Prism task timestamps. Backoff is excluded. Buckets include 300 and above so a 300s p95 alert can fire.
- `capx_infra_machine_provision_duration_seconds` — start annotation until Ready or FailureReason.
- `capx_infra_prism_task_*` — `state` is only `succeeded`, `failed`, `canceled`. Synchronous power-on and recovery-plan Wait use wall clock.

vHA Prism calls use `resource=nutanixvirtualhadomain` with `operation=protection_policy` or `recovery_plan`. Kubernetes-only controllers do not duplicate `controller_runtime_reconcile_errors_total` onto these series.

## 6. Suggested negative scenarios

Use a management cluster with this CAPX build and a Prism Central you may create and delete VMs on. Clean up every test VM and temporary subnet.

| Scenario | Expect |
| --- | --- |
| Missing PE name | Terminal `subnet_pe` (usually `client` / validation). One terminal sample. Stuck clears. Failed gauge `CreateError`. |
| Missing subnet name | Same pattern on `subnet_pe`. |
| Missing subnet UUID | Terminal `subnet_pe` with `class=not_found` when Prism returns not-found. |
| Missing image | Terminal `image`. No extra `disk` series for the same failure. |
| DHCP / task FAILED (HTTP 200) | `class=task_failed`. Attempts 1–3 retryable. Attempt 4 terminal. Create duration samples the failed attempt; backoff time is not in that sample. After attempt 1, `CAPXInfraVMCreateRetrying` should fire within about 5 minutes and stay relevant across the 30-minute gap. After attempt 4, `CAPXInfraVMCreateExhausted` fires. |
| Existing VM adopt | `idempotent_accepts{reason=existing_vm}` once; no extra `vm_create` success or create-duration sample on later reconciles. |
| Delete when VM already gone | `already_absent` only on the initial allow-submit path. |
| Power-on failure | `failure_reason=PowerOnError` on the failed gauge. |

Do not put the Prism failure sentence into a Prometheus label. It belongs on `status.failureMessage` and in the log.

## 7. Alerts

| Alert | Trigger |
| --- | --- |
| `CAPXInfraOperationTerminal` | `increase(...{outcome="terminal"}[15m]) > 0` **or** the series is new (`metric > 0 unless metric offset 15m`) and the target was up 15m ago or the pod started less than 20m ago (old counters on a first scrape or after a long scrape gap do not fire) |
| `CAPXInfraOperationRetrying` | Start: `sum by (resource, operation, class) (changes(...{outcome="retryable"}[5m])) >= 3`, for 2m (fires about 3-4m into a sustained failure; 1 failure or a blip within 1-2 scrapes never fires). Stay: while already firing, `increase(...[20m]) > 0` keeps it firing across the 15m max backoff (reads its own `ALERTS` series). Resolves about 20m after the last failure. |
| `CAPXInfraVMCreateRetrying` | `increase(...{operation="vm_create",outcome="retryable",class="task_failed"}[35m]) >= 1` **or** the series is new in 35m (same guard as Terminal, 35m / 40m), for 5m. Fires for the first failed task. Covers the sticky CreateVm path (4 attempts, 30m apart) while CAPX is still retrying. Fix Prism Central before attempt 4. |
| `CAPXInfraVMCreateExhausted` | Terminal `vm_create` sample (same first-sample pattern and guard as OperationTerminal). Fourth CreateVm failure, or the first for a non-retryable Prism error such as not enough cores; CAPX set `FailureReason=CreateError`. |
| `CAPXInfraVMCreateSlow` | success p95 > 300s over 15m, at least 10 success samples, for 10m |
| `CAPXInfraPrismTaskSlow` | p95 > 120s over 15m, at least 10 samples, for 10m |
| `CAPXInfraVMCreateStuck` | `capx_infra_machines_create_stuck > 0` for 1m |

Validate expressions without a live cluster:

```bash
# Extract the groups: document from the PrometheusRule, then:
docker run --rm --entrypoint promtool -v "$HOME/capx-prom-rules:/rules:ro" \
  prom/prometheus:v2.55.1 check rules /rules/alerts.yml
docker run --rm --entrypoint promtool -v "$HOME/capx-prom-rules:/rules:ro" \
  prom/prometheus:v2.55.1 test rules /rules/alerts_test.yml
```

Mount rules from `$HOME`, not `/tmp`. Docker Desktop on macOS often turns a `/tmp` bind into an empty directory.

## 8. Automated e2e

The CAPX e2e suite creates a kind management cluster and installs CAPX unless `-e2e.use-existing-cluster=true`.

```bash
LABEL_FILTERS='metrics' make test-e2e-cilium
```

That path:

1. Builds the CAPX image and e2e templates.
2. Creates (or reuses) the management cluster.
3. Installs Cluster API providers including CAPX.
4. Runs the `metrics` labeled specs: scrape auth, gauge series presence, and scrape-time ready/failed/stuck updates from `NutanixMachine` objects that do not need Prism.

Issues to plan for:

- Full e2e still needs a working container engine and the e2e config variables from `test/e2e/config/nutanix.yaml` even when the metrics specs do not create a workload cluster on Prism.
- `kind load` can fail on some Docker Desktop / containerd setups (`unknown containerd config version: 4`). Import with `ctr` into the kind node if that happens.
- Black Duck / security checks on a PR that targets a non-`main` base may fail or skip the main Build/Lint/Test jobs. Run unit tests locally with envtest assets before review.
- Do not run the broad Nutanix quickstart matrix for this change unless you intentionally want Prism coverage.

## 9. Cleanup checklist

- [ ] Delete test workload clusters and NutanixMachines.
- [ ] Delete temporary subnets and holder VMs on Prism Central.
- [ ] Remove `capx-metrics-qa` ServiceAccount and ClusterRoleBinding.
- [ ] Confirm no credentials or kubeconfigs were committed.
