# QA guide: CAPX Prometheus integration

Use this document to test the CAPX infrastructure metrics and alerts. The metric catalog is [infra-monitoring.md](infra-monitoring.md). The alert objects are `config/prometheus/alerts.yaml`. The scrape object is `config/prometheus/monitor.yaml`.

Pulse, upgrade preflight, and Kommander UpgradePlan are not part of this test. Do not expect a Prometheus series for them.

## 1. What you are proving

CAPX exposes its own metrics on the controller-runtime HTTPS endpoint `/metrics`. A closed set of labels describes the infrastructure step. The Prism sentence, machine name, cluster name, VM UUID, and Prism task UUID stay on the NutanixMachine status and in the controller log. They are never Prometheus labels.

Pass means all of the following:

- Every metric in section 6 moves on the scenario that owns it, and only on that scenario.
- Every alert in section 12 fires on its trigger and clears when the trigger is gone.
- A scrape of `/metrics` contains none of the forbidden label values in section 4.
- Deleting the test machines returns the gauges to zero.
- No test VM, subnet, or credential is left on Prism Central.

## 2. Build and install under test

Deploy the CAPX build that contains this change. On a management cluster the default names after `config/default` kustomize are:

| Object | Name |
| --- | --- |
| Namespace | `capx-system` |
| Deployment | `capx-controller-manager` |
| Metrics Service | `capx-controller-manager-metrics-service` |
| Metrics port | `https` / `8443` |
| ClusterRole that may GET `/metrics` | `capx-metrics-reader` |
| ServiceMonitor | `capx-controller-manager-metrics-monitor` |
| PrometheusRule | `capx-controller-manager-infra-alerts` |

`config/default/kustomization.yaml` leaves `- ../prometheus` commented. A plain kind cluster has no Prometheus Operator CRDs, so those two objects are not installed by `clusterctl init`. The `/metrics` endpoint still exists. Test it with curl on kind. On NKP, apply the ServiceMonitor and PrometheusRule after the operator CRDs exist (section 13).

Confirm the running image is the build you intend to test:

```bash
kubectl -n capx-system get deploy capx-controller-manager \
  -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}'
kubectl -n capx-system get pods -l control-plane=controller-manager \
  -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.containerStatuses[0].imageID}{"\n"}{end}'
```

`imagePullPolicy` is `IfNotPresent`. Loading a new image under a tag that is already present on the node does not change the running container. Use a new tag, or delete the pod after the new image is in the node's container store, and confirm `imageID` changed.

## 3. Environment

You need a management cluster with Cluster API and this CAPX build, plus a Prism Central where you may create and delete VMs.

Set these to your lab. The samples below use the names from a pc-dev run. Replace them. Do not commit the password.

```bash
export NS=capx-qa-ns
export CLUSTER=capx-qa
export PE_NAME=ncn-dev-sandbox          # a Prism Element that exists
export SUBNET_NAME=vlan173              # a subnet on that PE with free DHCP addresses
export IMAGE_NAME=nkp-rocky-9.8-1.37.1-20261022201816
export KUBERNETES_VERSION=v1.37.1
export CONTROL_PLANE_ENDPOINT_IP=10.23.129.241   # any free IP; it is not consumed when create fails first
export NUTANIX_ENDPOINT=pc.example.com
export NUTANIX_PORT=9440
export NUTANIX_USER=replace-me
export NUTANIX_PASSWORD=replace-me
export NUTANIX_INSECURE=true            # or false plus the PC CA bundle
export WORKER_MACHINE_COUNT=0
export CONTROL_PLANE_MACHINE_COUNT=1
```

Generate the workload cluster from the CAPX template and strip the KubeadmControlPlane taints if the management cluster does not have the `MachineTaintPropagation` feature gate. The API rejects those taints otherwise, and no NutanixMachine is created:

```text
spec.machineTemplate.spec.taints: Forbidden: MachineTaintPropagation feature gate is disabled
```

```bash
clusterctl generate cluster "$CLUSTER" -i nutanix:<provider-version> \
  --target-namespace "$NS" > "/tmp/${CLUSTER}.yaml"
```

In the generated `NutanixMachineTemplate`, the fields you will edit per scenario are:

```yaml
spec:
  template:
    spec:
      cluster:
        name: ncn-dev-sandbox
        type: name
      image:
        name: nkp-rocky-9.8-1.37.1-20261022201816
        type: name
      subnet:
      - name: vlan173
        type: name
```

Apply one scenario at a time unless the scenario says to run them together. Record a metric snapshot before each apply (section 5). Delete the Cluster when the scenario's checks pass.

Worker replicas stay 0 unless the scenario says otherwise. A worker Machine does not get bootstrap data until the control plane is initialized, so it will not call Prism. Do not use a worker to test create failures.

## 4. Label rules QA must enforce on every scrape

Allowed label keys on the CAPX series in this change:

| Metric | Labels |
| --- | --- |
| `capx_infra_operations_total` | `resource`, `operation`, `result` |
| `capx_infra_operation_errors_total` | `resource`, `operation`, `outcome`, `class`, `http_status` |
| `capx_infra_machines_failed` | `resource`, `operation` |
| `capx_infra_machines_ready` | `resource` |
| `capx_infra_machines_create_stuck` | `resource` |
| `capx_infra_vm_create_duration_seconds` | `resource`, `result` |
| `capx_infra_prism_task_duration_seconds` | `resource`, `operation`, `state` |
| `capx_infra_prism_task_results_total` | `resource`, `operation`, `state` |
| `capx_infra_idempotent_accepts_total` | `resource`, `operation`, `reason` |

Closed values:

| Label | Allowed values |
| --- | --- |
| `resource` | `nutanixmachine`, `nutanixcluster`, `nutanixfailuredomain`, `nutanixmetro`, `nutanixmetrosite`, `nutanixvirtualhadomain`, `metroscaledownbalancer` |
| `result` | `success`, `error` |
| `outcome` | `terminal`, `retryable` |
| `class` | `rate_limit`, `internal`, `not_found`, `unauthenticated`, `unauthorized`, `client`, `transport` |
| `http_status` | `none`, `400`, `401`, `403`, `404`, `408`, `409`, `412`, `428`, `429`, `500`, `502`, `503`, `504`, `other` |
| `state` | `succeeded`, `failed`, `canceled`, `error` |
| `reason` | `existing_vm`, `already_absent` |
| `operation` | The inventory in section 6. No other string. |

After every scenario, save the scrape and fail the test if any CAPX series contains any of these:

- the machine name (`capx-qa-kcp-...`)
- the namespace
- the cluster name
- a Prism Element name you typed
- a subnet name you typed
- an image name
- a VM UUID (`status.vmUUID`)
- a Prism task UUID (the `ZXJnb24=:` prefix in the log)
- an IP address
- the text of `status.failureMessage`

