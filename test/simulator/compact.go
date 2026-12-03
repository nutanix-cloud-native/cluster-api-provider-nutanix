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

package simulator

// CompactResult is what POST /-/admin/compact did. Live VMs, categories,
// protection policies, and recovery plans are not removed. Only finished
// tasks and request-id records whose objects are already gone are dropped,
// and the maps are rebuilt so a long run does not keep the old backing store.
type CompactResult struct {
	TasksBefore   int `json:"tasksBefore"`
	TasksAfter    int `json:"tasksAfter"`
	CreatesBefore int `json:"createsBefore"`
	CreatesAfter  int `json:"createsAfter"`
	PostsBefore   int `json:"postsBefore"`
	PostsAfter    int `json:"postsAfter"`
	VMs           int `json:"vms"`
	Categories    int `json:"categories"`
	Policies      int `json:"protectionPolicies"`
	RecoveryPlans int `json:"recoveryPlans"`
}

// Compact drops simulator history that can no longer affect idempotency:
// completed tasks whose VM is gone, and request ids for deleted objects.
// In-flight tasks and live objects stay. Rebuilding the maps is the defrag.
func (s *Simulator) Compact() CompactResult {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()

	out := CompactResult{
		TasksBefore:   len(s.store.tasks),
		CreatesBefore: len(s.store.creates),
		PostsBefore:   len(s.store.posts),
		VMs:           len(s.store.vms),
		Categories:    len(s.store.categories),
		Policies:      len(s.store.protectionPolicies),
		RecoveryPlans: len(s.store.recoveryPlans),
	}

	liveVM := make(map[string]struct{}, len(s.store.vms))
	for id := range s.store.vms {
		liveVM[id] = struct{}{}
	}

	tasks := make(map[string]*taskRecord, len(s.store.tasks))
	for id, rec := range s.store.tasks {
		if rec.task.CompletedTime == nil || taskTouchesLiveVM(rec, liveVM) {
			tasks[id] = rec
		}
	}

	creates := make(map[string]*createAttempt, len(s.store.creates))
	byTask := make(map[string]string, len(s.store.createByTask))
	for id, attempt := range s.store.creates {
		_, vmLive := liveVM[attempt.vmExtID]
		task, taskKept := tasks[attempt.taskExtID]
		inFlight := taskKept && task.task.CompletedTime == nil
		if vmLive || inFlight {
			creates[id] = attempt
			byTask[attempt.taskExtID] = id
		}
	}

	posts := make(map[string]savedPost, len(s.store.posts))
	for id, post := range s.store.posts {
		if s.postAlive(post) {
			posts[id] = post
		}
	}

	s.store.tasks = tasks
	s.store.creates = creates
	s.store.createByTask = byTask
	s.store.posts = posts

	out.TasksAfter = len(tasks)
	out.CreatesAfter = len(creates)
	out.PostsAfter = len(posts)
	return out
}

func taskTouchesLiveVM(rec *taskRecord, live map[string]struct{}) bool {
	if rec == nil || rec.task == nil {
		return false
	}
	for _, ref := range rec.task.EntitiesAffected {
		if ref.ExtId == nil {
			continue
		}
		if _, ok := live[*ref.ExtId]; ok {
			return true
		}
	}
	return false
}

func (s *Simulator) postAlive(post savedPost) bool {
	switch post.kind {
	case "category":
		_, ok := s.store.categories[post.extID]
		return ok
	case "protection-policy":
		_, ok := s.store.protectionPolicies[post.extID]
		return ok
	case "recovery-plan":
		_, ok := s.store.recoveryPlans[post.extID]
		return ok
	default:
		return false
	}
}
