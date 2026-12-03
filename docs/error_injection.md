# CAPX error-injection framework

This run creates a Cluster with the real CAPX and CAPI managers and points Prism Central at `ntnx-sim`, the in-memory Prism simulator. No Prism hardware is required. Each case then injects one Prism failure, waits for the machine, deletes it, and checks that nothing was left behind.

There are two commands:

| Command | What it starts | What it proves |
| --- | --- | --- |
| `make test-ei` | envtest, `ntnx-sim`, the CAPI manager, and the unmodified CAPX manager | One cluster, then every selected catalog case through the controllers |
| `make test-ei-rounds` | `ntnx-sim` only | 10,000 rounds of every negative HTTP status across VM, category, protection policy, recovery plan, and the cluster-create reads |

The nightly workflow [`.github/workflows/ei-nightly.yaml`](../.github/workflows/ei-nightly.yaml) runs both.

## What a passing run means

- **Idempotency.** A dropped connection, a slow accept, or a repeated `NTNX-Request-Id` leaves exactly one object. A second call with the same request id returns the original object.
- **No leak.** After the machine is deleted, no VM with that name remains. The 10,000-round run also checks categories, protection policies, and recovery plans.
- **Transient errors recover.** The first call returns the injected error (429, 500, 502, 503, 504, and the retryable Prism error groups). The next call for that same retry succeeds and the VM is created. Nobody edits the cluster in between.
- **Terminal errors stop.** A 4xx such as 400, 401, 403, 404, or an invalid image, subnet, or cluster name ends with `status.failureReason` set (`CreateError` or `PowerOnError`) and the VM count the case expects. Delete still removes every VM the case created.

The expected behavior of each catalog case is the `Expect` and `Note` on that case in [`test/ei/catalog.go`](../test/ei/catalog.go). `make test-ei` prints one line per case: `PASS EI-013 ...` or `FAIL EI-042 ...`.

## What the controller run does

`make test-ei` builds four binaries and starts them against a local API server:

```text
make test-ei
  build bin/ntnx-sim          Prism Central stand-in, listens on 127.0.0.1:9440
  build bin/capi-manager      Cluster API core manager
  build bin/manager           CAPX manager, the same code as a production build
  build bin/simrun            driver
  simrun --ei --workdir _artifacts/ei
```

`simrun` then does this, in order:

1. Starts envtest (kube-apiserver and etcd) with the CAPI and CAPX CRDs. The kubeconfig is `_artifacts/ei/kubeconfig`.
2. Starts `ntnx-sim` with user `admin` and password `sim-secret`. It seeds a Prism Element (`pe-sim`), a subnet (`subnet-sim`), an image (`ubuntu-sim`), and a storage container.
3. Starts the CAPI manager and the CAPX manager against that API server. CAPX is not stubbed. It talks to the simulator with the normal v4 client.
4. Creates namespace `sim-test`, the Prism credential secret, a `Cluster` named `c1`, and a `NutanixCluster` whose Prism Central address is `127.0.0.1:9440` with `insecure: true`.
5. Waits until `NutanixCluster` is Ready and the Cluster's infrastructure is provisioned. That step does not create a VM.
6. For each selected case, creates one Machine (`c1-ei-013` and so on) plus its `NutanixMachine` and a bootstrap secret, aimed at the seeded image, cluster, and subnet.
7. Before creating the machine, installs the case's fault plan with `PUT https://127.0.0.1:9440/-/faults`.
8. Waits until the machine matches the case, or until the budget expires (45 seconds for a terminal failure, 90 seconds for a VM to come up, unless the case sets its own).
9. For a transient case, reads `GET /-/calls` and requires that the first matching Prism call returned the injected status and a later call to the same path returned 2xx.
10. Clears the fault, deletes the `NutanixMachine`, the Machine, and the bootstrap secret, and requires zero VMs with that name. A VM that survived delete fails the case as an orphan.
11. Writes `_artifacts/ei/junit.xml` and `_artifacts/ei/results.json`. A failed case also writes `_artifacts/ei/cases/EI-0xx.txt`.

