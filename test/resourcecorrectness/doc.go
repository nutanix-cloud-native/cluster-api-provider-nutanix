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

// Package resourcecorrectness asserts Machine ↔ NutanixMachine ↔ Prism VM
// ownership invariants and dumps actionable evidence when they are violated.
//
// Expected association:
//   - CAPI Machine.InfrastructureRef → NutanixMachine
//   - NutanixMachine.status.vmUUID and spec.providerID (nutanix://<uuid>) → Prism VM
//   - At most one Prism VM per machine name; UUIDs are unique across machines
//   - After successful delete/GC, no Prism VMs remain for the campaign cluster
package resourcecorrectness
