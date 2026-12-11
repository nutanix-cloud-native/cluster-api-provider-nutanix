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

package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
)

func TestLedgerFirstSeenAndExpiry(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := NewLedger(func() time.Time { return now }, time.Minute)

	require.False(t, l.Seen("a"))
	require.True(t, l.First("a"))
	require.False(t, l.First("a"))
	require.True(t, l.Seen("a"))
	require.True(t, l.First("b"))

	now = now.Add(time.Minute)
	require.False(t, l.Seen("a"), "entry expires after the TTL")
	require.True(t, l.First("a"))
}

func TestLedgerSweepsExpiredEntries(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := NewLedger(func() time.Time { return now }, time.Minute)
	for _, k := range []string{"a", "b", "c"} {
		l.Mark(k)
	}
	require.Equal(t, 3, l.Len())

	now = now.Add(2 * time.Minute)
	l.Mark("d")
	require.Equal(t, 1, l.Len())
}

func TestLedgerRememberKeepsFirstValue(t *testing.T) {
	l := NewLedger(nil, 0)
	v, first := l.Remember("k", "one")
	require.True(t, first)
	require.Equal(t, "one", v)
	v, first = l.Remember("k", "two")
	require.False(t, first)
	require.Equal(t, "one", v)
}

func TestNilLedgerNeverDropsSamples(t *testing.T) {
	var l *Ledger
	require.True(t, l.First("a"))
	require.True(t, l.First("a"))
	require.False(t, l.Seen("a"))
	require.Equal(t, 0, l.Len())
}

func TestObjectKeyIncludesUID(t *testing.T) {
	a := &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "m", UID: types.UID("1")}}
	b := a.DeepCopy()
	b.UID = "2"
	require.NotEqual(t, ObjectKey(a), ObjectKey(b))
	require.Equal(t, "", ObjectKey(nil))
}

func TestStampFromStaleCopyReusesFirstStamp(t *testing.T) {
	SwapForTest(t, prometheus.NewRegistry())
	machine := &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "m", UID: "u"}}
	stale := machine.DeepCopy()
	first := time.Date(2026, 12, 8, 17, 15, 34, 0, time.UTC)

	StampVMCreateStartedAt(machine, first)
	// The next reconcile reads the copy from before the stamp was persisted.
	StampVMCreateStartedAt(stale, first.Add(2*time.Second))

	require.Equal(t, "2026-12-08T17:15:34Z", stale.Annotations[VMCreateStartedAtAnnotation])
}