```text
envtest API server
    ^
    |  Cluster, NutanixCluster, Machine, NutanixMachine
    |
CAPI manager          CAPX manager
                          |
                          |  HTTPS, basic auth, NTNX-Request-Id
                          v
                      ntnx-sim :9440
                          |
                          +-- normal Prism handlers (VM, image, subnet, cluster,
                          |   category, task, protection policy, recovery plan)
                          +-- fault plan from PUT /-/faults
```

One envtest and one simulator serve the whole catalog. Faults are swapped between cases. That is what keeps 100 cases in one run.

## Catalog

Cases are `EI-001` through `EI-100`, in [`test/ei/catalog.go`](../test/ei/catalog.go). Run a class, a list of ids, or everything.

| Class | What it injects | Pass condition |
| --- | --- | --- |
| `http` | One HTTP status on `POST /ahv/config/vms`. 400, 401, 403, 404, 405, 406, 408, 409, 412, 415, 422, 428 are terminal. 429, 500, 501, 502, 503, 504 fail once and the next call succeeds. | Terminal: `Failed` / `CreateError`, no VM. Transient: `Provisioned`, one VM. |
| `group` | HTTP 400 with a Prism `errorGroup` on VM create. Rate-limit and dependency groups fail once and then succeed. Invalid spec, missing subnet, missing image, and auth groups are terminal. | Same split as `http`. |
| `task` | The `CreateVm` task completes `FAILED` or `CANCELED`, or fails after the VM is already visible. | A failed task must set `CreateError` with no VM. The visible-VM case must adopt that VM and finish `Provisioned`. |
| `power` | Power-on HTTP 403, 400, 412, 409, 429, 500, 503, plus a failed power-on task and address-pool exhaustion. | Terminal: `PowerOnError`, then delete removes the VM. Transient: the VM powers on. |
| `lookup` | Missing image, Prism Element, subnet, or storage container. HTTP errors on image, cluster, and subnet list, and on custom attributes. | A missing or forbidden lookup is `CreateError` and no VM. A 429, 500, or 503 fails once and then the VM is created. |
| `category` | HTTP 403, 400, 429, 503, 500 on the category API, including an extra category on the machine. | 403 and 400 are terminal. 429, 500, and 503 fail once and then the VM is created. |
| `cluster` | Prism Central version lookup returns 401, 503, or 504, or the simulator reports `pc.7.6`. | 401 and the `pc.7.6` project path must stop the machine. 503 and 504 fail once and then the VM is created. |
| `idempotency` | Drop the create response after Prism accepted it, drop the connection before accept, delay the create, seed a VM with the same name, refuse every create because the VM limit is 0, one 503, drop power-on twice. | One VM, except the VM-limit case, which fails with no VM. |
| `resource` | The subnet IP pool is exhausted. | `PowerOnError`, then delete removes the VM. |
| `delete` | After a healthy create, the first delete returns 503, 500, or 429, the VM is removed in Prism before CAPX deletes it, or the delete task fails once. | The retry removes the VM. Nothing remains. |

Prism error groups that take the same CAPX branch as a case already in the catalog are listed in `AliasedGroups` in `catalog.go` instead of being copied into another slow controller run. HTTP 407 and 413 through 451 follow the same terminal path as HTTP 405. HTTP 505 through 511 follow the same retry path as HTTP 500.

A case that is expected to end `Failed` gives up early when CAPX has armed `capx.nutanix.com/vm-create-retry-after` and left `failureReason` empty. The message names the annotation and the retry time. That is the signal that the machine is going to retry for 30 minutes instead of stopping.

## The 10,000-round leak run

`make test-ei-rounds` does not start Kubernetes or CAPX. It drives the simulator's HTTP API for `EI_ROUNDS` rounds (default 10,000). Each round injects every transient status (408, 429, 500, 502, 503, 504) and every terminal status (400, 401, 403, 404, 405, 409, 412, 415, 422, 428) into:

- `POST /api/vmm/v4.2/ahv/config/vms`
- `POST /api/prism/v4.2/config/categories`
- `POST /api/datapolicies/v4.2/config/protection-policies`
- `POST /api/datapolicies/v4.2/config/recovery-plans`
- `POST /api/nutanix/v3/recovery_plans` (the v3 API the virtual HA controller uses)
- `GET` of images, subnets, clusters, storage containers, tasks, and the domain manager

