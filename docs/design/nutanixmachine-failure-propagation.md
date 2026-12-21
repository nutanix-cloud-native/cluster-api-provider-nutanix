# Design: Preserve NutanixMachine failures past Machine Health Check

**Status:** Proposed  
**PR:** https://github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pull/828  
**Branch:** `issue/nutanixmachine-failure-annotation`

## Problem

Cluster API Machine Health Check (MHC) remediates Machines that do not become
ready before `nodeStartupTimeout`. In the default CAPX cluster template that
timeout is 10 minutes.

When MHC deletes a Machine, garbage collection deletes the owned
`NutanixMachine`. Everything on that object disappears with it:

- `status.failureReason` / `status.failureMessage`
- failure conditions (for example `VMProvisioned` with severity Error)
- Prism create retry annotations (`capx.nutanix.com/vm-create-failure-count`,
  `capx.nutanix.com/vm-creation-task-id`)
- the machine spec that named the failing Prism resources (image, subnet,
  project, categories, disks, GPUs, VM profile, and so on)

The replacement Machine starts empty. Operators and support lose the error that
caused the remediation. That is especially painful when the failure is not a
generic timeout but a concrete Prism problem: missing image, bad subnet,
project assignment failure, GPU not free, sticky VM create task, and similar.

CAPX already retries Prism VM create several times before it sets
`failureReason`. MHC can delete the machine during that retry window, while a
Prism task is still in flight, or after a terminal error was written. In all of
those cases the diagnostic detail must survive the object deletion.

## Goals

1. Keep the last known NutanixMachine failure and resource context after MHC
   deletes the machine.
2. Cover every provisioning resource CAPX can fail on, not only the VM itself.
3. Leave existing `NutanixMachine` and `Machine` status update behavior
   unchanged.
4. Do not block MHC. Do not add a finalizer on `NutanixMachine`.
5. Work for worker machines, control-plane machines, and machines that have
   neither a MachineDeployment nor a control-plane owner.

## Non-goals

- Changing how the NutanixMachine controller sets `failureReason`, conditions,
  or annotations.
- Changing MHC policy, default `nodeStartupTimeout`, or CAPI remediation flow.
- Building a long-term audit log or a query API across clusters.
- Guaranteeing recovery when CAPX never observed the machine before deletion
  (for example process restart with no prior reconcile and no delete event).

## Approach

Add a second controller that only **reads** `NutanixMachine` objects and
**writes** a JSON annotation on a durable parent that MHC does not delete.

Annotation key:

```text
infrastructure.cluster.x-k8s.io/nutanix-failure-records
```

Parent selection (first that exists):

1. **MachineDeployment** — worker machines
2. **KubeadmControlPlane** (`controlplane.cluster.x-k8s.io/v1beta2`) —
   control-plane machines
3. **Cluster** — fallback when neither owner is present, when the labeled
   MachineDeployment or KubeadmControlPlane is already gone, or when the
   KubeadmControlPlane v1beta2 API is not served

A missing KubeadmControlPlane API is treated like NotFound. A management
cluster whose control-plane CRD is v1beta1-only still stores the error on the
Cluster.

If no parent can be resolved, reconcile returns an error so the work is
retried. It does not succeed and drop the failure.

The controller patches that annotation only. It does not write MachineDeployment
spec or status, KubeadmControlPlane spec or status, Cluster spec or status,
Machine objects, or NutanixMachine objects.

```text
NutanixMachine (read only)
        |
        v
  Observe failure?
        |
        +-- no --> maybe mark recovered; done
        |
        +-- yes --> resolve parent --> fit to the size budget --> MergeFrom patch
```

The patch is skipped when the JSON already matches the parent, and when fitting
would have to erase the last record already stored there. A fallback copy on
another parent is removed only after a fresh read shows that the resolved
parent still has that machine UID. That other parent is read again too: its
list copy can lag the watch, and this cleanup often does not run a second time.

## Why an annotation on the parent

The durable parent already outlives MHC remediations. Storing a bounded JSON
history there keeps the failure next to the object operators already inspect
when a MachineDeployment or control plane is unhealthy. No new API type is
introduced. The history is removed when the parent itself is deleted, which
matches cluster teardown.

## Annotation schema

The annotation value is a JSON document:

```json
{
  "records": [
    {
      "spec": {
        "clusterName": "prod",
        "nutanixMachineRef": { "name": "prod-md-0-abc-xyz", "uid": "..." },
        "machineRef": { "name": "...", "uid": "..." },
        "machineSetRef": { "name": "...", "uid": "..." },
        "machineDeploymentRef": { "name": "...", "uid": "..." },
        "controlPlaneRef": { "name": "...", "uid": "...", "kind": "KubeadmControlPlane", "apiVersion": "..." }
      },
      "status": {
        "failureReason": "CreateError",
        "failureMessage": "failed to get system disk image \"...\": ...",
        "failureMessageTruncated": false,
        "failureReasonSource": "NutanixMachineStatus",
        "machineFailureReason": "CreateError",
        "machineFailureMessage": "...",
        "failedResources": ["Image"],
        "involvedResources": ["VM", "Image", "Subnet", "Cluster", "Boot"],
        "conditions": [ ... ],
        "resourceContext": {
          "image": { "type": "name", "name": "..." },
          "cluster": { "type": "name", "name": "..." },
          "subnets": [ ... ],
          "project": { ... },
          "additionalCategories": [ ... ],
          "bootType": "uefi",
          "systemDiskSize": "40Gi",
          "dataDisks": [ ... ],
          "gpus": [ ... ],
          "vmProfile": { ... },
          "vmCreateTaskID": "...",
          "vmCreateFailureCount": 1
        },
        "firstObservedTime": "...",
        "lastObservedTime": "...",
        "observationCount": 1,
        "machineDeleted": true,
        "machineDeletedTime": "...",
        "failurePresentAtDeletion": true,
        "recovered": false
      }
    }
  ]
}
```

Each entry is keyed by **NutanixMachine UID**. A replacement machine with the
same name gets a new entry. The previous entry stays and is marked deleted.

### Fields that matter for diagnosis

| Field | Purpose |
| --- | --- |
| `failureReason` / `failureMessage` | Best known error text |
| `failureReasonSource` | Where the text came from (see below) |
| `machineFailureReason` / `machineFailureMessage` | Raw NutanixMachine status; empty if CAPX had not set it yet |
| `failedResources` | Prism resource kinds the message points at, most specific first |
| `involvedResources` | All Prism resource kinds referenced by the machine spec |
| `resourceContext` | Copy of image, PE cluster, subnets, project, categories, disks, GPUs, VM profile, boot, in-flight task id, failure count |
| `machineDeleted` | True after the NutanixMachine was removed |
| `failurePresentAtDeletion` | True when the error was still active at removal |
| `recovered` | True when a later observation saw the failure clear while the object still existed |

`failureMessage` and `machineFailureMessage` are truncated at 8192 bytes.
Condition messages copied into the record are truncated at 1024 bytes. The
truncation suffix is included in those limits.

## When a record is written

The observer looks at a NutanixMachine snapshot and decides:

**Write or update a failure entry when any of these are present:**

- `status.failureReason` or `status.failureMessage`
- a v1beta1 condition with severity Error or Warning, excluding progress
  reasons (`BootstrapDataNotReady`, `ClusterInfrastructureNotReady`,
  `ControlplaneNotInitialized`, `Deleting`)
- a v1beta2 condition with status False, a message, and a non-progress reason
- `capx.nutanix.com/vm-create-failure-count` greater than zero

A retry that is still in progress is stored too. `NoAvailableGPUs` while CAPX
is retrying, and `VMProvisionedTaskFailed` before `failureReason` is set, become
records. A later success marks that record recovered. The record stays on the
parent until retention drops it.

**On deletion only**, if there is no failure text yet but a Prism create was in
flight (`capx.nutanix.com/vm-creation-task-id` set, machine not Ready), write
reason `RemovedDuringVMCreate`. An in-flight create that is still running does
**not** create an entry, so successful creates do not leave noise.

**On recovery**, if the machine still exists and no failure signal remains, set
`recovered` on every parent that still has that UID, including a Cluster copy
written before the MachineDeployment existed, and keep the previous error text.
A later failure clears `recovered` and updates the text.

Progress conditions alone never create a failure entry.

## Failure reason sources

| Source | Meaning |
| --- | --- |
| `NutanixMachineStatus` | Copied from `status.failureReason` / `status.failureMessage` |
| `Condition` | Status fields were still empty; condition carried the error |
| `Annotation` | Only the create-failure-count annotation was set |
| `RemovedDuringVMCreate` | Machine removed while a Prism create task was still recorded |

