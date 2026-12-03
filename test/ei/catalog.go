/*
Copyright 2026 Nutanix

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package ei drives the unmodified CAPX manager against ntnx-sim through one
// cluster-create scenario per case.
package ei

import (
	"fmt"
	"strings"
	"time"

	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/test/simulator"
)

const (
	// OutcomeProvisioned means the Machine reaches Provisioned with one VM.
	OutcomeProvisioned = "provisioned"
	// OutcomeFailed means NutanixMachine.status.failureReason is set and the
	// VM count matches Expect.VMs. Delete must still remove every VM.
	OutcomeFailed = "failed"

	reasonCreate  = "CreateError"
	reasonPowerOn = "PowerOnError"

	pathVMs        = "/ahv/config/vms"
	pathPowerOn    = "$actions/power-on"
	pathAttrs      = "add-custom-attributes"
	pathImages     = "/content/images"
	pathClusters   = "/clustermgmt/"
	pathSubnets    = "/config/subnets"
	pathCategories = "/config/categories"
	pathPC         = "/domain-managers"

	// AliasedGroups are Prism error groups that take the same CAPX branch as a
	// case already in the catalog. Task text is not classified: every failed
	// CreateVm task arms the 30 minute backoff (EI-049). Sync 400s with an
	// unknown group are terminal (EI-027). Sync 429/5xx and the rate-limit
	// groups are retried (EI-013, EI-042).
	AliasedGroups = "" +
		"accepted: ALREADY_EXISTS, GC_PROFILE_ETAG_NOT_MODIFIED, MIGRATE_VM_WARNING, POLICY_ETAG_NOT_MODIFIED, " +
		"VM_GPU_ALREADY_EXISTS, VM_NGT_ALREADY_INSTALLED, VM_NGT_ALREADY_MOUNTED, VM_NGT_ALREADY_UPGRADED, " +
		"VM_PROFILE_ETAG_NOT_MODIFIED, VM_SERIAL_PORT_INDEX_IN_USE (same sync branch as EI-020 when returned as HTTP 400; " +
		"a VM that really exists is EI-086). " +
		"terminal task/sync groups not given their own row: API_VERSION_NOT_SUPPORTED, BULK_CLONE_ERROR, " +
		"CLUSTER_INCABABLE_FOR_SHARED_STORAGE, CLUSTER_NOT_CAPABLE, CONFLICT_NOT_FOUND, CREATE_NIC_ERROR, " +
		"DEPRECATION_ERROR, ENTITY_MISMATCH, ESXI_GUEST_TOOLS_UNAVAILABLE_ERROR, GC_PROFILE_*, GUEST_CUSTOMIZATION_ERROR " +
		"codes other than the representative, IMAGE_CHECKOUT_ERROR, INVALID_CONFIGURATION_ERROR, MIGRATE_NIC_ERROR, " +
		"MIGRATE_VM_ERROR, MULTIPLE_STORAGE_CLUSTER_ERROR, NON_LOCAL_VM_RECOVERY_POINT_ERROR, NO_POLICY_COMPLIANT_CLUSTER_ERROR, " +
		"NO_STORAGE_POLICY_COMPLIANT_CONTAINER_ERROR, NO_SUITABLE_CLUSTER_ERROR, PARTIALLY_CONFIGURED_VM, POLICY_*, " +
		"RESOURCE_SHORTAGE_ERROR, SUBNET_ACCESS_DENIED_ERROR, TEMPLATE_*, TRANSFER_FILES_TO_GUEST_*, VG_*, VM_CDROM_NOT_FOUND, " +
		"VM_CONSOLE_*, VM_DEVICE_BUNDLE_*, VM_DISK_*, VM_EMPTY_CDROM_NOT_FOUND, VM_GPU_*, VM_HOST_AFFINITY_*, " +
		"VM_INVALID_POWER_STATE_ERROR, VM_INVALID_REQUEST_ID_HEADER, VM_INVALID_STATE_ERROR, VM_INVALID_VM_UUID, " +
		"VM_MISSING_REQUEST_ID_HEADER, VM_NGT_*, VM_NIC_*, VM_NOT_FOUND, VM_OWNER_NOT_FOUND, VM_PCIE_*, VM_PROFILE_*, " +
		"VM_PROJECT_*, VM_RECOVERY_POINT_*, VM_RESOURCE_GROUP_*, VM_SERIAL_PORT_*, VM_STORAGE_*, VM_UNAUTHORIZED_REQUEST. " +
		"HTTP 407, 413, 414, 416, 417, 421, 423, 424, 426, 431 and 451 are unclassified 4xx and follow EI-005 (terminal). " +
		"HTTP 505-511 follow EI-014 (retry, then provision)."
)

// Expect is the production contract for one case, not a description of today's workaround.
type Expect struct {
	Outcome       string
	FailureReason string
	// VMs is how many VMs with the machine's name may exist once the outcome is reached.
	VMs int
	// Within is the budget. Zero selects 45s for a failure and 90s for provisioning.
	Within time.Duration
}

// Case is one cluster-create scenario. The machine is always deleted afterwards
// and the simulator must report zero VMs with that name.
type Case struct {
	ID    string
	Title string
	Class string
	Note  string

	Image            string
	ClusterName      string
	Subnet           string
	ExtraCategory    bool
	MissingContainer bool
	SeedVM           bool
	Plan             simulator.FaultPlan
	After            string
	Expect           Expect
}

// Cases returns the error-injection catalog. The order is stable.
func Cases() []Case {
	var out []Case
	seq := 0
	add := func(c Case) {
		seq++
		c.ID = fmt.Sprintf("EI-%03d", seq)
		stamp(&c)
		out = append(out, c)
	}

	// Sync HTTP statuses on VM create. 4xx (except the SDK-retried 408, which
	// still ends terminal once the SDK gives up) must fail the machine.
	// 429 and 5xx must be retried and the VM must come up once Prism recovers.
	for _, row := range []struct {
		status int
		group  string
		times  int
		out    string
		within time.Duration
	}{
		{400, "VALIDATION_ERROR", 0, OutcomeFailed, 45 * time.Second},
		{401, "AUTHENTICATION_REQUIRED", 0, OutcomeFailed, 45 * time.Second},
		{403, "FORBIDDEN", 0, OutcomeFailed, 45 * time.Second},
		{404, "ENTITY_NOT_FOUND", 0, OutcomeFailed, 45 * time.Second},
		{405, "METHOD_NOT_ALLOWED", 0, OutcomeFailed, 45 * time.Second},
		{406, "NOT_ACCEPTABLE", 0, OutcomeFailed, 45 * time.Second},
		{408, "REQUEST_TIMEOUT", 0, OutcomeFailed, 45 * time.Second},
		{409, "CONFLICT", 0, OutcomeFailed, 45 * time.Second},
		{412, "PRECONDITION_FAILED", 0, OutcomeFailed, 45 * time.Second},
		{415, "UNSUPPORTED_MEDIA_TYPE", 0, OutcomeFailed, 45 * time.Second},
		{422, "UNPROCESSABLE_ENTITY", 0, OutcomeFailed, 45 * time.Second},
		{428, "PRECONDITION_REQUIRED", 0, OutcomeFailed, 45 * time.Second},
		{429, "RATE_LIMIT_EXCEEDED", 1, OutcomeProvisioned, 90 * time.Second},
		{500, "INTERNAL_ERROR", 1, OutcomeProvisioned, 90 * time.Second},
		{501, "NOT_IMPLEMENTED", 1, OutcomeProvisioned, 90 * time.Second},
		{502, "BAD_GATEWAY", 1, OutcomeProvisioned, 90 * time.Second},
		{503, "SERVICE_UNAVAILABLE", 1, OutcomeProvisioned, 90 * time.Second},
		{504, "GATEWAY_TIMEOUT", 1, OutcomeProvisioned, 90 * time.Second},
	} {
		outcome, reason, vms := row.out, "", 1
		note := "Transient create error. The first call returns the error and the next call for that retry succeeds. Exactly one VM is created."
		if row.out == OutcomeFailed {
			reason, vms = reasonCreate, 0
			note = "Terminal create error. The machine reaches Failed and no VM is left behind."
		}
		if row.status == 408 {
			note = "The v4 SDK retries 408, then CAPX sees an unclassified error and must stop. No VM is created."
		}
		add(Case{
			Title:  fmt.Sprintf("VM create HTTP %d %s", row.status, row.group),
			Class:  "http",
			Note:   note,
			Plan:   httpPlan("POST", pathVMs, "$actions", row.status, row.group, "", row.times),
			Expect: Expect{Outcome: outcome, FailureReason: reason, VMs: vms, Within: row.within},
		})
	}

	for _, row := range []struct {
		group, code, note string
		retry             bool
	}{
		{"ENTITY_NOT_FOUND", "VMM-30100", "Referenced object missing.", false},
		{"VM_ALREADY_EXISTS", "VMM-30101", "Create reports already-exists but no VM is present, so the machine fails closed.", false},
		{"FORBIDDEN", "", "Caller is not allowed.", false},
		{"ACCESS_DENIED", "", "Caller is not allowed.", false},
		{"AUTHORIZATION_ERROR", "", "Caller is not allowed.", false},
		{"AUTHENTICATION_REQUIRED", "", "Credentials are rejected.", false},
		{"UNAUTHORIZED", "", "Credentials are rejected.", false},
		{"VM_INVALID_ARGUMENT", "VMM-30102", "Invalid VM spec. Same request fails again.", false},
		{"INVALID_ARGUMENT", "VMM-30607", "Invalid argument. Same request fails again.", false},
		{"SUBNET_NOT_FOUND_ERROR", "VMM-30604", "Subnet is missing.", false},
		{"IMAGE_NOT_FOUND_ERROR", "VMM-31201", "Image is missing.", false},
		{"INSUFFICIENT_RESOURCES_ERROR", "VMM-30118", "No capacity. Same request fails again.", false},
		{"VM_NIC_ADDRESS_POOL_EXHAUSTED", "VMM-30621", "Address pool is exhausted.", false},
		{"CREATE_VM_ERROR", "VMM-30111", "Create rejected.", false},
		{"UNSUPPORTED_OPERATION", "VMM-10001", "Operation is not supported.", false},
		{"VM_ETAG_MISSING", "VMM-30300", "If-Match is missing. Same call fails again.", false},
		{"RATE_LIMIT_EXCEEDED", "", "Body says rate limited on HTTP 400. The first call fails and the next call succeeds, leaving one VM.", true},
		{"RATE_LIMIT_ERROR", "", "Body says rate limited. The first call fails and the next call succeeds, leaving one VM.", true},
		{"OBJECTS_RATE_LIMIT_ERROR", "", "Body says rate limited. The first call fails and the next call succeeds, leaving one VM.", true},
		{"CLUSTERMGMT_SERVICE_ERROR", "", "Dependency error on HTTP 400. The first call fails and the next call succeeds, leaving one VM.", true},
		{"DISK_INTERNAL_ERROR", "", "Dependency error. The first call fails and the next call succeeds, leaving one VM.", true},
		{"VOLUME_INTERNAL_ERROR", "", "Dependency error. The first call fails and the next call succeeds, leaving one VM.", true},
		{"OBJECTS_SERVICE_UNAVAILABLE_ERROR", "", "Dependency unavailable. The first call fails and the next call succeeds, leaving one VM.", true},
	} {
		times, outcome, reason, vms, within := 0, OutcomeFailed, reasonCreate, 0, 45*time.Second
		if row.retry {
			times, outcome, reason, vms, within = 1, OutcomeProvisioned, "", 1, 90*time.Second
		}
		add(Case{
			Title:  "VM create HTTP 400 " + row.group,
			Class:  "group",
			Note:   row.note,
			Plan:   httpPlan("POST", pathVMs, "$actions", 400, row.group, row.code, times),
			Expect: Expect{Outcome: outcome, FailureReason: reason, VMs: vms, Within: within},
		})
	}

	for _, row := range []struct {
		group, code string
	}{
		{"INTERNAL_ERROR", "VMM-10000"},
		{"VM_INVALID_ARGUMENT", "VMM-30102"},
		{"INSUFFICIENT_RESOURCES_ERROR", "VMM-30118"},
		{"CREATE_VM_ERROR", "VMM-30111"},
		{"IMAGE_NOT_FOUND_ERROR", "VMM-31201"},
		{"NO_SCHEDULABLE_HOST_ERROR", "VMM-34418"},
		{"GUEST_CUSTOMIZATION_ERROR", "VMM-31500"},
		{"UNSUPPORTED_OPERATION", "VMM-30104"},
	} {
		add(Case{
			Title: "CreateVm task fails " + row.group,
			Class: "task",
			Note:  "A terminal Prism task must set failureReason. CAPX currently backs off 30 minutes and retries up to 4 times without reading the error group; this case records that gap.",
			Plan: simulator.FaultPlan{TaskRules: []simulator.TaskFault{{
				Operation: "kVmCreate", ErrorGroup: row.group, Code: row.code,
				Message: row.group + " injected task failure", Times: 0,
			}}},
			Expect: Expect{Outcome: OutcomeFailed, FailureReason: reasonCreate, VMs: 0, Within: 25 * time.Second},
		})
	}
	add(Case{
		Title: "CreateVm task is canceled",
		Class: "task",
		Note:  "A canceled create is terminal. The machine must reach Failed without a second VM.",
		Plan: simulator.FaultPlan{TaskRules: []simulator.TaskFault{{
			Operation: "kVmCreate", ErrorGroup: "CREATE_VM_ERROR", Code: "VMM-30111",
			Message: "task was canceled", Status: "CANCELED",
		}}},
		Expect: Expect{Outcome: OutcomeFailed, FailureReason: reasonCreate, VMs: 0, Within: 25 * time.Second},
	})
	add(Case{
		Title: "CreateVm task fails after the VM is visible",
		Class: "task",
		Note:  "The VM exists when the task fails. CAPX adopts that VM instead of creating another, then powers it on.",
		Plan: simulator.FaultPlan{TaskRules: []simulator.TaskFault{{
			Operation: "kVmCreate", ErrorGroup: "VM_INVALID_ARGUMENT", Code: "VMM-30102",
			Message: "create reported failure after the VM was saved", PublishVM: true, Times: 1,
		}}},
		Expect: Expect{Outcome: OutcomeProvisioned, VMs: 1, Within: 90 * time.Second},
	})

	add(httpCase("power", "Power-on HTTP 403", "POST", pathPowerOn, "", 403, "FORBIDDEN", "", 0,
		OutcomeFailed, reasonPowerOn, 1, 45*time.Second,
		"Power-on is forbidden. The machine fails and delete removes the VM."))
	add(httpCase("power", "Power-on HTTP 400 invalid power state", "POST", pathPowerOn, "", 400, "VM_INVALID_POWER_STATE_ERROR", "VMM-30105", 0,
		OutcomeFailed, reasonPowerOn, 1, 45*time.Second,
		"Invalid power state is terminal. Delete removes the VM."))
	add(httpCase("power", "Power-on HTTP 412 etag mismatch", "POST", pathPowerOn, "", 412, "PRECONDITION_FAILED", "VMM-30301", 0,
		OutcomeFailed, reasonPowerOn, 1, 45*time.Second,
		"A stale If-Match fails the power-on. Delete removes the VM."))
	add(httpCase("power", "Power-on HTTP 409 conflict", "POST", pathPowerOn, "", 409, "CONFLICT", "", 0,
		OutcomeFailed, reasonPowerOn, 1, 45*time.Second,
		"Conflict on power-on is terminal. Delete removes the VM."))
	add(httpCase("power", "Power-on HTTP 429 then success", "POST", pathPowerOn, "", 429, "RATE_LIMIT_EXCEEDED", "", 1,
		OutcomeProvisioned, "", 1, 90*time.Second,
		"Rate limiting on power-on is retried. One VM ends powered on."))
	add(httpCase("power", "Power-on HTTP 500 then success", "POST", pathPowerOn, "", 500, "INTERNAL_ERROR", "", 1,
		OutcomeProvisioned, "", 1, 90*time.Second,
		"A short 500 on power-on is retried."))
	add(httpCase("power", "Power-on HTTP 503 then success", "POST", pathPowerOn, "", 503, "SERVICE_UNAVAILABLE", "", 1,
		OutcomeProvisioned, "", 1, 90*time.Second,
		"Power-on waits out a 503 and finishes."))
	add(Case{
		Title: "Power-on task fails with address pool exhaustion",
		Class: "power",
		Note:  "The power-on task carries VM_NIC_ADDRESS_POOL_EXHAUSTED. The machine must reach PowerOnError and delete must remove the VM.",
		Plan: simulator.FaultPlan{TaskRules: []simulator.TaskFault{{
			Operation: "kVmPowerOn", ErrorGroup: "VM_NIC_ADDRESS_POOL_EXHAUSTED", Code: "VMM-30621",
			Message: "Cannot allocate address. The DHCP pool is exhausted",
		}}},
		Expect: Expect{Outcome: OutcomeFailed, FailureReason: reasonPowerOn, VMs: 1, Within: 25 * time.Second},
	})
	add(Case{
		Title: "Power-on task fails INTERNAL_ERROR",
		Class: "power",
		Note:  "A failed power-on task is terminal. CAPX currently treats the task error as retryable, so this case records that gap.",
		Plan: simulator.FaultPlan{TaskRules: []simulator.TaskFault{{
			Operation: "kVmPowerOn", ErrorGroup: "INTERNAL_ERROR", Code: "VMM-10000",
			Message: "power on failed",
		}}},
		Expect: Expect{Outcome: OutcomeFailed, FailureReason: reasonPowerOn, VMs: 1, Within: 25 * time.Second},
	})

	add(httpCase("lookup", "Custom attributes HTTP 403", "POST", pathAttrs, "", 403, "FORBIDDEN", "", 0,
		OutcomeFailed, reasonCreate, 1, 45*time.Second,
		"Updating the provider id is forbidden. The machine fails and delete removes the VM."))
	add(httpCase("lookup", "Custom attributes HTTP 503 then success", "POST", pathAttrs, "", 503, "SERVICE_UNAVAILABLE", "", 1,
		OutcomeProvisioned, "", 1, 90*time.Second,
		"A short outage while writing custom attributes is retried."))

	add(Case{Title: "Image name does not exist", Class: "lookup", Image: "missing-image", Note: "Image lookup finds nothing. That is a terminal create error and no VM is created.", Expect: Expect{Outcome: OutcomeFailed, FailureReason: reasonCreate, Within: 45 * time.Second}})
	add(Case{Title: "Prism Element cluster name does not exist", Class: "lookup", ClusterName: "missing-pe", Note: "Cluster lookup finds nothing. Terminal, no VM.", Expect: Expect{Outcome: OutcomeFailed, FailureReason: reasonCreate, Within: 45 * time.Second}})
	add(Case{Title: "Subnet name does not exist", Class: "lookup", Subnet: "missing-subnet", Note: "Subnet lookup finds nothing. Terminal, no VM.", Expect: Expect{Outcome: OutcomeFailed, FailureReason: reasonCreate, Within: 45 * time.Second}})
	add(Case{Title: "Data disk storage container does not exist", Class: "lookup", MissingContainer: true, Note: "The data disk names a container Prism does not have. Terminal, no VM.", Expect: Expect{Outcome: OutcomeFailed, FailureReason: reasonCreate, Within: 45 * time.Second}})

	add(httpCase("lookup", "Image list HTTP 404", "GET", pathImages, "", 404, "ENTITY_NOT_FOUND", "", 0, OutcomeFailed, reasonCreate, 0, 45*time.Second, "Image GET is not found. Terminal, no VM."))
	add(httpCase("lookup", "Image list HTTP 503 then success", "GET", pathImages, "", 503, "SERVICE_UNAVAILABLE", "", 1, OutcomeProvisioned, "", 1, 90*time.Second, "Image lookup recovers from a 503."))
	add(httpCase("lookup", "Image list HTTP 429 then success", "GET", pathImages, "", 429, "RATE_LIMIT_EXCEEDED", "", 1, OutcomeProvisioned, "", 1, 90*time.Second, "Image lookup recovers from rate limiting."))
	add(httpCase("lookup", "Cluster list HTTP 403", "GET", pathClusters, "", 403, "FORBIDDEN", "", 0, OutcomeFailed, reasonCreate, 0, 45*time.Second, "Listing Prism Element clusters is forbidden. Terminal, no VM."))
	add(httpCase("lookup", "Cluster list HTTP 500 then success", "GET", pathClusters, "", 500, "INTERNAL_ERROR", "", 1, OutcomeProvisioned, "", 1, 90*time.Second, "Cluster lookup recovers from a 500."))
	add(httpCase("lookup", "Cluster list HTTP 429 then success", "GET", pathClusters, "", 429, "RATE_LIMIT_EXCEEDED", "", 1, OutcomeProvisioned, "", 1, 90*time.Second, "Cluster lookup recovers from rate limiting."))
	add(httpCase("lookup", "Subnet list HTTP 404", "GET", pathSubnets, "", 404, "ENTITY_NOT_FOUND", "", 0, OutcomeFailed, reasonCreate, 0, 45*time.Second, "Subnet lookup is not found. Terminal, no VM."))
	add(httpCase("lookup", "Subnet list HTTP 503 then success", "GET", pathSubnets, "", 503, "SERVICE_UNAVAILABLE", "", 1, OutcomeProvisioned, "", 1, 90*time.Second, "Subnet lookup recovers from a 503."))
	add(httpCase("lookup", "Subnet list HTTP 429 then success", "GET", pathSubnets, "", 429, "RATE_LIMIT_EXCEEDED", "", 1, OutcomeProvisioned, "", 1, 90*time.Second, "Subnet lookup recovers from rate limiting."))

	add(httpCase("category", "Category API HTTP 403", "", pathCategories, "", 403, "FORBIDDEN", "", 0, OutcomeFailed, reasonCreate, 0, 45*time.Second, "Default CAPI categories cannot be read or created. Terminal, no VM."))
	add(httpCase("category", "Category API HTTP 400 invalid", "", pathCategories, "", 400, "INVALID_ARGUMENT", "VMM-30702", 0, OutcomeFailed, reasonCreate, 0, 45*time.Second, "Category API rejects the call as invalid. Terminal, no VM."))
	add(httpCase("category", "Category API HTTP 429 then success", "", pathCategories, "", 429, "RATE_LIMIT_EXCEEDED", "", 1, OutcomeProvisioned, "", 1, 90*time.Second, "Category calls recover from rate limiting."))
	add(httpCase("category", "Category API HTTP 503 then success", "", pathCategories, "", 503, "SERVICE_UNAVAILABLE", "", 1, OutcomeProvisioned, "", 1, 90*time.Second, "Category calls recover from a 503."))
	add(httpCase("category", "Category API HTTP 500 then success", "", pathCategories, "", 500, "INTERNAL_ERROR", "", 1, OutcomeProvisioned, "", 1, 90*time.Second, "Category calls recover from a 500."))
	add(Case{
		Title:         "Machine requests an additional category and the API returns 403",
		Class:         "category",
		Note:          "additionalCategories is part of cluster create. A 403 is terminal and no VM is created.",
		ExtraCategory: true,
		Plan:          httpPlan("", pathCategories, "", 403, "FORBIDDEN", "", 0),
		Expect:        Expect{Outcome: OutcomeFailed, FailureReason: reasonCreate, Within: 45 * time.Second},
	})

	add(httpCase("cluster", "Prism Central version HTTP 401", "GET", pathPC, "", 401, "AUTHENTICATION_REQUIRED", "", 0, OutcomeFailed, reasonCreate, 0, 25*time.Second, "PC version lookup rejects credentials. The machine must stop instead of retrying the same secret."))
	add(httpCase("cluster", "Prism Central version HTTP 503 then success", "GET", pathPC, "", 503, "SERVICE_UNAVAILABLE", "", 1, OutcomeProvisioned, "", 1, 90*time.Second, "PC version lookup recovers from a 503 and the VM is created."))
	add(httpCase("cluster", "Prism Central version HTTP 504 then success", "GET", pathPC, "", 504, "GATEWAY_TIMEOUT", "", 1, OutcomeProvisioned, "", 1, 90*time.Second, "PC version lookup recovers from a gateway timeout."))
	add(Case{
		Title:  "Prism Central 7.6 project API is not implemented",
		Class:  "cluster",
		Note:   "pc.7.6 makes CAPX call project APIs. The simulator answers 501. A missing project API during cluster create must fail the machine rather than retry forever.",
		Plan:   simulator.FaultPlan{PCVersion: "pc.7.6"},
		Expect: Expect{Outcome: OutcomeFailed, FailureReason: reasonCreate, Within: 25 * time.Second},
	})

	add(Case{
		Title: "Create response dropped after Prism accepts the request",
		Class: "idempotency",
		Note:  "The handler records the VM and the Ntnx-Request-Id, then the connection drops. The retry must reuse that request id and leave exactly one VM.",
		Plan: simulator.FaultPlan{Rules: []simulator.HTTPFault{{
			Method: "POST", PathContains: pathVMs, PathExcludes: "$actions", DropAfter: true, Times: 1,
		}}},
		Expect: Expect{Outcome: OutcomeProvisioned, VMs: 1, Within: 90 * time.Second},
	})
	add(Case{
		Title: "Create connection dropped before Prism accepts it",
		Class: "idempotency",
		Note:  "Two transport failures, then a normal create. Exactly one VM.",
		Plan: simulator.FaultPlan{Rules: []simulator.HTTPFault{{
			Method: "POST", PathContains: pathVMs, PathExcludes: "$actions", Drop: true, Times: 2,
		}}},
		Expect: Expect{Outcome: OutcomeProvisioned, VMs: 1, Within: 90 * time.Second},
	})
	add(Case{
		Title: "Create delayed by two seconds",
		Class: "idempotency",
		Note:  "A slow accept still produces one VM.",
		Plan: simulator.FaultPlan{Rules: []simulator.HTTPFault{{
			Method: "POST", PathContains: pathVMs, PathExcludes: "$actions", Delay: 2 * time.Second, Times: 1,
		}}},
		Expect: Expect{Outcome: OutcomeProvisioned, VMs: 1, Within: 90 * time.Second},
	})
	add(Case{
		Title:  "VM with the machine name already exists",
		Class:  "idempotency",
		Note:   "FindVM adopts the existing VM. A second VM must not be created.",
		SeedVM: true,
		Expect: Expect{Outcome: OutcomeProvisioned, VMs: 1, Within: 90 * time.Second},
	})
	zero := 0
	add(Case{
		Title:  "Prism Central is at its VM limit",
		Class:  "idempotency",
		Note:   "Create returns 400 VM_LIMIT_EXCEEDED. The machine fails and the count stays zero.",
		Plan:   simulator.FaultPlan{MaxVMs: &zero},
		Expect: Expect{Outcome: OutcomeFailed, FailureReason: reasonCreate, Within: 45 * time.Second},
	})
	add(httpCase("idempotency", "Single HTTP 503 on create, then success", "POST", pathVMs, "$actions", 503, "SERVICE_UNAVAILABLE", "", 1, OutcomeProvisioned, "", 1, 90*time.Second, "One 503 is retried. The request id keeps the create to a single VM."))
	add(Case{
		Title: "Power-on connection dropped twice, then success",
		Class: "idempotency",
		Note:  "Two dropped power-on calls are transport errors. CAPX retries and the VM powers on. Still one VM.",
		Plan: simulator.FaultPlan{Rules: []simulator.HTTPFault{{
			Method: "POST", PathContains: pathPowerOn, Drop: true, Times: 2,
		}}},
		Expect: Expect{Outcome: OutcomeProvisioned, VMs: 1, Within: 90 * time.Second},
	})

	add(Case{
		Title:  "Subnet IP pool is exhausted",
		Class:  "resource",
		Note:   "Power-on cannot allocate an address. The machine must reach PowerOnError and delete must free the VM.",
		Plan:   simulator.FaultPlan{ExhaustSubnet: "subnet-sim"},
		Expect: Expect{Outcome: OutcomeFailed, FailureReason: reasonPowerOn, VMs: 1, Within: 30 * time.Second},
	})
	add(Case{
		Title: "Malformed JSON on VM create",
		Class: "http",
		Note:  "A body that is not a v4 error is still a 400. The machine fails and no VM is created.",
		Plan: simulator.FaultPlan{Rules: []simulator.HTTPFault{{
			Method: "POST", PathContains: pathVMs, PathExcludes: "$actions", Status: 400, RawBody: "{not-json",
		}}},
		Expect: Expect{Outcome: OutcomeFailed, FailureReason: reasonCreate, Within: 45 * time.Second},
	})
	add(Case{
		Title: "Empty body on VM create HTTP 400",
		Class: "http",
		Note:  "A 400 with no body is terminal.",
		Plan: simulator.FaultPlan{Rules: []simulator.HTTPFault{{
			Method: "POST", PathContains: pathVMs, PathExcludes: "$actions", Status: 400, EmptyBody: true,
		}}},
		Expect: Expect{Outcome: OutcomeFailed, FailureReason: reasonCreate, Within: 45 * time.Second},
	})

	add(Case{
		Title: "Delete VM returns HTTP 503 once, then succeeds", Class: "delete", After: "delete-503",
		Note:   "After a healthy create, the first delete returns 503 and the next delete succeeds. No VM remains.",
		Expect: Expect{Outcome: OutcomeProvisioned, VMs: 1, Within: 90 * time.Second},
	})
	add(Case{
		Title: "Delete VM returns HTTP 500 once, then succeeds", Class: "delete", After: "delete-500",
		Note:   "After a healthy create, the first delete returns 500 and the next delete succeeds. No VM remains.",
		Expect: Expect{Outcome: OutcomeProvisioned, VMs: 1, Within: 90 * time.Second},
	})
	add(Case{
		Title: "Delete VM returns HTTP 429 once, then succeeds", Class: "delete", After: "delete-429",
		Note:   "After a healthy create, the first delete returns 429 and the next delete succeeds. No VM remains.",
		Expect: Expect{Outcome: OutcomeProvisioned, VMs: 1, Within: 90 * time.Second},
	})
	add(Case{
		Title: "VM disappears before delete", Class: "delete", After: "delete-oob",
		Note:   "The VM is removed in Prism before CAPX deletes it. Delete treats that as already gone and drops the finalizer.",
		Expect: Expect{Outcome: OutcomeProvisioned, VMs: 1, Within: 90 * time.Second},
	})
	add(Case{
		Title: "Delete task fails once, then succeeds", Class: "delete", After: "delete-task",
		Note:   "The first delete task fails. CAPX retries the delete and the VM is removed.",
		Expect: Expect{Outcome: OutcomeProvisioned, VMs: 1, Within: 90 * time.Second},
	})

	return out
}

func stamp(c *Case) {
	for i := range c.Plan.Rules {
		if c.Plan.Rules[i].Name == "" {
			c.Plan.Rules[i].Name = c.ID
		}
		if c.Plan.Rules[i].Message == "" && c.Plan.Rules[i].Status != 0 && c.Plan.Rules[i].RawBody == "" && !c.Plan.Rules[i].EmptyBody {
			c.Plan.Rules[i].Message = c.ID + ": " + c.Title
		}
	}
	for i := range c.Plan.TaskRules {
		if c.Plan.TaskRules[i].Name == "" {
			c.Plan.TaskRules[i].Name = c.ID
		}
	}
}

func httpPlan(method, path, exclude string, status int, group, code string, times int) simulator.FaultPlan {
	return simulator.FaultPlan{Rules: []simulator.HTTPFault{{
		Method: method, PathContains: path, PathExcludes: exclude,
		Status: status, ErrorGroup: group, Code: code, Times: times,
	}}}
}

func httpCase(class, title, method, path, exclude string, status int, group, code string, times int, outcome, reason string, vms int, within time.Duration, note string) Case {
	return Case{
		Title: title, Class: class, Note: note,
		Plan:   httpPlan(method, path, exclude, status, group, code, times),
		Expect: Expect{Outcome: outcome, FailureReason: reason, VMs: vms, Within: within},
	}
}

// Select filters the catalog. filter is "all", a class name, or a comma-separated
// list of case ids.
func Select(filter string) ([]Case, error) {
	all := Cases()
	filter = strings.TrimSpace(filter)
	if filter == "" || filter == "all" {
		return all, nil
	}
	want := map[string]struct{}{}
	for _, part := range strings.Split(filter, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			want[part] = struct{}{}
		}
	}
	var out []Case
	for _, c := range all {
		if _, ok := want[c.ID]; ok {
			out = append(out, c)
			delete(want, c.ID)
			continue
		}
		if _, ok := want[c.Class]; ok {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no cases match %q (use all, a class, or EI-001,EI-002)", filter)
	}
	var missing []string
	for id := range want {
		if looksLikeID(id) {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 && len(out) == 0 {
		return nil, fmt.Errorf("unknown cases: %s", strings.Join(missing, ","))
	}
	return out, nil
}

func looksLikeID(s string) bool {
	return strings.HasPrefix(s, "EI-")
}

// Budget returns the wait used for the case outcome.
func (c Case) Budget() time.Duration {
	if c.Expect.Within > 0 {
		return c.Expect.Within
	}
	if c.Expect.Outcome == OutcomeFailed {
		return 45 * time.Second
	}
	return 90 * time.Second
}

// Describe returns a one-line expected-behavior summary.
func (c Case) Describe() string {
	vms := fmt.Sprintf("%d VM(s) at outcome, 0 after delete", c.Expect.VMs)
	if c.Expect.Outcome == OutcomeFailed {
		return fmt.Sprintf("%s: Failed/%s within %s; %s. %s", c.ID, c.Expect.FailureReason, c.Budget(), vms, c.Note)
	}
	return fmt.Sprintf("%s: Provisioned within %s; %s. %s", c.ID, c.Budget(), vms, c.Note)
}
