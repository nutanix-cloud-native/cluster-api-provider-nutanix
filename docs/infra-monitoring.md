# CAPX infrastructure metrics

CAPX exposes infrastructure telemetry on the controller-runtime registry at `https://:8443/metrics`. Counters and histograms are registered when the process starts. The machine gauges are a custom collector: each scrape lists `NutanixMachine` objects from the informer cache. Reconcile does not increment or decrement those gauges.

Scrape access is the `capx-metrics-reader` ClusterRole (`nonResourceURLs: ["/metrics"]`, verb `get`). The controller ServiceAccount is not granted that role. CAPX does not bind a Prometheus ServiceAccount to that role. The ServiceMonitor's `bearerTokenFile` is the Prometheus pod token, and a token is not authorization: the Prometheus ServiceAccount still needs `get` on `/metrics`. NKP, or whoever installs Prometheus, creates that binding. A CAPX install outside NKP needs the same binding for the Prometheus ServiceAccount in use. The Service is `capx-controller-manager-metrics-service` (port `https`). `config/prometheus/monitor.yaml` is a ServiceMonitor and `config/prometheus/alerts.yaml` is a PrometheusRule. Both carry `release: kube-prometheus-stack`. `config/default` leaves `../prometheus` commented out, because a cluster without the Prometheus Operator CRDs cannot apply those objects.

These series are management-cluster aggregates. One CAPX process watches many workload clusters and many Prism Centrals. Per-workload-cluster attribution is not a Prometheus label. NKP Pulse, if added later, collects from the custom resources and publishes through CFS. CAPX does not forward Prometheus series to Pulse.

Labels are a closed set. Names, VM UUIDs, Prism task UUIDs, IP addresses, and error text are not labels. High-cardinality series are not pre-filled with zeros.

## Gauges

`capx_infra_machines_ready` counts machines with `status.ready` true that are not deleting.

`capx_infra_machines_failed` counts machines with `status.failureReason` set, labeled `failure_reason`. The values are `CreateError`, `PowerOnError`, and `other`.

`capx_infra_machines_create_stuck` counts machines that are in infrastructure provisioning and are not making progress. A machine counts only when all of the following are true:

- `capx.nutanix.com/vm-create-started-at` is present and older than 8 minutes. CAPX stamps that annotation once, after `spec.bootstrapRef` is set. `metadata.creationTimestamp` is not the clock.
- `status.ready` is false, `status.failureReason` and `status.failureMessage` are empty, and `metadata.deletionTimestamp` is empty.
- The machine is not waiting before infrastructure: the `VMProvisioned` reason is not `ClusterInfrastructureNotReady`, and it is not `ControlplaneNotInitialized` or `BootstrapDataNotReady` while `spec.bootstrapRef` is still unset. Once `spec.bootstrapRef` is set, CAPX no longer writes those two reasons, and the condition keeps the last one until the VM is provisioned. They are stale at that point, so a machine that waited for bootstrap data and then fails before VM creation (Prism Central unreachable, PC version, project or image lookups) still counts.

The threshold is 8 minutes so the stuck gauge and `CAPXInfraVMCreateStuck` (`for: 1m`) can fire before a typical MHC `nodeStartupTimeout` of 10 minutes deletes the Machine. Once MHC deletes, the object leaves the gauge. A machine sitting in the 30-minute `capx.nutanix.com/vm-create-retry-after` backoff is stuck once the start annotation is older than 8 minutes. A controller restart does not reset the clock. The next scrape reads the annotation again.

If listing `NutanixMachine` objects from the cache fails (for example before the cache syncs), that scrape omits the three gauges and increments `capx_infra_machines_collector_errors_total`. The rest of `/metrics` is still served. The list is bounded at 5 seconds, below the default 10-second scrape timeout.

## Counters and histograms

`capx_infra_operations_total` is labeled `resource`, `operation`, and `result` (`success` or `error`). One sample is one completed logical step in the table below, not one Prism HTTP call and not one reconcile. Do not divide `result=success` by the total and call that a Prism success rate. `pc_client_init` has no success sample. An idempotent accept is not also `result=success`. A spec-build success is recorded once per operation per create attempt, and only while `status.vmUUID` is empty and `capx.nutanix.com/vm-creation-task-id` is empty. The attempt is `capx.nutanix.com/vm-create-failure-count`. A later reconcile that repeats an earlier step, or a second image lookup in the same attempt (system disk and bootstrap image), is not another sample.