## Resource classification

`failedResources` is derived from the error text and condition reasons, ordered
from most specific to generic VM create / power-on. Classification covers:

Image, Subnet, Cluster (Prism Element), Project, ResourceGroup, Category, GPU,
Disk, StorageContainer, GuestCustomization, Boot, Address, VMProfile,
VolumeGroup, FailureDomain, MachineConfig, Prism (credentials / PC client), and
VM.

`involvedResources` always reflects what the spec referenced, so a deleted
machine can still show which image, subnet, and PE cluster were in use even if
classification of the message is incomplete.

## Delete path without a finalizer

controller-runtime Reconcile does not receive the deleted object. The design
uses an in-memory tombstone keyed by namespaced name **and UID**:

1. On the Delete event, store a deep copy of the last `NutanixMachine`. A
   `DeleteStateUnknown` stub (name/namespace only) is still stored so an
   existing record can be marked deleted by scanning parents in the namespace.
2. Reconcile sees NotFound and **peeks** pending tombstones. The tombstone is
   forgotten after the parent patch succeeds. It is also forgotten when no
   durable parent can exist anymore (the Cluster is already gone, or the
   machine has no parent labels), so a deleted namespace does not retry for
   the life of the process. A transient patch error requeues with the
   tombstone still present. A live reconcile still retries while its parent
   is not ready.
3. If a replacement NutanixMachine appears under the same name, live reconcile
   flushes tombstones whose UID does not match the live object, then processes
   the live object. A deleted observation updates that UID only. It does not
   mark other UIDs, so a live replacement record cannot be flagged deleted.
   A name-only `DeleteStateUnknown` stub marks other UIDs of that name on every
   durable parent in the namespace, including a Cluster record written before
   the MachineDeployment existed.
4. Every live reconcile compares every MachineDeployment, KubeadmControlPlane,
   and Cluster in the namespace with the NutanixMachines that still exist and
   marks UIDs that are gone. The scan is not limited to the parent resolved for
   the machine being reconciled, so a Cluster copy written before the
   MachineDeployment existed is marked after a restart, when the in-memory
   tombstone is gone. The list response already carries the annotation, so the
   controller GETs a parent only when that annotation shows a UID that would
   change. A later live observation of a UID clears `machineDeleted` if the
   machine is still running.
5. After a successful upsert, the same UID is removed from the other durable
   parents only when a fresh read of the resolved parent still contains it.
   Each other parent is read fresh as well, because the list can lag a copy
   written moments earlier and this removal may not run again.
   Upsert reports success even when the size budget drops the new record. In
   that case the Cluster fallback copy is the only remaining copy and is left
   in place. When the resolved parent does keep the UID, the fallback copy does
   not linger after the MachineDeployment or KubeadmControlPlane appears.

No finalizer is added. MHC can delete the Machine even if this controller is
down. If a reconcile already wrote the annotation during the failure window, the
error is still present after deletion.

Process restart: tombstones are not durable. If CAPX restarts after a Delete
event and before a successful parent patch, and the live object never wrote a
record, `RemovedDuringVMCreate` for that UID cannot be reconstructed. That is
accepted in exchange for not blocking remediation. Failures that were copied
while the machine still existed remain on the parent.

## Retention

- At most **10** deleted records are kept. Oldest deleted records go first.
- The serialized annotation is also capped at 192 KiB. That cap shrinks by the
  bytes already used by the parent's other annotations, so the annotations map
  stays under Kubernetes' 256 KiB limit.
- If the document is still over that byte budget after deleted records are
  dropped, oldest records are dropped even when the machine is still live.
  Each drop is logged. The last record already stored on the parent is not
  dropped. Replacing it with an empty document would erase a failure that fit
  when it was written.
- A copy on another parent is removed only after the resolved parent's document
  contains that machine UID. A record that was dropped to fit the budget does
  not take the fallback copy with it.
- The sweep reads the annotation already returned by the list. It GETs a parent
  only when a UID would be marked deleted.
- Corrupt or unreadable annotation JSON is logged and then replaced by a valid
  document on the next successful write.
- Identical content is not patched again (avoids annotation thrash).

## RBAC

The controller needs:

