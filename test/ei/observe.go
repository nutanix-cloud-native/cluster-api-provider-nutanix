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

package ei

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
)

// observation is one poll of the machine and the simulator.
type observation struct {
	failureReason  string
	failureMessage string
	phase          string
	providerID     string
	failureCount   string
	retryAfter     string
	vmCount        int
	addresses      int
	ready          bool
}

func (o observation) key() string {
	return fmt.Sprintf("%s|%s|%s|%s|%d|%d", o.failureReason, o.failureCount, o.retryAfter, o.phase, o.vmCount, o.addresses)
}

func (o observation) String() string {
	return fmt.Sprintf("phase=%s failureReason=%q failureCount=%s retryAfter=%s vms=%d addresses=%d ready=%v providerID=%s message=%s",
		o.phase, o.failureReason, o.failureCount, o.retryAfter, o.vmCount, o.addresses, o.ready, o.providerID, o.failureMessage)
}

func readObservation(ctx context.Context, c client.Client, sim *simClient, name string) (observation, error) {
	var o observation
	nm := &infrav1.NutanixMachine{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, nm); err != nil {
		return o, err
	}
	o.failureReason = ptr.Deref(nm.Status.FailureReason, "")
	o.failureMessage = ptr.Deref(nm.Status.FailureMessage, "")
	o.ready = nm.Status.Ready
	o.addresses = len(nm.Status.Addresses)
	if nm.Annotations != nil {
		o.failureCount = nm.Annotations[annFailureCount]
		o.retryAfter = nm.Annotations[annRetryAfter]
	}
	m := &clusterv1.Machine{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, m); err != nil {
		return o, err
	}
	o.phase = m.Status.Phase
	o.providerID = m.Spec.ProviderID
	n, err := sim.vmsNamed(name)
	if err != nil {
		return o, err
	}
	o.vmCount = n
	return o, nil
}

func waitCluster(ctx context.Context, c client.Client) error {
	deadline := time.Now().Add(2 * time.Minute)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		nc := &infrav1.NutanixCluster{}
		err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: clusterNow()}, nc)
		cl := &clusterv1.Cluster{}
		err2 := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: clusterNow()}, cl)
		ready := err == nil && err2 == nil && nc.Status.Ready &&
			cl.Status.Initialization.InfrastructureProvisioned != nil &&
			*cl.Status.Initialization.InfrastructureProvisioned
		if ready {
			fmt.Println("ei: cluster infrastructure ready")
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for cluster readiness (nutanix=%v capi=%v)", err, err2)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func matches(tc Case, o observation) bool {
	switch tc.Expect.Outcome {
	case OutcomeProvisioned:
		return o.failureReason == "" &&
			o.phase == string(clusterv1.MachinePhaseProvisioned) &&
			o.providerID != "" &&
			o.vmCount == tc.Expect.VMs &&
			o.addresses > 0
	case OutcomeFailed:
		if o.failureReason == "" || o.vmCount != tc.Expect.VMs {
			return false
		}
		return tc.Expect.FailureReason == "" || o.failureReason == tc.Expect.FailureReason
	default:
		return false
	}
}

// wrongSettle reports why a stable observation cannot reach the expected outcome.
// An empty string means "keep waiting".
func wrongSettle(tc Case, o observation, stableFor time.Duration) string {
	if tc.Expect.Outcome == OutcomeProvisioned && o.failureReason != "" {
		return "failureReason was set: " + o.failureReason + ": " + o.failureMessage
	}
	if stableFor < 8*time.Second || tc.Expect.Outcome != OutcomeFailed || o.failureReason != "" {
		if stableFor >= 8*time.Second && o.failureReason != "" && tc.Expect.FailureReason != "" && o.failureReason != tc.Expect.FailureReason {
			return fmt.Sprintf("failureReason is %s, expected %s", o.failureReason, tc.Expect.FailureReason)
		}
		return ""
	}
	if o.failureCount != "" || o.retryAfter != "" {
		return fmt.Sprintf("create backoff is armed (failureCount=%s retryAfter=%s) and failureReason is empty. %s", o.failureCount, o.retryAfter, tc.Note)
	}
	if tc.Expect.VMs > 0 && o.vmCount >= tc.Expect.VMs {
		return "the VM exists but failureReason is still empty. " + tc.Note
	}
	return ""
}

func waitOutcome(ctx context.Context, c client.Client, sim *simClient, name string, tc Case) (observation, error) {
	deadline := time.Now().Add(tc.Budget())
	var last observation
	var key string
	var since time.Time
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		o, err := readObservation(ctx, c, sim, name)
		if err != nil {
			if time.Now().After(deadline) {
				return last, fmt.Errorf("timed out reading machine: %w", err)
			}
		} else {
			last = o
			if matches(tc, o) {
				return o, nil
			}
			if o.key() != key {
				key, since = o.key(), time.Now()
			}
			if why := wrongSettle(tc, o, time.Since(since)); why != "" {
				return o, fmt.Errorf("%s", why)
			}
			if time.Now().After(deadline) {
				return o, fmt.Errorf("timed out after %s waiting for %s", tc.Budget(), tc.Expect.Outcome)
			}
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-tick.C:
		}
	}
}

func waitGone(ctx context.Context, c client.Client, sim *simClient, name string) error {
	deadline := time.Now().Add(90 * time.Second)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	var last string
	for {
		nmErr := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &infrav1.NutanixMachine{})
		n, vmErr := sim.vmsNamed(name)
		gone := apierrors.IsNotFound(nmErr) && vmErr == nil && n == 0
		last = fmt.Sprintf("nutanixMachineGone=%v vms=%d vmErr=%v", apierrors.IsNotFound(nmErr), n, vmErr)
		if gone {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out deleting %s (%s)", name, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}