| `operation` | What one sample is |
| --- | --- |
| `pc_version`, `project`, `project_policy`, `resource_group`, `machine_config`, `subnet_pe`, `category`, `project_assign`, `gpu`, `disk`, `image`, `guest_customization`, `boot_type`, `vm_profile` | One spec-build step. Success uses the gate above. `category` also counts a vHA category create or delete failure. `subnet_pe` also counts a vHA Prism Element lookup failure. `disk` includes storage-container resolution. |
| `vm_lookup` | A FindVM that returns no VM during spec build, or a lookup error. A pre-existing VM is `idempotent_accepts{reason=existing_vm}`, not `result=success`. |
| `vm_create` | One CreateVm attempt. Success when the task succeeds. Attempts 1–3 are retryable errors. The attempt that sets `FailureReason` is terminal, after the status patch succeeds. |
| `power_on` | The power-on task. A known task failure records the task state. Canceled versus failed comes from `Operation.Status`, which Wait sets from the Prism task status, not from the error text. Other wait errors are operation errors. |
| `vm_delete` | The delete task, plus a delete-path VM lookup, in-progress task lookup, or volume-group detach failure. Those lookup and detach failures are not separate operations. |
| `machine_patch` | The first persisted VM identity write, or a patch error. |
| `custom_attributes` | The attribute write API. A VM that already has the attribute is not a sample. |
| `profile_nic` | A VM-profile NIC failure that sets `FailureReason`. |
| `address_assign` | An address assignment failure after the initial NIC wait. The initial wait is not a sample. There is no success sample. |
| `pc_client_init` | A failed Prism client construction. There is no success sample, because this runs at the start of every reconcile. |
| `protection_policy` | One vHA protection-policy create, validate, or delete. |
| `recovery_plan` | One vHA recovery-plan create, validate, or delete. A v3 wait records `state=succeeded` only when it returns nil. A task failure, timeout, context cancel, or task-status read error is an operation error and not a task state. |

`capx_infra_operation_errors_total` adds `outcome` (`terminal` or `retryable`), `class`, and `http_status`. `outcome=terminal` is recorded only after the status patch that persists `status.failureReason` succeeds. If that patch fails, the sample is not recorded and the next reconcile records it once. A second reconcile that still has `failureReason` set does not record it again. `class` describes the failure. It is not the retry decision. `http_status` comes from `converged.APIError.StatusCode` when that type is present. Kubernetes API errors use `class=k8s_api` and `http_status=none`, including a Kubernetes 409.

`class` is one of `rate_limit`, `internal`, `not_found`, `unauthenticated`, `unauthorized`, `client`, `transport`, `task_failed`, `validation`, `k8s_api`. `task_failed` is an HTTP 200 whose Prism task later failed or was canceled. CreateVm attempts 1 through 3 that arm the 30-minute backoff are `outcome=retryable`. The attempt that sets `FailureReason` is `outcome=terminal`.

The following are not operation errors: an in-progress create poll (`errVMCreationInProgress` for QUEUED, RUNNING, or CANCELING), the delayed reconcile while that backoff is active, the initial post-boot wait for a NIC address, and the wait until a metro vHADomain is Ready. A `Tasks.Get` failure that keeps the task annotation is an operation error and is not a task state. A 404 for a task UUID that Prism no longer has is not an operation error: create and delete clear the annotation and look the VM up. There is no `state=error`.

`capx_infra_idempotent_accepts_total` is separate from operation results.

- `reason=existing_vm` is recorded only when FindVM returns a VM while `status.vmUUID` is empty and `capx.nutanix.com/vm-creation-task-id` is empty.
- `reason=already_absent` is recorded only on the initial delete entry when CAPX may submit a delete and the VM is already gone. It is not recorded when CAPX just observed its own deletion task succeed.

`capx_infra_vm_create_duration_seconds` is one CreateVm attempt. The sample is the Prism task's `CompletedTime` minus `CreatedTime` (or `StartedTime` when `CreatedTime` is absent). The 30-minute backoff is not included. The histogram is labeled `result`. Buckets are 5, 10, 20, 30, 45, 60, 90, 120, 180, 240, 300, 450, 600, 900, 1200 seconds. A missing completion timestamp counts the task result and does not record a duration.

`capx_infra_machine_provision_duration_seconds` runs from the start annotation until `status.ready` becomes true, or until `FailureReason` is set. When the success sample is recorded, CAPX also sets `capx.nutanix.com/provision-recorded=true` on the NutanixMachine. A machine with that annotation is never observed again, even by another process: re-adopting its VM after the status was lost (for example after `clusterctl move`, which keeps annotations and drops status) would otherwise record the machine's whole age. Buckets are 30, 60, 90, 120, 180, 240, 300, 450, 600, 900, 1200, 1800 seconds.

`capx_infra_prism_task_duration_seconds` and `capx_infra_prism_task_results_total` use `state` `succeeded`, `failed`, or `canceled`. Async tasks use the task timestamps. A failed CreateVm task is recorded once, when CAPX settles it: adoption, `FailureReason`, or a retry that clears the task annotation. A VM lookup or patch error that keeps the annotation does not record the task, so the next poll of that same task is not a second sample. Synchronous power-on `Wait` uses wall-clock time when the returned error is a known task failure. The task state is `Operation.Status`. A context cancel while Wait is still polling a `CANCELED` task is not a task sample: Wait does not return on that status, so the wall clock would be the reconcile timeout. v3 `WaitForTaskToSucceed` returns success only when the status was `SUCCEEDED`, and that records `state=succeeded`. Any error from that wait (task `FAILED`, transport, timeout, or context cancel) is an operation error and not a Prism task state, because the error does not carry the task status enum. A polled 404 records no duration. Prism task buckets are 1, 2, 5, 10, 20, 30, 60, 90, 120, 180, 300, 600 seconds.