For a transient status the first call returns that status, the next call with the same `NTNX-Request-Id` succeeds, a third call returns the same object, and delete leaves zero. For a terminal status the call returns that status and the store does not grow. The round fails if the inventory of VMs, categories, protection policies, or recovery plans changed.

A full 10,000-round run takes on the order of 20 minutes on a laptop. `EI_ROUNDS=20` is the sample.

Protection policies and recovery plans are created by the virtual HA controller, not by a plain `NutanixMachine`. The simulator implements those APIs so the leak run can exercise them. The controller catalog covers the cluster-create path: VM, image, subnet, cluster, storage container, category, task, and Prism Central version.

## Run it yourself

From the CAPX checkout, with [devbox](https://www.jetpack.io/devbox/docs/installing_devbox/) and direnv set up the same way as the rest of this repo (`direnv allow` on first entry):

```sh
cd cluster-api-provider-nutanix

# envtest binaries. direnv usually exports KUBEBUILDER_ASSETS.
# If the variable is empty:
#   source <(setup-envtest use -p env "$(sed -n 's/^ENVTEST_VERSION=//p' Makefile)")

make test-ei                         # all 100 cases
make test-ei EI_CASES=http           # one class
make test-ei EI_CASES=category,delete
make test-ei EI_CASES=EI-001,EI-013  # these two cases only
make test-ei EI_SOAK=10              # catalog, then 10 extra create/delete iterations
make test-ei-rounds EI_ROUNDS=20     # short leak sample
make test-ei-rounds                  # 10000 rounds
make test-ei-leak                    # 1000 sequential iterations, 10 clusters, one machine at a time
make test-ei-leak EI_LEAK=20 EI_LEAK_CLUSTERS=2
```

`make test-ei-leak` is the local leak and duplicate run. It does not run the 100 catalog cases first. It creates clusters `c1` through `c10` one at a time. On each cluster it creates and deletes machines one at a time, rotating the production failures (503, 429, 500, and 504 on create, 408 once then success, 408 on every attempt, a two-second delayed create, a dropped create, 400, 403, 404, a missing image or subnet, a failed create task, power-on 403, an exhausted IP pool, category 503 and 403, a VM that already exists, and delete 503, 504, or 429). A 408 that never clears leaves the machine retrying with no failure reason and no VM; the leak bar for that step is still zero VMs after delete. A duplicate is a second VM with the same name at any point. After every machine is deleted the VM count for that name is zero. Every 20 iterations, and again when a cluster is deleted, the simulator compacts finished tasks and request-id records whose objects are already gone. Compaction must not change the live inventory. Categories must stay flat for the rest of a cluster after its first machine.

`EI_CASES` accepts `all`, one class name, several classes separated by commas, or `EI-` ids separated by commas. An unknown id fails the run before any cluster is created.

The first `make test-ei` compiles the managers. Later runs in the same tree only recompile what changed. A full catalog is the long run, on the order of an hour, because each case creates and deletes a machine through the real controllers. A single case is about ten seconds after the processes are up, plus the compile.

### Useful knobs

| Knob | Default | What it changes |
| --- | --- | --- |
| `EI_CASES` | `all` | Which catalog cases run. |
| `EI_SOAK` | `0` | Extra machines created after the catalog. Each machine's first VM create returns HTTP 503 once; the retry must succeed; delete must leave no VM and must not grow the category count. The nightly schedule uses `10`. |
| `EI_TIMEOUT` | `180m` | Wall clock for the whole `simrun` process, passed as `--timeout`. Raise it for a large soak. |
| `EI_ROUNDS` | `10000` | Rounds in `make test-ei-rounds`. `go test` without this variable runs one round. |
| `SIM_ARGS` | empty | Extra `simrun` flags, appended to both `make test-ei` and `make test-sim`. |
| `KUBEBUILDER_ASSETS` | from direnv | Directory of the envtest kube-apiserver and etcd binaries. |

`simrun` flags that matter for this pipeline:

| Flag | Default | What it changes |
| --- | --- | --- |
| `--ei` | off | Run the catalog. `make test-ei` sets this. |
| `--cases` | `all` | Same values as `EI_CASES`. |
| `--soak` | `0` | Same as `EI_SOAK`. |
| `--timeout` | `10m` | `make test-ei` passes `EI_TIMEOUT` instead, because 100 cases do not fit in 10 minutes. |
| `--workdir` | a temp directory | `make test-ei` uses `_artifacts/ei`. Logs, kubeconfig, and the JUnit report land here. |
| `--vm-create` | `0` | How long `ntnx-sim` waits before a create task succeeds. |
| `--vm-power-on` | `0` | Same for power-on. |
| `--vm-delete` | `0` | Same for delete. |
| `--max-concurrent-reconciles` | `10` | Passed through to the CAPX manager. |
| `--keep` | off | Used by the scale scenario (`make test-sim`). The catalog always deletes each machine. |

Example, with slower Prism tasks so the logs are easier to read:

```sh
make test-ei EI_CASES=EI-013,EI-051 SIM_ARGS="--vm-create 2s --vm-power-on 2s"
```

Run the driver without `make` after the binaries exist:

```sh
KUBEBUILDER_ASSETS="$KUBEBUILDER_ASSETS" \
  bin/simrun --ei --cases EI-001,http --soak 0 --timeout 30m --workdir _artifacts/ei
```

### What a failure looks like

`make test-ei` exits non-zero if any case fails. The failing line names the case file:

```text
FAIL EI-042 CreateVm task fails INTERNAL_ERROR (14s)
  expected: EI-042: Failed/CreateError within 25s; 0 VM(s) at outcome, 0 after delete. ...
  actual:   phase=Pending failureReason="" failureCount=1 retryAfter=... vms=0
  detail:   _artifacts/ei/cases/EI-042.txt
```

That file contains the case note, the machine status, and the tail of `_artifacts/ei/capx-manager.log`. The simulator log is `_artifacts/ei/ntnx-sim.log`. The CAPI log is `_artifacts/ei/capi-manager.log`.

While a run is in progress the simulator admin API is open without Prism auth:

```sh
curl -sk https://127.0.0.1:9440/-/healthz
curl -sk https://127.0.0.1:9440/-/vms
curl -sk https://127.0.0.1:9440/-/inventory
curl -sk https://127.0.0.1:9440/-/calls
curl -sk https://127.0.0.1:9440/-/stats
kubectl --kubeconfig _artifacts/ei/kubeconfig -n sim-test get machine,nutanixmachine
```

`/-/inventory` is the leak check: VM, category, protection-policy, and recovery-plan counts. `/-/calls` is the Prism traffic since the current fault plan was installed, which is how a transient case proves the first call failed and the next one succeeded.

### Nightly and a manual CI run

The workflow runs at 21:30 UTC and can also be started by hand from the Actions tab (`workflow_dispatch`). Inputs:

| Input | Scheduled value | What it selects |
| --- | --- | --- |
| `cases` | `all` | Same as `EI_CASES`. |
| `soak` | `10` | Same as `EI_SOAK`. A hand dispatch defaults to `0` unless you type a number. |
| `rounds` | `10000` | Same as `EI_ROUNDS`. |

The job timeout is 240 minutes. JUnit, the JSON report, and per-case files are uploaded as the `capx-ei-results` artifact even when the job fails.

```sh
gh workflow run ei-nightly.yaml -f cases=EI-013 -f soak=0 -f rounds=20
```

## Add or change a case

1. Add a `Case` in `Cases()` in [`test/ei/catalog.go`](../test/ei/catalog.go). The id is assigned from the position, so insert it where you want it and let `EI-001` renumber. `TestCatalog` requires exactly 100 sequential ids today; update that count in [`test/ei/catalog_test.go`](../test/ei/catalog_test.go) when the catalog grows.
2. Set `Class` to an existing class, or add the new name to the class list in `TestCatalog`.
3. Set `Expect`. `OutcomeProvisioned` means phase `Provisioned`, a provider ID, the expected VM count, at least one address, and an empty `failureReason`. `OutcomeFailed` means `failureReason` is set (and equals `FailureReason` when that field is set) and the VM count matches.
4. Describe the contract in `Note`. That sentence is what the failure output prints.
5. Put the Prism failure in `Plan`. A transient HTTP fault uses `Times: 1`, so the first matching call fails and the next one hits the real handler. `Times: 0` fails every match, which is a terminal fault.
6. If the failure happens during delete rather than create, set `After` to one of `delete-503`, `delete-500`, `delete-429`, `delete-oob`, `delete-task`, or add a branch in `afterPlan` in [`test/ei/run.go`](../test/ei/run.go).
7. Run `go test ./test/ei/ ./test/simulator/ -count=1` and then `make test-ei EI_CASES=<the new id>`.

Fault fields accepted by `PUT /-/faults`:

| Field | Meaning |
| --- | --- |
| `rules[].method` | HTTP method. Empty matches every method, which is how a category fault hits both GET and POST. |
| `rules[].pathContains` / `pathExcludes` | Substring match on the URL path. |
| `rules[].status` | HTTP status to return. `0` with no drop runs the real handler, which is how a pure delay is expressed. |
| `rules[].errorGroup` / `code` / `message` | The v4 `AppMessage` body. CAPX and prism-go-client classify 401, 403, 404, 429, and 5xx from the status. Other statuses are classified from `errorGroup`. |
| `rules[].times` | How many matches to inject. `1` is the transient contract. `0` injects every match. |
| `rules[].drop` | Close the connection before the handler runs. |
| `rules[].dropAfter` | Run the handler, store the VM and the request id, then close the connection. The retry must reuse the request id. |
| `rules[].delay` | Wait before handling. |
| `rules[].emptyBody` / `rawBody` | A status with no JSON, or a body that is not a v4 error. |
| `taskRules[].operation` | `kVmCreate`, `kVmPowerOn`, `kVmDelete`, `kVmUpdate`, or `kVmPowerOff`. |
| `taskRules[].publishVM` | Store the VM and then fail the task, so CAPX can adopt it. |
| `taskRules[].status` | `CANCELED` or the default `FAILED`. |
| `exhaustSubnet` | That subnet's IP pool refuses new addresses. |
| `maxVMs` | Override the simulator VM cap. `0` rejects every create. |
| `pcVersion` | Value reported by the domain manager until the plan is cleared. `pc.7.6` makes CAPX call the project APIs. |

`DELETE /-/faults` restores normal responses. The harness does this between cases.

To cover a new Prism URL, add the route under `test/simulator/` (see `handlers_vmm.go`, `handlers_prism.go`, and `handlers_dataprotection.go`) and a fault whose `pathContains` matches it. A route that returns 501 is still a useful negative case: the fault plan can replace that 501 with any status.

## Files

| Path | Role |
| --- | --- |
| `test/ei/catalog.go` | The 100 cases and the expected outcome of each. |
| `test/ei/run.go` | Create the cluster once, run each case, check the next-call rule, delete, write the report. |
| `test/ei/soak.go` | Extra create/delete iterations under a single HTTP 503. |
| `test/ei/objects.go` | Namespace, Cluster, NutanixCluster, Machine, and credential secret. |
| `test/ei/observe.go` | Poll the machine and decide pass or fail. |
| `test/simulator/faults.go` | Fault plan, and the code that turns a match into an HTTP response or a failed task. |
| `test/simulator/handlers_dataprotection.go` | Protection policy and recovery plan routes, including v3 recovery plans, with request-id replay. |
| `test/simulator/roundtrip_test.go` | The 10,000-round leak and duplicate test. |
| `test/simulator/cmd/simrun/main.go` | Process supervisor. `--ei` selects the catalog. |
| `.github/workflows/ei-nightly.yaml` | Scheduled and manual CI. |

## Live Prism

Injected statuses are produced by `ntnx-sim`. A live Prism Central is the hardware end-to-end target (`make test-e2e-cilium` with the usual `NUTANIX_*` credentials). That run does not install a fault plan, because a real Prism will not return a chosen status on the first call and success on the next.