```bash
# $SCRAPE is the file from section 5. $MACHINE is the NutanixMachine name.
# $VMUUID is status.vmUUID. Use the values from this run.
grep -E "^capx_infra_" "$SCRAPE" \
  | grep -E "${MACHINE}|${NS}|${CLUSTER}|${PE_NAME}|${SUBNET_NAME}|${IMAGE_NAME}|${VMUUID}|ZXJnb24=" \
  && echo FAIL: identifier leaked into a label \
  || echo PASS: no identifier labels
```

`status.failureReason` is only `CreateError` or `PowerOnError`. The long Prism sentence is `status.failureMessage`. Alerts name `operation` and `class`. The sentence is read from the object:

```bash
kubectl -n "$NS" get nutanixmachine -o custom-columns=\
NAME:.metadata.name,READY:.status.ready,REASON:.status.failureReason,MSG:.status.failureMessage
```

## 5. How to scrape

The controller ServiceAccount receives HTTP 403 on `/metrics`. That is expected. A client that holds `capx-metrics-reader` receives HTTP 200.

```bash
kubectl -n capx-system create clusterrolebinding capx-qa-metrics \
  --clusterrole=capx-metrics-reader \
  --serviceaccount=capx-system:default \
  --dry-run=client -o yaml | kubectl apply -f -

kubectl -n capx-system delete pod metrics-curl --ignore-not-found
kubectl -n capx-system run metrics-curl --image=curlimages/curl:8.11.1 --restart=Never --command -- sleep 3600
kubectl -n capx-system wait --for=condition=Ready pod/metrics-curl --timeout=60s

kubectl -n capx-system exec metrics-curl -- sh -c \
  'curl -sk -o /tmp/m -w "%{http_code}\n" -H "Authorization: Bearer $(cat /var/run/secrets/kubernetes.io/serviceaccount/token)" https://capx-controller-manager-metrics-service.capx-system.svc:8443/metrics'
```

The printed code must be `200`. Copy the body off the pod:

```bash
kubectl -n capx-system exec metrics-curl -- cat /tmp/m > "/tmp/capx-metrics-$(date +%H%M%S).txt"
export SCRAPE=/tmp/capx-metrics-<that-stamp>.txt
grep -E '^capx_infra_' "$SCRAPE"
```

Take one scrape before the scenario and one after. Diff only the `capx_infra_` lines. Counters only show series that have increased at least once since process start. A missing series means zero, not a broken endpoint.

Gauges (`capx_infra_machines_ready`, `capx_infra_machines_failed`, `capx_infra_machines_create_stuck`) live in the controller process. A pod restart sets them to zero until the next reconcile of each machine. Ready machines are reconciled again within 10 minutes. Failed and stuck gauges are rebuilt only when a later reconcile records that state again. `capx_infra_machines_failed` does not rebuild from `status.failureReason` after a restart, because the operation label is not stored on the object.

## 6. Metric inventory and the sample you should see

`resource="nutanixmachine"` unless the row says otherwise. Samples are the shape, not a required absolute value. Compare before and after.

### 6.1 `capx_infra_operations_total`

One attempt of one step.

```text
capx_infra_operations_total{operation="subnet_pe",resource="nutanixmachine",result="success"} 1
capx_infra_operations_total{operation="vm_create",resource="nutanixmachine",result="success"} 1
capx_infra_operations_total{operation="vm_create",resource="nutanixmachine",result="error"} 1
capx_infra_operations_total{operation="power_on",resource="nutanixmachine",result="success"} 1
```

`result="error"` increases together with `capx_infra_operation_errors_total` for the same attempt. `result="success"` increases when that step completes.

A successful control-plane create on a PC older than 7.6 increases success for: `pc_version`, `project`, `project_policy`, `vm_lookup`, `request_id`, `machine_config`, `subnet_pe`, `category` (three category steps, so +3), `project_assign`, `gpu`, `disk`, `guest_customization`, `boot_type`, `image`, `vm_create`, `power_on`, `custom_attributes`, `machine_patch`. It does not increase `resource_group`. That step runs only on Prism Central 7.6 or newer when a project is set.

`vm_create` success is one sample for the create that called Prism. Finding the VM again on a later reconcile does not add another `vm_create` success and does not add another create-duration sample. That later pass is `capx_infra_idempotent_accepts_total`.

`power_on` success is one sample when the power-on task succeeds. A VM that is already on does not add another sample.

Non-machine controllers add `operation="reconcile"` on `resource` `nutanixcluster`, `nutanixfailuredomain`, `nutanixmetro`, `nutanixmetrosite`, `nutanixvirtualhadomain`, or `metroscaledownbalancer`. A quiet management cluster still increases `nutanixcluster` and `metroscaledownbalancer` reconcile success, because those controllers requeue. That is expected. It is not a VM create.

### 6.2 `capx_infra_operation_errors_total`

```text
capx_infra_operation_errors_total{class="client",http_status="none",operation="subnet_pe",outcome="terminal",resource="nutanixmachine"} 1
capx_infra_operation_errors_total{class="not_found",http_status="none",operation="subnet_pe",outcome="terminal",resource="nutanixmachine"} 1
capx_infra_operation_errors_total{class="client",http_status="none",operation="image",outcome="terminal",resource="nutanixmachine"} 1
capx_infra_operation_errors_total{class="transport",http_status="none",operation="vm_create",outcome="retryable",resource="nutanixmachine"} 5
```

| `class` | When you should see it |
| --- | --- |
| `client` | Local configuration error (`terminalError`), or a Prism API error that is not 401, 403, 404, 429, or 5xx. A missing Prism Element name and a missing subnet name land here. `http_status` is `none` when the error has no HTTP code. |
| `not_found` | Prism returned not-found. A subnet UUID that does not exist lands here. `http_status` stays `none` when the client error text has no `404` token. |
| `unauthenticated` | HTTP 401. |
| `unauthorized` | HTTP 403. |
| `rate_limit` | HTTP 429. |
| `internal` | HTTP 500-599 from the Prism client. |
| `transport` | The error is not a Prism `APIError`. Network failures and a Prism task Wait that does not surface as an `APIError` land here. |

`outcome="terminal"` means CAPX set `status.failureReason` and will not keep creating that machine. A second reconcile, and a wrapper that sees the same failure, must not add a second terminal sample for that machine. `outcome="retryable"` means the same object is reconciled again, and each reconcile adds a sample.

### 6.3 Gauges

```text
capx_infra_machines_ready{resource="nutanixmachine"} 1
capx_infra_machines_failed{operation="image",resource="nutanixmachine"} 1
capx_infra_machines_create_stuck{resource="nutanixmachine"} 1
```

Ready counts machines with `status.ready=true`. Failed counts machines this process has marked failed, by the operation that failed them. Stuck counts machines that are not Ready, have no `failureReason` and no `failureMessage`, and whose annotation `capx.nutanix.com/vm-create-started-at` is older than 10 minutes.

