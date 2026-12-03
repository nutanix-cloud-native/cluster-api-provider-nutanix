# ntnx-sim: a Prism Central simulator for CAPX

`ntnx-sim` is an in-memory Prism Central that serves the subset of the Nutanix
v4 API CAPX uses. It lets an **unmodified** CAPX manager run without Nutanix
hardware, for scale testing or hardware-free CI.

It is a library (`test/simulator`, an `http.Handler` over an in-memory store)
plus a thin binary (`test/simulator/cmd/ntnx-sim`).

## What it serves

| API | Endpoints |
| --- | --- |
| SDK version negotiation | `OPTIONS /api/{namespace}/unversioned/info` |
| v3 session login | `GET /api/nutanix/v3/users/me` (CAPX's v3 client logs in at construction; nothing else v3 is served) |
| vmm | VMs list/get/create/delete, `$actions/power-on`, `$actions/power-off`, `$actions/add-custom-attributes`; images list/get |
| clustermgmt | clusters list/get; storage containers list |
| networking | subnets list/get |
| prism | categories list/get/create/delete; domain managers list/get; tasks list/get |
| operational | `GET /-/healthz`, `GET /-/stats` (per-route request counters, task outcomes, injected faults, store sizes) |

Everything else under `/api` answers **501** so an unexpected call fails loudly
instead of silently succeeding. Projects, metro/vHA (recovery plans, DR
config), GPUs and volume groups are out of scope for now.

## How it stays wire-compatible

Every response is produced by marshalling the same `ntnx-api-golang-clients`
model structs that CAPX unmarshals through `prism-go-client`, so envelopes,
`$objectType` discriminators and enum spellings match by construction. The
test suite drives the simulator through the real `prism-go-client` converged
client with the exact call sequence and `$filter` strings CAPX issues.

Behaviours CAPX depends on:

- Mutations return `202` plus a task reference. Tasks go `RUNNING` then
  `SUCCEEDED` after the configured duration and list the affected entity, which
  is what `Operation.Wait` in prism-go-client resolves.
- `GET` responses carry an `ETag` (header and `$reserved`); mutations require
  `If-Match` and answer `412` on mismatch.
- `$filter` is evaluated by a small OData parser covering `eq/ne/gt/ge/lt/le`,
  `and/or/not`, parentheses, typed enum literals such as
  `Prism.Config.TaskStatus'RUNNING'` and the `entitiesAffected/any(a:a/extId eq '...')`
  lambda. `$page`/`$limit` paginate in `extId` order, which is what the converged
  iterator needs to walk a list without skipping or repeating entities.
- VM create stays invisible until its task succeeds. A repeated create that
  sends the same `Ntnx-Request-Id` returns that task instead of a second VM.
- `GET /api/prism/{version}/config/domain-managers` reports `pcVersion`
  (default `pc.7.5`). CAPX reads this before it creates a machine. `pc.7.5`
  keeps it off the Prism Central 7.6 project and GPU-profile calls.
- Powering a VM on allocates an address from the subnet's pool and reports it as
  a learned IP on the NIC, which populates `NutanixMachine.status.addresses`.
  An exhausted pool fails the power-on task.
- Empty lists omit `data`, as Prism Central does; the SDK cannot decode `[]`.

## Running it

```sh
go build -o bin/ntnx-sim ./test/simulator/cmd/ntnx-sim
bin/ntnx-sim --listen :9440 --username admin --password ntnx-sim \
  --tls-cert-out /tmp/ntnx-sim-ca.pem \
  --vm-create-duration 30s --vm-power-on-duration 45s
```

prism-go-client only speaks HTTPS, so a self-signed certificate is generated
(SANs from `--tls-hosts`) unless `--tls-cert/--tls-key` are given. Point CAPX
at it:

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: NutanixCluster
spec:
  prismCentral:
    address: ntnx-sim.ntnx-sim.svc      # must be in --tls-hosts
    port: 9440
    insecure: false
    additionalTrustBundle:
      kind: ConfigMap
      name: ntnx-sim-ca                  # data.ca.crt = contents of --tls-cert-out
    credentialRef:
      kind: Secret
      name: ntnx-sim-credentials         # the usual CAPX basic-auth credential secret
  controlPlaneEndpoint:
    host: 10.10.255.1                    # CAPX treats this as user input; the harness owns it
    port: 6443
```

Or set `insecure: true` and skip the trust bundle. The cluster, subnet and
image names in the cluster template must match the seed
(`pe-sim`, `subnet-sim`, `ubuntu-sim`, `default-sim` by default). See
`config.example.yaml` for a multi-cluster seed, timing and fault settings.

## Running CAPX against it with no hardware

`make test-sim` builds the CAPX manager, the CAPI core manager (from the
version in `go.mod`), `ntnx-sim` and a driver (`cmd/simrun`), then:

1. starts envtest (kube-apiserver and etcd) with the CAPI and CAPX CRDs,
2. starts all three processes against it,
3. creates a Cluster and NutanixCluster pointing at the simulator, then
   `SIM_MACHINES` Machines and NutanixMachines with hand-made bootstrap
   secrets,
4. waits for every Machine to reach `Provisioned` with a providerID and an
   address, prints the simulator's per-route request statistics,
5. deletes the Cluster and waits for CAPI and CAPX to remove every VM.

```sh
make test-sim                                                       # one machine, instant tasks
make test-sim SIM_MACHINES=50 SIM_ARGS="--vm-create 10s --vm-power-on 15s"
make test-sim SIM_MACHINES=50 SIM_ARGS="--vm-create 10s --vm-power-on 15s --max-concurrent-reconciles 50"
```

Logs, certificates and the kubeconfig land in the work directory printed at
start (`--workdir` to choose it). `--keep` leaves everything running for
poking at with `kubectl --kubeconfig <workdir>/kubeconfig`.

Machines stop at `Provisioned` rather than `Running` because nothing fakes the
workload cluster's nodes; that is the harness's job (see below). The driver
also stamps the `cluster.x-k8s.io/v1beta1` contract label on the CAPX CRDs,
which kustomize normally adds and CAPI core requires.

## Error-injection catalog

End-to-end description, the knobs, and the manual run steps are in
[docs/error_injection.md](../../docs/error_injection.md).

`make test-ei` runs 100 cluster-create cases through the same unmodified CAPX
manager. Each case injects one Prism failure (HTTP status, v4 `errorGroup`,
task failure, missing image/subnet/cluster, IP pool exhaustion, a dropped
connection, or a delete error), then checks the machine and that delete leaves
no VM behind. A transient fault is armed for exactly one response: the first
call returns the error and the next call for that retry succeeds. A failing
case writes `_artifacts/ei/cases/<id>.txt` (the expectation, the machine
status, and the tail of the CAPX log) and `_artifacts/ei/junit.xml`.

```sh
make test-ei                                  # all 100, against ntnx-sim
make test-ei EI_CASES=http                    # one class
make test-ei EI_CASES=EI-001,EI-013           # selected ids
make test-ei EI_SOAK=20                       # plus 20 create/delete iterations; the first create is a 503
make test-ei-rounds                            # 10000 rounds, every negative status, no hardware
make test-ei-rounds EI_ROUNDS=20              # a short leak/duplicate sample
```

`make test-ei-rounds` does not start CAPX. It drives the simulator's Prism
APIs directly, which is what makes 10000 rounds finish in minutes. Each round
injects every transient status (408, 429, 500, 502, 503, 504) and every
terminal status (400, 401, 403, 404, 405, 409, 412, 415, 422, 428) into VM
create, category create, protection-policy create, v4 recovery-plan create,
and the v3 recovery-plan create CAPX uses for virtual HA. The same round
injects those statuses into the reads cluster create makes: images, subnets,
clusters, storage containers, tasks, and the domain manager. A transient
status is returned once; the retry with the same `NTNX-Request-Id` succeeds
and leaves one object, then delete leaves zero. A terminal status stores
nothing. The round fails if the inventory changed.

Negative statuses cannot be forced out of a live Prism Central, so this bar
runs against ntnx-sim. The controller catalog above is the real CAPX manager
against that same simulator. A live Prism run is the existing hardware e2e
(`make test-e2e-cilium`), which has no injected faults.

Classes: `http`, `group`, `task`, `power`, `lookup`, `category`, `cluster`,
`idempotency`, `resource`, `delete`. The expected behavior of each case is the
`Expect` and `Note` fields in `test/ei/catalog.go`. Groups that share a CAPX
branch are listed in `AliasedGroups` instead of being copied into identical
rows. The nightly workflow is `.github/workflows/ei-nightly.yaml`.

`PUT /-/faults` replaces the simulator fault plan. `DELETE /-/faults` clears
it. `GET /-/vms` lists VMs for the orphan check.

## Using it as a library

```go
sim, err := simulator.New(simulator.DefaultConfig(), simulator.WithHooks(simulator.Hooks{
    OnVMPoweredOn: func(ctx context.Context, ev simulator.VMEvent) {
        // ev.VM is the SDK model (extId, name, customAttributes carry the providerID).
        // ev.Addresses lists the IPs assigned to its NICs.
        // A scale harness creates its fake Node / etcd member here.
    },
    OnVMDeleted: func(ctx context.Context, ev simulator.VMEvent) { /* tear it down */ },
}))
srv := httptest.NewUnstartedServer(sim.Handler())
srv.StartTLS()
```

Hooks fire after the corresponding task completes, outside the store lock. The
simulator does not model the workload cluster: a real VM would run cloud-init
and join the cluster, a simulated one does nothing. Whatever fakes the nodes
(for example `cluster-api/test/infrastructure/inmemory`) belongs in the
harness, keyed on the VM's `providerid:` custom attribute.

## Scale-testing notes

- Every mutation in CAPX blocks the reconcile goroutine in `Operation.Wait`,
  polling the task once a second. With the default `--max-concurrent-reconciles=10`
  the number of in-flight VM operations is bounded by concurrency times task
  duration, so `timing.vmCreate` and `timing.vmPowerOn` are the primary
  throughput dials. Run both an "instant" and a realistic-timing profile; they
  expose different limits.
- `faults.rateLimitEvery` answers 429 with `RATE_LIMIT_EXCEEDED`. The v4 SDK
  retries 429 (and 408/503/504) up to five times at three second intervals
  before CAPX sees `converged.ErrRateLimit`, so a low N mostly adds latency and
  a high N mostly adds request volume. 500s are not retried and surface
  immediately as `converged.ErrInternal`.
- `/-/stats` reports request counts and mean latency per route pattern, which
  is a direct measure of CAPX's PC request volume per reconcile.
- `prismCentral.address` is the natural shard key: run several simulators and
  spread clusters across them.
