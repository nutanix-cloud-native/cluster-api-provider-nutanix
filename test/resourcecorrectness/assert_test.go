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
}