A terminal failure clears stuck. Ready clears stuck. Delete clears ready, failed, and stuck for that machine.

### 6.4 Create duration

`capx_infra_vm_create_duration_seconds` is the time from FindVM through VMProvisioned, or through the create error. Buckets are 1, 2, 5, 10, 30, 60, 120, 300, 600, 900 seconds.

A failed subnet lookup still observes `result="error"`, because the create attempt ended in error. Adopting an existing VM does not observe this histogram.

A healthy create on pc-dev landed under 60 seconds. Your lab can differ. The slow alert needs the p95 of successes above 300 seconds, so a normal create must not fire it.

### 6.5 Prism task wait

```text
capx_infra_prism_task_results_total{operation="vm_create",resource="nutanixmachine",state="succeeded"} 1
capx_infra_prism_task_results_total{operation="power_on",resource="nutanixmachine",state="succeeded"} 1
capx_infra_prism_task_duration_seconds_count{operation="vm_create",resource="nutanixmachine",state="succeeded"} 1
```

`state="succeeded"` is a Wait that returned nil. `state="failed"` is a Wait error that is a Prism `APIError`. `state="canceled"` is context canceled or deadline exceeded. `state="error"` is any other Wait error. The task UUID is not a label. Duration buckets are 0.5, 1, 2, 5, 10, 30, 60, 120, 300, 600 seconds.

### 6.6 Idempotent accepts

```text
capx_infra_idempotent_accepts_total{operation="vm_create",reason="existing_vm",resource="nutanixmachine"} 1
capx_infra_idempotent_accepts_total{operation="category_delete",reason="already_absent",resource="nutanixmachine"} 1
```

`existing_vm` is FindVM returning the VM that is already there. `already_absent` is a category delete that finds nothing to delete.

### 6.7 Operation inventory

Use this table to decide which series a failure must move. "Follows the API error" means terminal when the error is not found, a local terminal error, or any other Prism API error that is not 429 or 5xx. 429 and 5xx stay retryable.

| `operation` | What it is | Typical outcome | How QA reaches it |
| --- | --- | --- | --- |
| `pc_version` | Prism Central version lookup | retryable | Point `NutanixCluster.spec.prismCentral.address` at an address that does not answer, after credentials were valid once, or block 9440. |
| `project` | Resolve the project | follows the API error | Set a project name that does not exist. On PC older than 7.6 with no project, this step succeeds and does no lookup. |
| `project_policy` | Project policy check | follows the API error | Same project path. Unrestricted policy on PC < 7.6 succeeds. |
| `resource_group` | Project resource group | follows the API error | Only when PC is 7.6 or newer and a project is set. Absent on older PC. Do not fail the run if this series is missing on PC < 7.6. |
| `vm_lookup` | Find VM before create | retryable | Same network break as `pc_version`, after version lookup succeeded. |
| `request_id` | Store the create request id | retryable | A Kubernetes patch failure while minting the id. Hard to force. Cover with the unit tests if you cannot break the apiserver. |
| `machine_config` | Spec validation inside the controller | terminal | A spec the API accepted and the controller then rejects. Missing image name is usually caught earlier as `image`. |
| `subnet_pe` | Resolve Prism Element and subnet | terminal | Sections 8.1, 8.2, 8.3. |
| `nic` | Build the NIC list | terminal | A subnet that resolved and then fails while building NICs. The missing-subnet cases stop at `subnet_pe` and do not also increment `nic`. |
| `category` | Create or resolve categories | follows the API error | A successful create increments success three times (default categories). |
| `category_delete` | Delete categories on machine delete | retryable, including the swallowed NCN-101935 path | Delete a machine that owned categories. `already_absent` increments when the category is already gone. The delete still returns success. |
| `project_assign` | Put the VM in the project | follows the API error | PC 7.6+ with a project. Skipped as a failure on older PC. |
| `device_bundle` | Implicit GPU device bundle | follows the API error | A machine spec that requests a device bundle the PE does not have. |
| `gpu` | GPU list | follows the API error | `spec.gpus` naming a profile that does not exist. A machine with no GPU request increments success. |
| `disk` | Disk list | terminal for a local spec error, otherwise follows the API error | A missing image is recorded as `image`. It must not also record `disk` for the same machine. |
| `image` | Image lookup | terminal when the image does not exist or is being deleted | Section 8.4. |
| `guest_customization` | Cloud-init | terminal | Remove bootstrap data after the rest of the spec is valid, or corrupt the bootstrap secret so cloud-init cannot be built. |
| `boot_type` | Boot type | terminal | A boot type the controller rejects after admission. `legacy` and `uefi` are the accepted values. |
| `vm_create` | CreateAsync, the create task, or a task that did not return one VM | follows the API error | Section 8.5 and the success path. |
| `vm_profile` | Create from a VM profile | follows the API error | Set `spec.vmProfile` to a profile name that does not exist. |
| `profile_nic` | NIC mapping for a profile | terminal | A profile that exists but whose NIC map does not match the subnet list. |
| `machine_patch` | Patch the NutanixMachine after the VM UUID is known | retryable | Apiserver conflict. Hard to force. Unit tests cover the helper. |
| `custom_attributes` | Provider-id custom attribute | follows the API error | Succeeds on a normal create. A second reconcile that finds the attribute already set still counts success for this step. |
| `power_on` | PowerOnVM, wait, and fetch | follows the API error | Succeeds once on a normal create. |
| `volume_group_detach` | Detach volume groups during delete | retryable | Delete a machine whose VM has a volume group attached. A machine with no volume group does not emit this series. |
| `reconcile` | Non-machine controllers | retryable on error, success when `Reconcile` returns nil | Section 10. |

Admission rejects are not these series. The NutanixMachineTemplate webhook only defaults. CEL or the kubeadm API rejects a bad template before the machine controller runs, and `capx_infra_operation_errors_total` stays unchanged for that object. Section 9.

## 7. Success path

Create one control-plane machine on a real Prism Element, subnet, and image. Wait until `status.ready` is true and `status.vmUUID` is set. `providerID` in the template starts as `nutanix://${CLUSTER}-m1` and is replaced with `nutanix://<vm uuid>` after create. Both states are normal. The placeholder is not a failure.

Expect, compared with the snapshot taken before apply:

- `capx_infra_machines_ready` increased by 1.
- `capx_infra_prism_task_results_total{operation="vm_create",state="succeeded"}` increased by 1.
- `capx_infra_prism_task_results_total{operation="power_on",state="succeeded"}` increased by 1.
- `capx_infra_vm_create_duration_seconds_count{result="success"}` increased by 1.
- `capx_infra_operations_total{operation="vm_create",result="success"}` increased by 1, not by the number of reconciles.
- `capx_infra_operations_total{operation="subnet_pe",result="success"}` increased by 1.
- No `capx_infra_operation_errors_total` sample for this machine's create.
- No `capx_infra_machines_failed` sample.
- No `capx_infra_machines_create_stuck` sample. Create finished in under 10 minutes.
- The forbidden-label grep in section 4 passes.
- `status.failureReason` is empty.