- `get;list;watch` on `nutanixmachines`
- `get;list;watch;patch` on `machinedeployments`
- `get;list;watch;patch` on `kubeadmcontrolplanes`
- `get;list;watch;patch` on `clusters` (already present for other CAPX
  controllers)
- `get;list;watch` on `machines` and `machinesets` to resolve the owner chain

It does not need write permission on NutanixMachine or Machine.

## Compatibility and safety

- **No change** to NutanixMachine reconcile, `SetFailureStatus`, conditions, or
  existing annotations used by the machine controller.
- **No change** to Machine status.
- **No finalizer** on NutanixMachine.
- Parent objects are patched with `client.MergeFromWithOptions` and an
  optimistic `resourceVersion` check, so two machines writing the same parent
  retry instead of replacing each other's records.
- Annotation size is bounded by truncating messages and by dropping records
  down to 192 KiB, less the parent's other annotations. A pool of machines that
  fail together cannot make the parent annotation unwritable. The last record
  already stored is kept when dropping it is what would make the document fit,
  so a later tighter budget does not erase a failure that was already saved.
- Cluster API copies MachineDeployment annotations onto each MachineSet.
  `MachineSetAnnotationsFromMachineDeployment` skips a fixed list of keys, and
  this annotation is not in that list, so each MachineSet receives a copy.
  The controller does not read the MachineSet copy. The document is capped at
  192 KiB, so the copy stays bounded. The MachineDeployment remains the worker
  record because that is the object operators read after the Machine is gone.

## Operational use

Worker failure history:

```shell
kubectl get machinedeployment -n <namespace> <name> \
  -o jsonpath='{.metadata.annotations.infrastructure\.cluster\.x-k8s\.io/nutanix-failure-records}' | jq .
```

Control-plane failure history: the same annotation on the KubeadmControlPlane.  
Fallback: the same annotation on the Cluster.

Typical MHC scenario:

1. NutanixMachine fails (for example missing image) and CAPX sets CreateError.
2. The annotation controller copies the error onto the MachineDeployment while
   the machine still exists.
3. MHC deletes the Machine; the NutanixMachine is garbage-collected.
4. The MachineDeployment annotation still has the image error, resource context,
   `machineDeleted: true`, and `failurePresentAtDeletion: true`.

## Testing

- Unit tests cover message classification for each controller failure phrase,
  condition-only and annotation-only failures, in-flight create removal,
  truncation (including the suffix inside the limit, and condition messages),
  recovery, MHC-style deletion, control-plane and Cluster parents, a missing
  KubeadmControlPlane v1beta2 API falling back to Cluster, missing parent
  retry, Cluster fallback when the labeled MachineDeployment is gone, removal
  of that Cluster copy once the MachineDeployment stores the UID, keeping the
  Cluster copy when the MachineDeployment budget drops the record, keeping a
  stored record that no longer fits, two machines on one deployment, name reuse
  (including a healthy replacement that must not drop the prior UID), tombstone
  retained across a failed parent patch, DeleteStateUnknown stubs, namespace
  isolation, a restart sweep that marks a Cluster copy deleted, corrupt
  annotation replacement, the 10-deleted-record cap, the 192 KiB budget, and
  assertions that NutanixMachine / Machine / parent spec and status are not
  written.
- E2E (`test/e2e/failure_propagation_test.go`, label `failure-propagation`)
  creates a cluster with a nonexistent image, waits for the worker
  NutanixMachine CreateError, asserts the record is on that worker
  MachineDeployment and not on the Cluster, waits for MHC to delete the machine
  (spec shortens `nodeStartupTimeout` to 1m; the default template stays 10m),
  and asserts the MachineDeployment annotation still holds the image error.

```shell
LABEL_FILTERS='failure-propagation' make test-e2e-cilium
```

## Open questions for review

1. Is a cap of 10 deleted records, together with the 192 KiB budget, the right
   default for support and Pulse/ops use? A pool that fails together keeps only
   the records that fit, and the last record already stored is not erased to
   satisfy the budget.
2. The implementation keeps a single parent. Cluster receives a copy only as a
   fallback, and that copy is removed once the resolved parent contains the
   UID. Should Cluster always receive a copy as well?
3. Is JSON in an annotation acceptable for support tooling, or should a later
   iteration expose a typed status / printer without changing the storage model?
4. Are there control-plane providers other than KubeadmControlPlane that CAPX
   deployments must cover in the first release (today non-Kubeadm falls back to
   Cluster)?
