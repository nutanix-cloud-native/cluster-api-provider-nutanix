# NutanixMachine failure records

Machine Health Check deletes a Machine that does not become ready before
`nodeStartupTimeout` (10 minutes in the default cluster template). The Machine
owns the NutanixMachine, so that object is deleted with it. `status.failureReason`,
`status.failureMessage`, conditions, and the Prism resource names on the spec
are deleted too. The replacement machine starts empty, and the error that caused
the rollout is gone.

This branch adds a second object, `NutanixMachineFailure`, that keeps that
information. NutanixMachine status and Machine status are not written by this
controller. Their existing updates are unchanged.

## Why a new object

Two places looked possible:

| | `NutanixMachineFailure` | Annotation on MachineDeployment |
| --- | --- | --- |
| Control plane machines | Kept. Control plane machines have no MachineDeployment. | Needs a second target (KubeadmControlPlane) and a Cluster fallback. |
| Who writes the object | CAPX owns the record. | CAPX would patch an object Cluster API owns. A stale update can drop the annotation. |
| Multiple machines | One record per NutanixMachine UID. | One annotation has to hold every machine, and annotations are limited to 256 KB. |
| Cluster deletion | The record is owned by the Cluster and is removed with it. | The annotation disappears only when the parent is deleted. |
| Query | `kubectl get nmfail` with printer columns. | JSON inside an annotation. |

The annotation approach is implemented on `issue/nutanixmachine-failure-annotation`
for comparison. This branch is the failure-record approach.

## What is recorded

The controller watches NutanixMachine. It does not add a finalizer. A finalizer
would block Machine Health Check if this controller were down.

A record is written when any of these are present:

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
is copied onto `status.resourceContext`, so the image, subnets, project,
categories, disks, GPUs, and VM profile are still readable after the
NutanixMachine is gone. `status.involvedResources` lists those kinds.
`status.failedResources` lists the kind the error text points at, most specific
first.

Prism VM create retries up to four times before CAPX sets `failureReason`.
Machine Health Check can delete the machine during that window, or while the
Prism task is still running and no error has been stored yet. The record uses
the condition or the failure-count annotation in the first case. In the second
case the delete event supplies the last object, including
`capx.nutanix.com/vm-creation-task-id`, and the record reason is
`RemovedDuringVMCreate`.

`status.failureReasonSource` says where the text came from:

- `NutanixMachineStatus` — copied from the machine status fields
- `Condition` — the machine status fields were still empty
- `Annotation` — only the failure-count annotation was set
- `RemovedDuringVMCreate` — the machine was removed with a Prism task still in flight

`status.machineFailureReason` is the raw machine status value and stays empty
when CAPX had not set it.

## After the machine is gone

The record is named from the NutanixMachine UID, so a replacement machine gets
its own record. The old record is marked `status.machineDeleted: true` and
`status.failurePresentAtDeletion: true` when the error was still active.
Deleting the machine does not delete the record.

If the failure later clears and the NutanixMachine becomes healthy, the record
stays and `status.recovered` is set. The error text is kept. A later failure
clears `recovered` and updates the text.

The Cluster is the owner (not the controller owner, and not blocking deletion).
Cluster deletion removes the records. `clusterctl move` moves them with the
other infrastructure objects.

Deleted-machine records are capped at 50 per Cluster. The oldest deleted
records are removed past that cap. Records for machines that still exist are
not removed to satisfy the cap.

## Reading it

```shell
kubectl get nmfail -A
kubectl describe nmfail -n <namespace> <name>
```

Records for one cluster:

```shell
kubectl get nmfail -l cluster.x-k8s.io/cluster-name=<cluster>
```

Records for one MachineDeployment:

```shell
kubectl get nmfail -l cluster.x-k8s.io/deployment-name=<machine-deployment>
```

## Tests

Unit tests cover message classification for each resource the machine
controller fails on, condition-only and annotation-only failures, in-flight
VM create removal, truncation, recovery, Machine Health Check style deletion,
control plane and standalone machines, name reuse, namespace isolation, and
history pruning. They also assert the NutanixMachine and Machine objects are
not written.

The e2e spec `test/e2e/failure_propagation_test.go` (label
`failure-propagation`) creates a cluster with an image name that does not
exist, waits until the existing NutanixMachine failure status is set, checks
the failure record copied it, waits until Machine Health Check deletes the
machine, and checks the record still has the image error. The spec shortens
`nodeStartupTimeout` to one minute. The default template is still 10 minutes.

```shell
LABEL_FILTERS='failure-propagation' make test-e2e-cilium
```

The spec is built with `-tags e2e`. The default template timeout stays 10 minutes.