Then delete the Cluster and wait until the NutanixMachine is gone. `capx_infra_machines_ready` returns to the value from before this scenario. Confirm the VM UUID returns 404 from Prism.

Leave this cluster up if you are about to run the restart test in section 8.10. Otherwise delete it before the failure scenarios so gauges do not mix.

## 8. Failure and corner cases

Run these against the same CAPX process so you can see counters move. Snapshot before each one. Delete the Cluster at the end of each one and confirm the failed gauge for that operation returned to its previous value.

Where a sample says `+1`, that is the delta for this scenario, not the absolute value.

### 8.1 Prism Element name does not exist

Set:

```yaml
cluster:
  name: cluster-does-not-exist-qa
  type: name
subnet:
- name: vlan173
  type: name
```

Expect:

- `status.failureReason=CreateError`
- `status.failureMessage` contains `failed to retrieve Prism Element cluster by name cluster-does-not-exist-qa`
- The machine does not become Ready. No VM is created. `status.vmUUID` stays empty.
- `capx_infra_operation_errors_total{operation="subnet_pe",outcome="terminal",class="client",http_status="none"}` +1
- `capx_infra_operations_total{operation="subnet_pe",result="error"}` +1
- `capx_infra_machines_failed{operation="subnet_pe"}` +1
- `capx_infra_vm_create_duration_seconds_count{result="error"}` +1
- No `vm_create` success, no Prism task `succeeded` for this machine.
- A second reconcile does not add another terminal sample. The log says the machine has failed and will not reconcile.
- Stuck gauge does not increase. Terminal failure is not "still creating".

### 8.2 Subnet name does not exist

Set a real Prism Element and:

```yaml
subnet:
- name: subnet-does-not-exist-qa
  type: name
```

Expect the same series as 8.1. `failureMessage` contains `failed to retrieve subnet by name subnet-does-not-exist-qa`. Still one terminal sample, not one for the cluster lookup and another for the subnet. Both lookups are the `subnet_pe` step, and the first failure wins.

### 8.3 Subnet UUID does not exist

```yaml
subnet:
- type: uuid
  uuid: "00000000-0000-0000-0000-000000000099"
```

Expect:

- `failureReason=CreateError`
- `failureMessage` contains `not found` and the UUID. The message may include the Prism JSON body. That body must not appear in any metric label.
- `capx_infra_operation_errors_total{operation="subnet_pe",outcome="terminal",class="not_found",http_status="none"}` +1
- `capx_infra_machines_failed{operation="subnet_pe"}` +1
- Class is `not_found`, not `client`. This is the difference from 8.2.

### 8.4 Image does not exist

Real Prism Element, real subnet, and:

```yaml
image:
  name: image-does-not-exist-qa
  type: name
```

Expect:

- `failureReason=CreateError`
- `failureMessage` says the image was not found.
- `capx_infra_operation_errors_total{operation="image",outcome="terminal",class="client",http_status="none"}` +1
- `capx_infra_machines_failed{operation="image"}` +1
- No `operation="disk"` error series for this machine. The disk step wraps the image error. Only the image failure is counted.
- `subnet_pe` success +1. Lookup got that far.
- Ready gauge does not include this machine.

### 8.5 DHCP pool has no free address

An empty `poolList` on a subnet is not this case. On pc-dev, `vlan170-dhcp` has no pool in the API and the VM still became Ready and received an address. Do not use that subnet as the exhaustion test.

Create a VLAN subnet on the Prism Element with a pool of one address, in a range that is not a production VLAN. This example uses TEST-NET and VLAN id 2500. Pick a VLAN id your lab does not already use.

```json
{
  "name": "capx-qa-exhausted",
  "subnetType": "VLAN",
  "networkId": 2500,
  "clusterReference": "<prism-element-uuid>",
  "ipConfig": [{
    "ipv4": {
      "ipSubnet": {"ip": {"value": "192.0.2.0"}, "prefixLength": 24},
      "defaultGatewayIp": {"value": "192.0.2.1"},
      "dhcpServerAddress": {"value": "192.0.2.2"},
      "poolList": [{
        "startIp": {"value": "192.0.2.10"},
        "endIp": {"value": "192.0.2.10"}
      }]
    }
  }]
}
```

POST it to `/api/networking/v4.0/config/subnets` with header `NTNX-Request-Id: <uuid>`. Wait until the task succeeds. Put that subnet UUID on the machine template.

First create one CAPX machine. It should become Ready with address `192.0.2.10`. That is the success path using the only address. `vm_create` `state="succeeded"` +1.

Then hold that address with a VM that CAPX does not own, delete the CAPX cluster so the address is free only if you delete that holder too, and recreate the CAPX machine while the holder still has `192.0.2.10`. The practical sequence:

1. Let the first CAPX machine take `192.0.2.10`. Record its VM UUID.
2. Delete the CAPX Cluster and wait until that VM is gone.
3. Create a non-CAPX VM on the same subnet UUID so Prism assigns `192.0.2.10` again. Power state OFF still holds the address in `nic.networkInfo.ipv4Config.ipAddress`.
4. Apply the CAPX cluster again.

Expect on the second CAPX machine:

- Prism create task fails. On current pc-dev the parent task is `VMM-10000` / `Failed to perform the operation due to an internal error` with no child task and without the sentence `DHCP pool exhausted`.
- The machine stays not Ready and `failureReason` stays empty, because that Wait error is not a Prism `APIError`.
- Each reconcile adds `capx_infra_operation_errors_total{operation="vm_create",outcome="retryable",class="transport",http_status="none"}`.
- Each reconcile adds `capx_infra_prism_task_results_total{operation="vm_create",state="error"}`.
- `capx_infra_machines_failed` does not increase.
- The same Prism task id is retried because the create request id is already stored. That is why the error repeats instead of starting a new task.
- After 5 of those samples inside 15 minutes, `CAPXInfraOperationRetrying` is true for `operation=vm_create`, `class=transport`. Section 12.2.
- If this loop runs for more than 10 minutes, `capx_infra_machines_create_stuck` becomes 1 and `CAPXInfraVMCreateStuck` fires. Section 12.5. You can shorten the wait with the annotation in section 8.7.

If your Prism Central returns a child task whose message is `No DHCP pool is defined or the DHCP pool is exhausted` and that error is a Prism `APIError`, expect `outcome=terminal` or `outcome=retryable` based on the HTTP class, `state="failed"`, and `failureMessage` containing that sentence. The sentence must still not be a label. Record which shape your PC returned. Both shapes are a pass if the series match the error CAPX actually got.

