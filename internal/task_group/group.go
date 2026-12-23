package task_group

import (
	"context"
	"sync"

	"github.com/sirupsen/logrus"
)

type OnCompletionFunc func(ctx context.Context, groupID string, payloads ...any)
type TaskGroupCoordinator struct {
	name string
	mu   sync.Mutex

	groupPayloads map[string][]any
	groupStates   map[string]groupState
	onCompletion  OnCompletionFunc
}

type groupState struct {
	pending    int
	hasSuccess bool
	hasFailure bool
}

func NewTaskGroupCoordinator(name string, f OnCompletionFunc) *TaskGroupCoordinator {
	return &TaskGroupCoordinator{
		name:          name,
		groupPayloads: map[string][]any{},
		groupStates:   map[string]groupState{},
		onCompletion:  f,
	}
}

// payload可为nil
func (tgc *TaskGroupCoordinator) AddTask(groupID string, payload any) {
	tgc.mu.Lock()
	defer tgc.mu.Unlock()
	state := tgc.groupStates[groupID]
	state.pending++
	tgc.groupStates[groupID] = state
	logrus.Debugf("AddTask:%s ,count=%+v", groupID, state)
	if payload == nil {
		return
	}
	tgc.groupPayloads[groupID] = append(tgc.groupPayloads[groupID], payload)
}

func (tgc *TaskGroupCoordinator) AppendPayload(groupID string, payload any) {
	if payload == nil {
		return
	}
	tgc.mu.Lock()
	defer tgc.mu.Unlock()
	tgc.groupPayloads[groupID] = append(tgc.groupPayloads[groupID], payload)
}

type skipOnFailurePayload interface {
	SkipOnGroupFailure() bool
}

func filterPayloadsOnFailure(payloads []any) []any {
	out := make([]any, 0, len(payloads))
	for _, p := range payloads {
		if s, ok := p.(skipOnFailurePayload); ok && s.SkipOnGroupFailure() {
			continue
		}
		out = append(out, p)
	}
	return out
}

func (tgc *TaskGroupCoordinator) Done(ctx context.Context, groupID string, success bool) {
	tgc.complete(ctx, groupID, true, success)
}

// ReleaseHolder decrements pending without recording either a success or a
// failure. Used by holder tasks (such as directory-listing parents that spawned
// child transfer tasks, or DownloadTask.transferThen) so only real file
// transfers decide hasSuccess and hasFailure.
func (tgc *TaskGroupCoordinator) ReleaseHolder(ctx context.Context, groupID string) {
	tgc.complete(ctx, groupID, false, false)
}

func (tgc *TaskGroupCoordinator) complete(ctx context.Context, groupID string, recordOutcome, success bool) {
	tgc.mu.Lock()
	defer tgc.mu.Unlock()
	state, ok := tgc.groupStates[groupID]
	if !ok || state.pending == 0 {
		return
	}
	if recordOutcome {
		if success {
			state.hasSuccess = true
		} else {
			state.hasFailure = true
		}
	}
	logrus.Debugf("Done:%s ,state=%+v", groupID, state)
	if state.pending == 1 {
		payloads := tgc.groupPayloads[groupID]
		delete(tgc.groupStates, groupID)
		delete(tgc.groupPayloads, groupID)
		if tgc.onCompletion != nil && state.hasSuccess {
			if state.hasFailure {
				payloads = filterPayloadsOnFailure(payloads)
			}
			logrus.Debugf("OnCompletion:%s", groupID)
			tgc.mu.Unlock()
			tgc.onCompletion(ctx, groupID, payloads...)
			tgc.mu.Lock()
		}
		return
	}
	state.pending--
	tgc.groupStates[groupID] = state
}
