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
	"fmt"
	"testing"
	"time"
)

func TestCatalog(t *testing.T) {
	cases := Cases()
	if len(cases) != 100 {
		t.Fatalf("catalog has %d cases, want 100", len(cases))
	}
	if AliasedGroups == "" {
		t.Fatal("aliased error groups must be documented")
	}
	seen := map[string]struct{}{}
	classes := map[string]int{}
	for i, c := range cases {
		want := fmt.Sprintf("EI-%03d", i+1)
		if c.ID != want {
			t.Fatalf("case %d id %s, want %s", i, c.ID, want)
		}
		if _, ok := seen[c.ID]; ok {
			t.Fatalf("duplicate %s", c.ID)
		}
		seen[c.ID] = struct{}{}
		if c.Title == "" || c.Class == "" || c.Note == "" {
			t.Fatalf("%s missing title, class or note", c.ID)
		}
		if c.Expect.Outcome != OutcomeProvisioned && c.Expect.Outcome != OutcomeFailed {
			t.Fatalf("%s outcome %q", c.ID, c.Expect.Outcome)
		}
		if c.Expect.Outcome == OutcomeFailed && c.Expect.FailureReason == "" {
			t.Fatalf("%s failed outcome needs a failure reason", c.ID)
		}
		if c.Budget() < time.Second {
			t.Fatalf("%s budget too small", c.ID)
		}
		if c.Describe() == "" {
			t.Fatalf("%s has an empty description", c.ID)
		}
		classes[c.Class]++
		if c.Expect.Outcome == OutcomeProvisioned && len(c.Plan.Rules) == 1 {
			rule := c.Plan.Rules[0]
			if rule.Status == 429 || rule.Status >= 500 {
				if rule.Times != 1 || rule.Drop || rule.DropAfter {
					t.Fatalf("%s transient fault must fail exactly one call so the next retry succeeds", c.ID)
				}
			}
		}
	}
	for _, class := range []string{"http", "group", "task", "power", "lookup", "category", "cluster", "idempotency", "delete", "resource"} {
		if classes[class] == 0 {
			t.Fatalf("class %s has no cases", class)
		}
	}
	selected, err := Select("EI-001,task")
	if err != nil {
		t.Fatal(err)
	}
	if selected[0].ID != "EI-001" {
		t.Fatalf("filter order: %s", selected[0].ID)
	}
	var matched int
	for _, c := range selected {
		if c.Class == "task" || c.ID == "EI-001" {
			matched++
		}
	}
	if matched != 1+classes["task"] {
		t.Fatalf("filter EI-001,task = %d, want %d", matched, 1+classes["task"])
	}
	if _, err := Select("no-such-class"); err == nil {
		t.Fatal("unknown filter must fail")
	}
}