Delete the CAPX cluster, the holder VM, and the temporary subnet before you finish.

### 8.6 One terminal failure is one sample

On 8.4, scrape twice, 30 seconds apart, after `failureReason` is set.

Expect the `image` / `terminal` counter to stay at the same value. The log line `nutanix machine has failed. Will not reconcile` may appear. That pass must not increment `image` again and must not increment `disk`.

### 8.7 Create stuck, including the fast check

Stuck is not a single slow Prism call. It is wall clock since `capx.nutanix.com/vm-create-started-at` while `status.ready` is false and both `failureReason` and `failureMessage` are empty.

The annotation is written the first time create starts. A machine that fails in 8.1 through 8.4 never stays stuck, because terminal failure clears the gauge. Use the retry loop from 8.5, or any other retryable create that does not set `failureReason`.

Fast check, after the annotation exists and the machine is still not failed:

```bash
OLD=$(date -u -v-11M +%Y-%m-%dT%H:%M:%SZ)   # GNU date: date -u -d '11 minutes ago' +%Y-%m-%dT%H:%M:%SZ
kubectl -n "$NS" annotate nutanixmachine "$MACHINE" \
  capx.nutanix.com/vm-create-started-at="$OLD" --overwrite
```

The next reconcile sets `capx_infra_machines_create_stuck` to 1. The alert waits one more minute (section 12.5).

Also run one machine for a real 10 minutes without editing the annotation, so the stamp CAPX wrote itself crosses the threshold. The gauge must go from absent or 0 to 1 without a manual edit.

Clear stuck by either of these, and confirm the gauge drops:

- Fix the infrastructure so the machine becomes Ready.
- Cause a terminal failure (`failureReason` or `failureMessage` set).
- Delete the machine.

### 8.8 Ready gauge follows the machines

With one Ready machine, the gauge is 1. Scale the worker MachineDeployment from 0 to 1 only after the control plane is initialized, wait until the worker NutanixMachine is Ready, and expect the gauge to become 2.

Scale the worker deployment to 0 and wait until that NutanixMachine is gone. The gauge returns to 1. Delete the cluster. The gauge returns to 0.

### 8.9 Idempotent existing VM

After the success-path machine is Ready, watch one more reconcile (delete the pod is enough; Ready machines also requeue every 10 minutes).

Expect `capx_infra_idempotent_accepts_total{operation="vm_create",reason="existing_vm"}` to increase. Expect `capx_infra_operations_total{operation="vm_create",result="success"}` and `capx_infra_vm_create_duration_seconds_count{result="success"}` to stay at the same value. A second Ready reconcile must not look like a second create.

### 8.10 Controller restart

With at least one Ready machine and, if you still have it, one failed machine:

1. Scrape. Note ready and failed values.
2. `kubectl -n capx-system delete pod -l control-plane=controller-manager`
3. Wait until the new pod is Ready. Scrape immediately.

Expect ready and failed and stuck to be absent or 0. The counters also start at 0. That is process memory, not a lost machine.

4. Annotate the Ready machine with `capx.nutanix.com/metrics-touch="$(date -u +%s)"` so it reconciles now. Within one reconcile, `capx_infra_machines_ready` includes it again.
5. Do not annotate, and wait 10 minutes instead, on a second run. The Ready machine reconciles by itself and the gauge returns without a spec change.
6. The failed gauge stays 0 until a new failure is recorded. A machine that is already failed is not counted again just because the controller restarted. That is expected. Confirm the NutanixMachine still has `failureReason` set so the object, not the gauge, remains the source of truth across restart.

### 8.11 Delete clears the failed gauge

From 8.4, `capx_infra_machines_failed{operation="image"}` is 1. Delete that Cluster. When the NutanixMachine is gone, that gauge is 0. Repeat for `subnet_pe` after 8.1. Gauges are per operation. Deleting an image failure must not clear a different operation's series if another machine is still failed for that other operation.

### 8.12 PC older than 7.6

On the pc-dev lab the controller logs `PC version < 7.6, no project specified - skipping project validation`. Expect `project` and `project_policy` success, and no `resource_group` series. Do not file a failure for the missing `resource_group` series on that PC.

If you have a 7.6 or newer PC, repeat the success path with a project that exists and with a project name that does not exist. The missing project must be a terminal `project` error with `failureReason=CreateError`, and `resource_group` must not be counted as a second failure for that same machine.

### 8.13 Wrong credentials

Use a dedicated Prism user that you can lock, or a username that does not exist. Do not send the real account's password in a retry loop.

Set the cluster secret password to `wrong-password-qa` and the username to `capx-qa-no-such-user`.

Expect the NutanixCluster or the machine reconcile to fail before a VM exists. The series is `class="unauthenticated"` when Prism returns 401. `http_status` is `401` when that code is in the client error text, otherwise `none`. Outcome is terminal when the machine controller treats it as terminal, and retryable when the cluster controller's `reconcile` returns the error. Record which object logged the error. `capx_infra_operations_total{result="error"}` increases with the error counter. No VM UUID is created.

Delete this cluster as soon as the series is visible so the lab account is not retried.

### 8.14 Rate limit and HTTP 500

These need a Prism client error with status 429 or 5xx. If the lab cannot produce one, the unit tests in `pkg/metrics` and `controllers` are the coverage, and this scenario is skipped with that note.

When you can produce a 429:

- `class="rate_limit"`, `http_status="429"`, `outcome="retryable"`
- the machine is not given `failureReason` on that error alone
- 5 of them in 15 minutes fire `CAPXInfraOperationRetrying`

When you can produce a 500:

- `class="internal"`, `http_status="500"`, `outcome="retryable"`

A 408, 412, or 428 is `class="client"` with that `http_status`, and it is terminal.

### 8.15 GPU profile that does not exist

On a machine that otherwise matches the success path, set `spec.gpus` to a profile name that is not on the Prism Element, for example `gpu-does-not-exist-qa`.

Expect a `gpu` error. If the controller marks the machine failed, outcome is `terminal` and `capx_infra_machines_failed{operation="gpu"}` increases by 1. The profile name is not a label.

### 8.16 VM profile that does not exist

Set `spec.vmProfile` to a name that does not exist, for example `profile-does-not-exist-qa`, and remove the image/disk path if the template requires that for profiles.

Expect `operation="vm_profile"` to follow the API error class. A not-found profile is `class="not_found"` or `class="client"` depending on whether Prism returns not-found or a local terminal error. One terminal sample, `failureReason=CreateError`.

### 8.17 Category delete and volume group detach

Delete the success-path cluster while scraping.

Expect the machines to disappear and the ready gauge to drop. If CAPX deletes categories, `category_delete` success or `already_absent` increases. A retryable `category_delete` error can increment without failing the delete (the NCN-101935 path returns success to the caller). The machine must still be deleted.

