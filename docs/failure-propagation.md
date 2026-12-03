# NutanixMachine failure annotations

Machine Health Check deletes a Machine that does not become ready before
`nodeStartupTimeout` (10 minutes in the default cluster template). The Machine
owns the NutanixMachine, so that object is deleted with it. `status.failureReason`,
`status.failureMessage`, conditions, and the Prism resource names on the spec
are deleted too. The replacement machine starts empty, and the error that caused
the rollout is gone.

This branch copies that information into the annotation
`infrastructure.cluster.x-k8s.io/nutanix-failure-records` on the object that
survives the machine deletion. NutanixMachine status and Machine status are
not written by this controller. Their existing updates are unchanged.

## Where the annotation is written

The controller picks the first parent that exists:

1. MachineDeployment, for worker machines.
2. KubeadmControlPlane, for control plane machines.
3. Cluster, when the machine has neither of those owners.

The annotation is a JSON document. Each entry is one NutanixMachine UID, with
the same fields a `NutanixMachineFailure` status would carry: reason, message,
the resource kinds involved, a copy of the machine spec, and whether the
machine was deleted while the error was still active.

The controller patches only that annotation. MachineDeployment spec and status,
KubeadmControlPlane spec and status, and Cluster spec and status are left
alone. An unchanged document is not patched again.

## Why this is the second option

| | `NutanixMachineFailure` | Annotation on the parent |
| --- | --- | --- |
| Control plane machines | Kept on their own object. | Written on the KubeadmControlPlane. |
| Who writes the object | CAPX owns the record. | CAPX patches an object Cluster API owns. A conflicting update is retried. |
| Multiple machines | One object per NutanixMachine UID. | One annotation holds every machine for that parent, capped at 10 deleted entries. |
| Cluster deletion | The record is owned by the Cluster and is removed with it. | The annotation disappears when the parent is deleted. |
| Query | `kubectl get nmfail` with printer columns. | `kubectl get machinedeployment -o jsonpath=...` |

The failure-record approach is implemented on `issue/nutanixmachine-failure-record`.
This branch is the annotation approach.

## What is recorded

The controller watches NutanixMachine. It does not add a finalizer. A finalizer
would block Machine Health Check if this controller were down.

An entry is written when any of these are present:

- `status.failureReason` or `status.failureMessage`
- a v1beta1 condition with severity Error or Warning, other than the progress
  conditions (`BootstrapDataNotReady`, `ClusterInfrastructureNotReady`,
  `ControlplaneNotInitialized`, `Deleting`)
- a v1beta2 condition with status False, a message, and a reason that is not one
  of those progress reasons
- the `capx.nutanix.com/vm-create-failure-count` annotation

That covers image, subnet, Prism Element cluster, project, resource group,
category, GPU, disk, storage container, guest customization, boot, address,
VM profile, volume group, and VM create or power-on failures. The machine spec
is copied onto `resourceContext`, so the image, subnets, project, categories,
disks, GPUs, and VM profile are still readable after the NutanixMachine is
gone. `involvedResources` lists those kinds. `failedResources` lists the kind
the error text points at, most specific first.

Prism VM create retries up to four times before CAPX sets `failureReason`.
Machine Health Check can delete the machine during that window, or while the
Prism task is still running and no error has been stored yet. The annotation
uses the condition or the failure-count annotation in the first case. In the
second case the delete event supplies the last object, including
`capx.nutanix.com/vm-creation-task-id`, and the reason is
`RemovedDuringVMCreate`. An in-flight create that is still running does not
create an entry.

`failureReasonSource` says where the text came from:

- `NutanixMachineStatus` — copied from the machine status fields
- `Condition` — the machine status fields were still empty
- `Annotation` — only the failure-count annotation was set
- `RemovedDuringVMCreate` — the machine was removed with a Prism task still in flight

`machineFailureReason` is the raw machine status value and stays empty when
CAPX had not set it.

## After the machine is gone

A replacement machine gets its own entry, keyed by UID. The old entry is
marked `machineDeleted: true` and `failurePresentAtDeletion: true` when the
error was still active. Deleting the machine does not remove the entry.

If the failure later clears and the NutanixMachine becomes healthy, the entry
stays and `recovered` is set. The error text is kept. A later failure clears
`recovered` and updates the text.

Deleted-machine entries are capped at 10 per parent. The oldest deleted
entries are removed past that cap. Entries for machines that still exist are
not removed to satisfy the cap. A parent that is not created yet is retried.
If the parent is deleted, the annotation goes with it.

## Reading it

Worker machines:

```shell
kubectl get machinedeployment -n <namespace> <name> \
  -o jsonpath='{.metadata.annotations.infrastructure\.cluster\.x-k8s\.io/nutanix-failure-records}'
```

Control plane machines: the same annotation on the KubeadmControlPlane.
Machines with neither owner: the same annotation on the Cluster.

## Tests

Unit tests cover message classification for each resource the machine
controller fails on, condition-only and annotation-only failures, in-flight
VM create removal, truncation, recovery, Machine Health Check style deletion,
control plane, cluster fallback, a missing parent, two machines on one
deployment, name reuse, namespace isolation, a corrupt annotation, and history
pruning. They also assert the NutanixMachine, Machine, and MachineDeployment
spec and status are not written.

The e2e spec `test/e2e/failure_propagation_test.go` (label
`failure-propagation`) creates a cluster with an image name that does not
exist, waits until the existing NutanixMachine failure status is set, checks
the parent annotation copied it, waits until Machine Health Check deletes the
machine, and checks the annotation still has the image error. The spec
shortens `nodeStartupTimeout` to one minute. The default template is still
10 minutes.

```shell
LABEL_FILTERS='failure-propagation' make test-e2e-cilium
```

The spec is built with `-tags e2e`.