Kubernetes-only reconcilers are not copied onto these series. Their errors stay on `controller_runtime_reconcile_errors_total`. Prism calls use a specific operation (`pc_client_init`, `protection_policy`, `recovery_plan`, and the machine operations below). `NutanixVirtualHADomain` protection-policy and recovery-plan create, validate, and delete paths use `resource=nutanixvirtualhadomain` with `operation=protection_policy` or `recovery_plan`. A recovery-plan wait records `state=succeeded` and wall-clock duration only when `WaitForTaskToSucceed` returns nil. A wait error is an operation error.

## Alerts

`CAPXInfraOperationTerminal` fires when a terminal series increases, or when the series is new in the last 15 minutes. `increase()` alone misses the first sample of a new series. A series that is only new to Prometheus is not a new failure: the new-series branch also requires that the same target (`job`, `instance`) was scraped with `up == 1` 15 minutes earlier, or that the pod's `process_start_time_seconds` is less than 20 minutes old. The first scrape of a new ServiceMonitor, a Prometheus restart without data, or a scrape gap longer than 15 minutes therefore does not fire for old failures. A failure recorded right after a controller restart still fires.

`CAPXInfraOperationRetrying` fires fast and then holds. It starts when `outcome=retryable` moved in at least 3 different scrapes within 5 minutes (`changes()`), held for 2 minutes, so a sustained failure fires in about 3 to 4 minutes. One failure, or a retry blip inside one or two scrapes, never fires. Failed reconciles back off up to `--rate-limiter-max-delay` (15 minutes by default), so later failures can be 15 or more minutes apart. While the alert is already firing, any retryable failure in the last 20 minutes keeps it firing (the rule reads its own `ALERTS` series). It resolves about 20 minutes after the last failure. The counter cannot tell a recovery from the wait before the next retry, so after a short outage that fired, the alert can stay up to 20 minutes. Raise the 20-minute window if `--rate-limiter-max-delay` is raised above about 18 minutes. Sticky CreateVm failures (30 minutes apart) are covered by `CAPXInfraVMCreateRetrying`.

`CAPXInfraVMCreateRetrying` fires when there has been at least one retryable `vm_create` `task_failed` sample in the last 35 minutes, held for 5 minutes. That covers the sticky CreateVm path (up to 4 attempts, 30 minutes apart) while CAPX is still retrying, so an admin can fix Prism Central before the fourth failure. The first failed task creates the series, so it is matched as a new series, with the same guard as `CAPXInfraOperationTerminal` (35-minute lookback, pod younger than 40 minutes).

`CAPXInfraVMCreateExhausted` fires when a terminal `vm_create` sample appears, with the same new-series guard as `CAPXInfraOperationTerminal`. That is either the fourth confirmed CreateVm failure, or the first one when Prism returns a non-retryable error (for example not enough cores or memory). CAPX has set `FailureReason=CreateError` and will not retry automatically.

### One sample per event

A reconcile can read a `NutanixMachine` from the informer cache before CAPX's own patch to it is visible. That reconcile repeats work CAPX has already done, so it must not record the same samples again. CAPX keeps an in-process ledger (`pkg/metrics/ledger.go`, entries kept for 30 minutes) and records each of the following once:

- a terminal sample and its provision-duration sample: once per machine.
- a provision-duration sample on success: once per machine.
- a terminal Prism task state, plus the `vm_create` / `vm_delete` success or retryable failure that follows from it: once per Prism task ID.
- spec-build step successes: once per operation per create attempt (`capx.nutanix.com/vm-create-failure-count`). Not again when a later reconcile repeats the step, once CAPX has submitted CreateVm for that attempt, or after a terminal failure is committed (a failure before CreateVm, such as image not found).
- `capx.nutanix.com/vm-create-started-at`: a stale reconcile reuses the first stamp and does not write a later time.

The ledger is empty after a restart. That is safe: the cache is synced from the API server, and the persisted FailureReason, Ready, task and `capx.nutanix.com/provision-recorded` annotations cover the same cases.

`CAPXInfraVMCreateSlow` and `CAPXInfraPrismTaskSlow` require 10 observations in 15 minutes and hold for 10 minutes. The VM create alert uses `result=success` only.

`CAPXInfraVMCreateStuck` fires when the stuck gauge stays above zero for 1 minute. Machines in the sticky CreateVm backoff are stuck once the start annotation is older than 8 minutes.

`CAPXInfraMachinesFailed` fires when `capx_infra_machines_failed` stays above zero for 5 minutes, labeled `failure_reason`. Terminal and exhausted alerts are edge-triggered and clear after the 15-minute window even when machines remain failed; this alert covers that ongoing state.