Volume group detach is absent unless a volume group was attached. If you have one, attach it, delete the machine, and expect `volume_group_detach` success, or a retryable error if Prism rejects the detach. The detach error must not leave the VM behind after the retry succeeds.

### 8.18 Two failures at once

Apply two clusters in the same namespace: one with a bad Prism Element name, one with a bad image name.

Expect `capx_infra_machines_failed{operation="subnet_pe"}` +1 and `capx_infra_machines_failed{operation="image"}` +1. The counters are separate. Deleting only the image cluster drops only the image gauge.

### 8.19 Success count is not the reconcile count

During 8.5's retry loop, `subnet_pe`, `image`, and `disk` success increase on every reconcile that gets that far, because those steps succeed and then `vm_create` fails. That is an attempt count. It is not a bug. `vm_create` `result="error"` increases by the same number of reconciles. `vm_create` `result="success"` does not.

## 9. Cases that must not emit CAPX error metrics

| Action | Why nothing is emitted | What you check |
| --- | --- | --- |
| `NutanixMachineTemplate` with `subnet: []` or a name that fails CEL | The apiserver rejects the object. The machine controller never runs. | `kubectl apply` fails. The `capx_infra_` scrape is unchanged. |
| KubeadmControlPlane taints while `MachineTaintPropagation` is off | The kubeadm API rejects the control plane. | No NutanixMachine. No `capx_infra_` delta. |
| A Ready machine sitting idle for one reconcile | Create already finished. | No new `vm_create` success and no new duration sample. `existing_vm` may increase by 1. |

## 10. Non-machine controllers

These do not set NutanixMachine `failureReason`. They use `operation="reconcile"`.

| `resource` | When it moves |
| --- | --- |
| `nutanixcluster` | Every successful cluster reconcile, and a retryable error when `Reconcile` returns an error. |
| `metroscaledownbalancer` | Requeues even when no metro cluster exists. Success samples on an idle lab are expected. |
| `nutanixfailuredomain` | A failure-domain object that fails to reconcile. |
| `nutanixmetro`, `nutanixmetrosite`, `nutanixvirtualhadomain` | Only if you create those objects. Skip with a note if the lab has no metro. |

Force a `nutanixcluster` retryable error by setting `spec.prismCentral.address` to `192.0.2.1` and `port` to `9440` on a cluster that has no machines yet, or by using the bad credentials in 8.13. Expect `capx_infra_operation_errors_total{resource="nutanixcluster",operation="reconcile",outcome="retryable"}` to increase. Class follows the client error (`transport` if the TCP connection fails, `unauthenticated` on 401).

`controller_runtime_reconcile_errors_total` also increases. That series is not a CAPX-authored metric. Do not require it to use the CAPX label set.

## 11. Queries to run after the scenarios

```promql
sum by (operation, result) (capx_infra_operations_total)
sum by (operation, outcome, class, http_status) (capx_infra_operation_errors_total)
sum by (operation) (capx_infra_machines_failed)
sum (capx_infra_machines_ready)
sum (capx_infra_machines_create_stuck)
sum by (operation, state) (capx_infra_prism_task_results_total)
sum by (operation, reason) (capx_infra_idempotent_accepts_total)
```

Success rate for one operation over the test window:

```promql
sum by (operation) (increase(capx_infra_operations_total{result="success"}[15m]))
/
sum by (operation) (increase(capx_infra_operations_total[15m]))
```

`vm_create` success rate during the pool retry in 8.5 is below 1 because the errors are real attempts. After a single healthy create and no retries, the rate is 1.

## 12. Alerts

The PrometheusRule is `config/prometheus/alerts.yaml`. It is not installed on a management cluster that has no Prometheus Operator. On that cluster, prove the expressions with `promtool` (section 12.6) and prove the metrics with curl. On NKP, also prove the rule is loaded (section 13).

All five alerts use `severity: warning`.

### 12.1 `CAPXInfraOperationTerminal`

Expression:

```promql
sum by (operation, class, http_status) (
  increase(capx_infra_operation_errors_total{outcome="terminal"}[15m])
) > 0
```

There is no `for`. The alert is firing on the next evaluation after a terminal sample.

Trigger: any one of sections 8.1, 8.2, 8.3, or 8.4.

Sample labels after 8.1:

```text
alertname=CAPXInfraOperationTerminal
operation=subnet_pe
class=client
http_status=none
severity=warning
```

Sample labels after 8.3:

```text
operation=subnet_pe
class=not_found
http_status=none
```

Sample labels after 8.4:

```text
operation=image
class=client
http_status=none
```

The annotation `description` contains those three label values and tells the reader to open `status.failureMessage`. It must not contain the machine name. That name is not a label, so the alert cannot include it. Finding the machine is the kubectl command in section 4.

The alert clears 15 minutes after the last terminal sample, because `increase` is a window. Deleting the machine does not clear it immediately. That is expected. Record the fire time and confirm it is gone after the window plus one evaluation.

A single healthy create must not fire this alert.

### 12.2 `CAPXInfraOperationRetrying`

Expression:

```promql
sum by (operation, class) (
  increase(capx_infra_operation_errors_total{outcome="retryable"}[15m])
) >= 5
```

There is no `for`. One or two retryable errors must not fire it. Five or more for the same `operation` and `class` inside 15 minutes must fire it.

Trigger: the pool loop in section 8.5, or point `prismCentral.address` at `192.0.2.1` so `pc_version` or `reconcile` returns `class=transport` on every reconcile. Leave it until the counter for that operation and class has increased by at least 5. Then scrape. The PromQL above, evaluated against that scrape's rate, is the same condition Prometheus uses. On NKP, wait for the rule evaluation and read the alert.

Sample labels from the pool loop:

```text
alertname=CAPXInfraOperationRetrying
operation=vm_create
class=transport
severity=warning
```

`class` is part of the grouping. Five `transport` errors and one `rate_limit` error do not add together. The `rate_limit` series stays under the threshold.

Clear it by deleting the machine or restoring Prism so the reconciles stop. The alert stays for the rest of the 15 minute window.

### 12.3 `CAPXInfraPrismTaskSlow`

Expression:

```promql
histogram_quantile(0.95,
  sum by (le, operation) (rate(capx_infra_prism_task_duration_seconds_bucket[15m]))
) > 120
and
sum by (operation) (increase(capx_infra_prism_task_duration_seconds_count[15m])) >= 10
```

`for: 10m`. Both parts must stay true for 10 minutes.

A normal VM create waits a few seconds. It must not fire this alert. You need at least 10 Prism Waits in 15 minutes whose p95 is above 120 seconds, held for 10 minutes. That is 10 slow tasks, not one task of 120 seconds.

