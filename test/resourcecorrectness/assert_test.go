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

package resourcecorrectness

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAssertNoDuplicatesByName(t *testing.T) {
	ok := AssertNoDuplicatesByName([]VMInfo{{ExtID: "1", Name: "a"}, {ExtID: "2", Name: "b"}})
	require.True(t, ok.OK())

	bad := AssertNoDuplicatesByName([]VMInfo{{ExtID: "1", Name: "a"}, {ExtID: "2", Name: "a"}})
	require.False(t, bad.OK())
	require.Equal(t, KindDuplicateByName, bad.Violations[0].Kind)
}

func TestAssertNoOrphans(t *testing.T) {
	require.True(t, AssertNoOrphans(nil, nil).OK())
	require.False(t, AssertNoOrphans([]VMInfo{{ExtID: "1", Name: "x"}}, nil).OK())

	allowed := map[string]struct{}{"keep": {}}
	require.True(t, AssertNoOrphans([]VMInfo{{ExtID: "1", Name: "keep"}}, allowed).OK())
	require.False(t, AssertNoOrphans([]VMInfo{{ExtID: "1", Name: "orphan"}}, allowed).OK())
}

func TestAssertVMCount(t *testing.T) {
	require.True(t, AssertVMCount(nil, 0).OK())
	require.False(t, AssertVMCount([]VMInfo{{ExtID: "1"}}, 0).OK())
	require.Equal(t, KindUnexpectedVMCount, AssertVMCount([]VMInfo{{ExtID: "1"}}, 2).Violations[0].Kind)
}

func TestAssertBijection(t *testing.T) {
	bindings := []Binding{{
		MachineName: "m1", NutanixMachineName: "m1",
		VMUUID: "u1", ProviderID: "nutanix://u1", Ready: true,
	}}
	vms := []VMInfo{{ExtID: "u1", Name: "m1"}}
	require.True(t, AssertBijection(bindings, vms).OK())

	require.False(t, AssertBijection(bindings, nil).OK())

	dupBind := []Binding{
		{MachineName: "m1", VMUUID: "u1", ProviderID: "nutanix://u1"},
		{MachineName: "m2", VMUUID: "u1", ProviderID: "nutanix://u1"},
	}
	require.False(t, AssertBijection(dupBind, []VMInfo{{ExtID: "u1", Name: "m1"}}).OK())

	// Extra VM not referenced by any binding is an orphan.
	extra := AssertBijection(bindings, []VMInfo{
		{ExtID: "u1", Name: "m1"},
		{ExtID: "u2", Name: "stray"},
	})
	require.False(t, extra.OK())
	require.Equal(t, KindOrphanVM, extra.Violations[0].Kind)

	// ProviderID mismatch.
	badPID := AssertBijection([]Binding{{
		MachineName: "m1", VMUUID: "u1", ProviderID: "nutanix://other",
	}}, []VMInfo{{ExtID: "u1", Name: "m1"}})
	require.False(t, badPID.OK())
	require.Equal(t, KindProviderIDMismatch, badPID.Violations[0].Kind)

	// Name mismatch on bound UUID.
	badName := AssertBijection([]Binding{{
		MachineName: "m1", NutanixMachineName: "nm1", VMUUID: "u1", ProviderID: "nutanix://u1",
	}}, []VMInfo{{ExtID: "u1", Name: "other"}})
	require.False(t, badName.OK())
	require.Equal(t, KindBijectionBreak, badName.Violations[0].Kind)

	// Pending binding (no UUID yet) may own a same-named VM.
	pending := AssertBijection([]Binding{{
		MachineName: "m1", NutanixMachineName: "nm1",
	}}, []VMInfo{{ExtID: "u1", Name: "m1"}})
	require.True(t, pending.OK())
}

func TestMergeResults(t *testing.T) {
	a := Result{Violations: []Violation{{Kind: KindOrphanVM, Message: "a"}}}
	b := Result{Violations: []Violation{{Kind: KindDuplicateByName, Message: "b"}}}
	m := MergeResults(a, b)
	require.Len(t, m.Violations, 2)
	require.True(t, m.HasResourceViolation())
}
