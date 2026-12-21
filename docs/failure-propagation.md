# NutanixMachine failure propagation

CAPX copies a NutanixMachine failure onto a parent that is still there after Machine Health Check deletes the Machine. The annotation key is `infrastructure.cluster.x-k8s.io/nutanix-failure-records`.

Worker machines, read the MachineDeployment:

```shell
kubectl get machinedeployment -n <namespace> <name> \
  -o jsonpath='{.metadata.annotations.infrastructure\.cluster\.x-k8s\.io/nutanix-failure-records}'
```

Control-plane machines, read the KubeadmControlPlane with the same jsonpath. If that parent did not exist when the failure was recorded, the same annotation is on the Cluster.

The record keeps the failure text, the resources the spec referenced, and `machineDeleted` / `failurePresentAtDeletion` after the NutanixMachine is gone. A later successful reconcile sets `recovered` and keeps the old text.

Design and retention rules: [nutanixmachine-failure-propagation.md](design/nutanixmachine-failure-propagation.md).