Do not block a production Prism Central to manufacture this. Prove the rule with the `promtool` test in section 12.6. On a live cluster, record the p95 you observed and confirm it is under 120 or that the count is under 10, so the alert stays inactive. Example from a healthy create: one `vm_create` Wait under 30 seconds, count 1. Inactive is the pass.

### 12.4 `CAPXInfraVMCreateSlow`

Expression:

```promql
histogram_quantile(0.95,
  sum by (le, result) (rate(capx_infra_vm_create_duration_seconds_bucket{result="success"}[15m]))
) > 300
and on(result)
sum by (result) (increase(capx_infra_vm_create_duration_seconds_count{result="success"}[15m])) >= 10
```

`for: 10m`. Only `result="success"`. Error durations do not fire it. A single 10 minute create does not fire it, because the count is under 10.

A healthy lab create (under 60 seconds, one observation) must leave this alert inactive. Prove the firing rule with section 12.6. If the lab can run 10 creates that each take more than 300 seconds inside 15 minutes and that rate holds for 10 minutes, the live alert must fire with `severity=warning` and no machine name in the labels. That live run is optional.

### 12.5 `CAPXInfraVMCreateStuck`

Expression:

```promql
sum(capx_infra_machines_create_stuck) > 0
```

`for: 1m`.

Trigger: section 8.7. After the gauge is 1, wait one minute. On NKP the alert fires. With `promtool`, the test in section 12.6 is enough on kind.

Sample:

```text
alertname=CAPXInfraVMCreateStuck
severity=warning
```

There is no `operation` label. The gauge has only `resource`.

Must not fire when:

- the machine is Ready
- the machine has `failureReason` or `failureMessage` (sections 8.1 to 8.4)
- the annotation is younger than 10 minutes
- the gauge dropped back to 0

After you delete the stuck machine or it becomes Ready, the gauge is 0. The alert clears after `for` expires and one evaluation with the gauge at 0. It does not use a 15 minute increase window.

### 12.6 Prove the rules with promtool

`promtool check rules` and `promtool test rules` read a rules file whose top key is `groups`. The YAML in git is a `PrometheusRule`. Strip the Kubernetes wrapper:

```bash
mkdir -p "$HOME/capx-prom-qa"
python3 - <<'PY'
from pathlib import Path
import os
text = Path("config/prometheus/alerts.yaml").read_text().split("spec:", 1)[1]
# spec: is followed by "groups:"; keep from groups.
out = Path.home() / "capx-prom-qa" / "capx-alerts.yaml"
out.write_text("groups:" + text.split("groups:", 1)[1])
print("wrote", out)
PY
```

Check syntax. Five rules must be reported success. Mount a file under your home directory. A `/tmp` mount is turned into an empty directory by some Docker setups, and promtool then reports that the rules path is a directory.

```bash
docker run --rm --entrypoint promtool \
  -v "$HOME/capx-prom-qa/capx-alerts.yaml:/rules.yaml:ro" \
  prom/prometheus:v2.55.1 check rules /rules.yaml
```

Save the following as `$HOME/capx-prom-qa/capx-alerts-test.yaml` and run `promtool test rules`. The `rule_files` path is inside the container. Mount the directory that holds both files.

```yaml
rule_files:
  - capx-alerts.yaml
evaluation_interval: 1m
tests:
  - name: terminal subnet failure fires
    interval: 1m
    input_series:
      - series: 'capx_infra_operation_errors_total{resource="nutanixmachine",operation="subnet_pe",outcome="terminal",class="client",http_status="none"}'
        values: '0+1x30'
    alert_rule_test:
      - eval_time: 15m
        alertname: CAPXInfraOperationTerminal
        exp_alerts:
          - exp_labels:
              severity: warning
              operation: subnet_pe
              class: client
              http_status: none
            exp_annotations:
              summary: CAPX failed an infrastructure operation
              description: 'operation=subnet_pe class=client http_status=none had terminal errors in the last 15m. The NutanixMachine is marked failed. Inspect status.failureMessage on the machine (the Prism sentence is not a Prometheus label).'

  - name: four retryable errors do not fire
    interval: 1m
    input_series:
      - series: 'capx_infra_operation_errors_total{resource="nutanixmachine",operation="vm_create",outcome="retryable",class="transport",http_status="none"}'
        values: '0 1 2 3 4'
    alert_rule_test:
      - eval_time: 4m
        alertname: CAPXInfraOperationRetrying
        exp_alerts: []

  - name: five retryable errors fire
    interval: 1m
    input_series:
      - series: 'capx_infra_operation_errors_total{resource="nutanixmachine",operation="vm_create",outcome="retryable",class="transport",http_status="none"}'
        values: '0+1x30'
    alert_rule_test:
      - eval_time: 15m
        alertname: CAPXInfraOperationRetrying
        exp_alerts:
          - exp_labels:
              severity: warning
              operation: vm_create
              class: transport
            exp_annotations:
              summary: CAPX is still retrying an infrastructure operation
              description: 'operation=vm_create class=transport had at least 5 retryable errors in 15m. The NutanixMachine is not marked failed yet.'

  - name: stuck gauge fires after 1m and is silent at zero
    interval: 1m
    input_series:
      - series: 'capx_infra_machines_create_stuck{resource="nutanixmachine"}'
        values: '0 1 1 1 0 0'
    alert_rule_test:
      - eval_time: 1m
        alertname: CAPXInfraVMCreateStuck
        exp_alerts: []
      - eval_time: 2m
        alertname: CAPXInfraVMCreateStuck
        exp_alerts:
          - exp_labels:
              severity: warning
            exp_annotations:
              summary: NutanixMachine VM create stuck for over 10 minutes
              description: 'One or more NutanixMachines have not become Ready for more than 10 minutes since CAPX started VM creation. This often indicates a Prism or infrastructure issue. Check NutanixMachine status.failureMessage / conditions and CAPX controller logs.'
      - eval_time: 5m
        alertname: CAPXInfraVMCreateStuck
        exp_alerts: []
```

```bash
docker run --rm --entrypoint promtool \
  -v "$HOME/capx-prom-qa:/work:ro" \
  -w /work \
  prom/prometheus:v2.55.1 test rules capx-alerts-test.yaml
```

`SUCCESS` is the pass. The slow-create and slow-Prism rules are not in this file because a histogram fixture is easy to get wrong and a healthy lab must show them inactive. Their pass on a live cluster is "inactive", recorded with the query output from section 12.3 and 12.4.

## 13. NKP scrape and rule selection

On an NKP management cluster, Prometheus Operator is already installed. Apply the two objects. `kustomize` with `config/default` rewrites the namespace to `capx-system` and the names to the `capx-` prefix. If you apply the raw files, set `namespace: capx-system` and prefix the names yourself, and set the ServiceMonitor selector to the Service's labels (`control-plane: controller-manager` plus `cluster.x-k8s.io/provider: infrastructure-nutanix`).

