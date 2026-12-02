package task_group

import (
	"context"
	"testing"
)

// An OnDone payload runs once, when the last transfer of the group is over,
// and not before. The group here is held by its first task, as a download that
// is still queueing its transfers holds it.
func TestOnDoneRunsOnceTheGroupIsOver(t *testing.T) {
	c := NewTaskGroupCoordinator("test", HookAndRemove)
	ctx := context.Background()
	group := "/nowhere/target"
	calls := 0
	c.AddTask(group, OnDone(func(context.Context) { calls++ }))
	c.AddTask(group, nil)
	c.AddTask(group, nil)
	c.Done(ctx, group, true)
	c.Done(ctx, group, false)
	if calls != 0 {
		t.Fatalf("OnDone ran %d times before the group was over", calls)
	}
	c.Done(ctx, group, false)
	if calls != 1 {
		t.Fatalf("OnDone ran %d times once the group was over, want 1", calls)
	}
}

// A group where nothing succeeded has nothing to tell.
func TestOnDoneDoesNotRunWhenNoTransferSucceeded(t *testing.T) {
	c := NewTaskGroupCoordinator("test", HookAndRemove)
	ctx := context.Background()
	group := "/nowhere/failed"
	calls := 0
	c.AddTask(group, OnDone(func(context.Context) { calls++ }))
	c.AddTask(group, nil)
	c.Done(ctx, group, false)
	c.Done(ctx, group, false)
	if calls != 0 {
		t.Fatalf("OnDone ran %d times for a group with no success", calls)
	}
}