Required labels, already in the YAML:

| Object | Label | Value |
| --- | --- | --- |
| ServiceMonitor | `release` | `kube-prometheus-stack` |
| ServiceMonitor | `prometheus.kommander.d2iq.io/select` | `"true"` |
| PrometheusRule | `release` | `kube-prometheus-stack` |

The ServiceMonitor uses HTTPS, `insecureSkipVerify: true`, path `/metrics`, port name `https`, and the Prometheus ServiceAccount token. NKP Prometheus is allowed to GET `/metrics`. If the target is down with HTTP 403, the Prometheus ServiceAccount is missing `capx-metrics-reader` (or an equivalent nonResourceURL `/metrics` get). Bind that ClusterRole to the Prometheus ServiceAccount. Do not open `/metrics` without auth to work around a 403.

Checks:

```bash
kubectl -n kommander get servicemonitor -l release=kube-prometheus-stack | grep capx
kubectl -n kommander get prometheusrule -l release=kube-prometheus-stack | grep capx
```

The namespace of the operator objects follows the NKP Prometheus install. `kommander` is the usual one. Use the namespace where `prometheus-kube-prometheus-prometheus` runs if yours differs.

In the Prometheus UI:

- Status, Targets: `capx-controller-manager-metrics-service` is up, `https`.
- Status, Rules: the five alerts are loaded under group `capx-infra`.
- A terminal failure from section 8 shows `CAPXInfraOperationTerminal` firing, with `operation` and `class` set and no machine name.

Query the same PromQL as section 11 in the NKP Prometheus, not only via curl. The numbers must match the curl scrape of the same process, allowing for the scrape interval (typically 30 seconds).

## 14. Restart and upgrade

Upgrading the CAPX deployment restarts the process. Immediately after the new pod is Ready:

- Counters are 0.
- Ready, failed, and stuck gauges are 0.
- Within 10 minutes, each Ready machine is reconciled and `capx_infra_machines_ready` matches the number of Ready NutanixMachines.
- Existing failed machines stay failed on the object and stay out of the gauge until a new failure is recorded.
- No Ready machine is rolled or recreated by the metrics change. `providerID` and `status.vmUUID` are unchanged across the CAPX pod restart.

## 15. Cleanup

```bash
kubectl -n "$NS" delete cluster "$CLUSTER" --wait=true
kubectl -n capx-system delete pod metrics-curl --ignore-not-found
kubectl delete clusterrolebinding capx-qa-metrics --ignore-not-found
```

Confirm in Prism:

- Every VM created for this run returns 404.
- The temporary subnet `capx-qa-exhausted` is deleted.
- The holder VM from section 8.5 is deleted.
- No secret manifest with the Prism password remains under `/tmp`.

## 16. Pass checklist

Mark each row. A blank row is a fail, not a skip, unless the row says the lab may skip it.

| # | Check | Pass |
| --- | --- | --- |
| 1 | `GET /metrics` with the controller ServiceAccount is 403 | |
| 2 | `GET /metrics` with `capx-metrics-reader` is 200 and the body contains `capx_infra_operations_total` | |
| 3 | Healthy create: ready gauge +1, `vm_create` and `power_on` Prism `succeeded` +1, duration success +1, no error series, no identifier in any label | |
| 4 | Missing Prism Element name: one terminal `subnet_pe` / `client`, failed gauge +1, no VM, second reconcile does not increment again | |
| 5 | Missing subnet name: one terminal `subnet_pe` / `client`, message names the subnet, label does not | |
| 6 | Missing subnet UUID: one terminal `subnet_pe` / `not_found` | |
| 7 | Missing image: one terminal `image` / `client`, no `disk` error for that machine | |
| 8 | Two different failures at once use two `machines_failed` series | |
| 9 | Delete of a failed machine drops only that operation's gauge | |
| 10 | Ready gauge tracks create and delete, including scale to 0 | |
| 11 | Adopting an existing VM increments `existing_vm` and does not increment `vm_create` success or create duration | |
| 12 | `power_on` success does not increase again when the VM is already on | |
| 13 | DHCP pool of one address: first machine Ready with that address; second create retries as `vm_create` / `transport` / `state=error` with no `failureReason`, or terminal if Prism returns an API error. Message is not a label | |
| 14 | Empty pool list on a subnet is recorded as whatever Prism actually did, not assumed to be exhaustion | |
| 15 | Stuck gauge becomes 1 only after 10 minutes not Ready and not failed. Terminal failure does not leave it at 1 | |
| 16 | Stuck gauge clears on Ready, on `failureReason`, and on delete | |
| 17 | Pod restart zeros the gauges; Ready returns within 10 minutes without a spec change; failed does not rebuild from status | |
| 18 | PC < 7.6 emits no `resource_group` series. Skip this only when the lab PC is 7.6+ and section 8.12's 7.6 cases were run instead | |
| 19 | Bad credentials: `unauthenticated` (or the class Prism returned), no VM left behind | |
| 20 | 429 and 500, if the lab can produce them: `rate_limit` / `internal`, retryable. Otherwise skipped with a pointer to unit tests | |
| 21 | CEL or kubeadm admission rejection does not change `capx_infra_` counters | |
| 22 | `CAPXInfraOperationTerminal` fires on one terminal error and names `operation`, `class`, `http_status` | |
| 23 | `CAPXInfraOperationRetrying` does not fire below 5 and does fire at 5 or more | |
| 24 | `CAPXInfraVMCreateStuck` fires after the gauge is 1 for 1 minute, and clears when the gauge is 0 | |
| 25 | `CAPXInfraVMCreateSlow` and `CAPXInfraPrismTaskSlow` stay inactive on a healthy create. `promtool test rules` from section 12.6 is success | |
| 26 | `promtool check rules` reports 5 rules success | |
| 27 | On NKP: target up, rule group `capx-infra` loaded, PromQL matches the curl scrape. Skip only on a kind lab that has no Prometheus Operator, and say so | |
| 28 | Non-machine `reconcile` error uses `resource=nutanixcluster` (or the controller you broke) and does not set NutanixMachine `failureReason` | |
| 29 | Category delete on cluster delete does not leave the VM. Volume group detach ran if a volume group was attached | |
| 30 | GPU or VM profile negative case records that operation once and does not put the profile name in a label. Skip a row the lab cannot configure, and say so | |
| 31 | All test VMs, the temporary subnet, and the metrics-curl pod are gone | |

Unit tests that already cover the gauge math and the single-terminal-sample rule, if you need a reference while a live case is running:

```bash
go test ./pkg/metrics/ ./controllers/ -count=1 -timeout 180s \
  -run 'TestMachines|TestRecord|Test_refresh|Test_recordAndCheckTerminal|TestNutanixMachineReconciler_getOrCreateVM'
```
