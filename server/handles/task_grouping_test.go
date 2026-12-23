package handles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/task"
	"github.com/OpenListTeam/tache"
	"github.com/gin-gonic/gin"
)

type stubHandleTask struct {
	task.TaskExtension
	name  string
	runFn func(*stubHandleTask) error
}

func (s *stubHandleTask) GetName() string   { return s.name }
func (s *stubHandleTask) GetStatus() string { return "running" }
func (s *stubHandleTask) Run() error {
	s.MarkRunStart()
	defer s.MarkRunEnd()
	if s.runFn != nil {
		return s.runFn(s)
	}
	return nil
}

type stubHookedTask struct {
	task.TaskExtension
	name       string
	runFn      func(*stubHookedTask) error
	onFailedFn func(*stubHookedTask)
}

func (s *stubHookedTask) GetName() string   { return s.name }
func (s *stubHookedTask) GetStatus() string { return "running" }
func (s *stubHookedTask) Run() error {
	s.MarkRunStart()
	defer s.MarkRunEnd()
	if s.runFn != nil {
		return s.runFn(s)
	}
	return nil
}
func (s *stubHookedTask) OnFailed() {
	if s.onFailedFn != nil {
		s.onFailedFn(s)
	}
}

func TestTaskRouteNilCreatorDoesNotPanicAndExposesGroupAndRestartSome(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevConf := conf.Conf
	conf.Conf = conf.DefaultConfig(t.TempDir())
	conf.Conf.Tasks.AllowRetryCanceled = false
	t.Cleanup(func() { conf.Conf = prevConf })

	mgr := tache.NewManager[*stubHandleTask](tache.WithWorks(2))

	// Task with Creator == nil must never panic for non-admin requests.
	nilCreatorTask := &stubHandleTask{name: "orphan-task"}
	nilCreatorTask.SetState(tache.StateFailed)
	mgr.Add(nilCreatorTask)

	// User-owned task with TaskGroup + CreatedAt.
	owner := &model.User{ID: 42, Username: "alice", Role: model.GENERAL}
	created := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	startedAttempt1 := make(chan struct{})
	var attempts atomic.Int32
	userTask := &stubHandleTask{
		TaskExtension: task.TaskExtension{
			Creator:   owner,
			Group:     &task.TaskGroup{ID: "grp-1", Name: "Album", Root: "/src/Album"},
			CreatedAt: &created,
		},
		name: "copy [/src](Album/a.jpg) to [/dst](/)",
		runFn: func(s *stubHandleTask) error {
			n := attempts.Add(1)
			if n == 1 {
				close(startedAttempt1)
				<-s.Ctx().Done()
				return s.Ctx().Err()
			}
			return nil
		},
	}
	mgr.Add(userTask)

	select {
	case <-startedAttempt1:
	case <-time.After(2 * time.Second):
		t.Fatal("userTask attempt 1 did not start")
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		ctx := context.WithValue(c.Request.Context(), conf.UserKey, owner)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	taskRoute(r.Group("/task"), mgr)

	// 1) Non-admin endpoints must not panic on nilCreatorTask and must expose group/created_at on userTask.
	for _, ep := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/task/undone", ""},
		{http.MethodGet, "/task/done", ""},
		{http.MethodPost, "/task/info?tid=" + nilCreatorTask.GetID(), ""},
		{http.MethodPost, "/task/cancel?tid=" + nilCreatorTask.GetID(), ""},
		{http.MethodPost, "/task/delete?tid=" + nilCreatorTask.GetID(), ""},
		{http.MethodPost, "/task/retry?tid=" + nilCreatorTask.GetID(), ""},
		{http.MethodPost, "/task/cancel_some", `["` + nilCreatorTask.GetID() + `"]`},
		{http.MethodPost, "/task/delete_some", `["` + nilCreatorTask.GetID() + `"]`},
		{http.MethodPost, "/task/retry_some", `["` + nilCreatorTask.GetID() + `"]`},
		{http.MethodPost, "/task/clear_done", ""},
		{http.MethodPost, "/task/clear_succeeded", ""},
		{http.MethodPost, "/task/retry_failed", ""},
	} {
		req := httptest.NewRequest(ep.method, ep.path, bytes.NewBufferString(ep.body))
		if ep.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s HTTP status = %d, body = %s", ep.method, ep.path, w.Code, w.Body.String())
		}
	}

	// Verify /task/info returns group_id, group_name, group_root, created_at for userTask.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/task/info?tid="+userTask.GetID(), nil))
	var infoResp struct {
		Code int      `json:"code"`
		Data TaskInfo `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &infoResp); err != nil {
		t.Fatalf("decode info resp: %v (%s)", err, w.Body.String())
	}
	if infoResp.Data.GroupID != "grp-1" || infoResp.Data.GroupName != "Album" || infoResp.Data.GroupRoot != "/src/Album" || infoResp.Data.CreatedAt == nil {
		t.Fatalf("TaskInfo missing grouping/created_at fields: %+v", infoResp.Data)
	}

	// 2) POST /task/restart_some atomically cancels the stuck running task, resets its ctx
	// even with AllowRetryCanceled=false, and retries it to StateSucceeded.
	body, _ := json.Marshal([]string{userTask.GetID(), nilCreatorTask.GetID()})
	req := httptest.NewRequest(http.MethodPost, "/task/restart_some", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var restartResp struct {
		Code int               `json:"code"`
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &restartResp); err != nil {
		t.Fatalf("decode restart_some resp: %v (%s)", err, w.Body.String())
	}
	if restartResp.Code != 200 {
		t.Fatalf("restart_some code = %d, want 200 (%s)", restartResp.Code, w.Body.String())
	}
	if restartResp.Data[userTask.GetID()] != "" {
		t.Fatalf("restart_some failed for owned task: %v", restartResp.Data)
	}
	if restartResp.Data[nilCreatorTask.GetID()] != "task not found" {
		t.Fatalf("expected non-owned nil-creator task to be rejected, got %v", restartResp.Data)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if userTask.GetState() == tache.StateSucceeded {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if userTask.GetState() != tache.StateSucceeded || attempts.Load() < 2 {
		t.Fatalf("after restart_some: state=%v attempts=%d, want StateSucceeded & attempts>=2", userTask.GetState(), attempts.Load())
	}
}

func TestParseUploadBatchGroupSanitizesHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPut, "/api/fs/put", nil)
	req.Header.Set("File-Batch-Id", url.PathEscape("batch-123\r\n"))
	req.Header.Set("File-Batch-Name", url.PathEscape("我的合集\x00测试"))
	req.Header.Set("File-Batch-Root", url.PathEscape("/local/dir"))
	c.Request = req

	g := parseUploadBatchGroup(c)
	if g == nil {
		t.Fatal("expected parsed TaskGroup")
	}
	if g.ID != "batch-123" || g.Name != "我的合集测试" || g.Root != "/local/dir" {
		t.Fatalf("parsed group = %+v", g)
	}

	// Missing File-Batch-Id yields nil.
	c2, _ := gin.CreateTestContext(httptest.NewRecorder())
	c2.Request = httptest.NewRequest(http.MethodPut, "/api/fs/put", nil)
	c2.Request.Header.Set("File-Batch-Name", "ignored-without-id")
	if parseUploadBatchGroup(c2) != nil {
		t.Fatal("expected nil TaskGroup without File-Batch-Id")
	}
}

func TestTaskRestartSomeWaitsForSlowOnFailedHookWithoutOverlap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevConf := conf.Conf
	conf.Conf = conf.DefaultConfig(t.TempDir())
	conf.Conf.Tasks.AllowRetryCanceled = false
	t.Cleanup(func() { conf.Conf = prevConf })

	mgr := tache.NewManager[*stubHookedTask](tache.WithWorks(2))
	owner := &model.User{ID: 7, Username: "bob", Role: model.GENERAL}

	started1 := make(chan struct{})
	var attempts atomic.Int32
	var onFailedFinished atomic.Bool
	var sawRestartingInOnFailed atomic.Bool
	var overlapDetected atomic.Bool

	tsk := &stubHookedTask{
		TaskExtension: task.TaskExtension{Creator: owner},
		name:          "slow-onfailed-task",
		runFn: func(s *stubHookedTask) error {
			n := attempts.Add(1)
			if n == 1 {
				close(started1)
				<-s.Ctx().Done()
				return s.Ctx().Err()
			}
			// Attempt 2 must NOT begin until attempt 1's OnFailed hook has completed.
			if !onFailedFinished.Load() {
				overlapDetected.Store(true)
			}
			return nil
		},
		onFailedFn: func(s *stubHookedTask) {
			if s.IsRestarting() {
				sawRestartingInOnFailed.Store(true)
			}
			time.Sleep(80 * time.Millisecond)
			onFailedFinished.Store(true)
		},
	}
	mgr.Add(tsk)

	select {
	case <-started1:
	case <-time.After(2 * time.Second):
		t.Fatal("attempt 1 did not start")
	}

	errs := restartTasksBatch(context.Background(), mgr, []*stubHookedTask{tsk})
	if len(errs) != 0 {
		t.Fatalf("restartTasksBatch errors = %v, want empty", errs)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if tsk.GetState() == tache.StateSucceeded {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if overlapDetected.Load() {
		t.Fatal("attempt 2 started before attempt 1's OnFailed hook completed")
	}
	if !sawRestartingInOnFailed.Load() {
		t.Fatal("expected IsRestarting()==true inside OnFailed during restart_some")
	}
	if tsk.GetState() != tache.StateSucceeded || attempts.Load() < 2 {
		t.Fatalf("final state=%v attempts=%d, want StateSucceeded & attempts>=2", tsk.GetState(), attempts.Load())
	}
}

type stubUnrestartableTask struct {
	stubHandleTask
}

func (s *stubUnrestartableTask) CanRestart() error {
	return errors.New("stream cannot be restarted")
}

func TestCanRestartBlocksRetryAndRestartSome(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mgr := tache.NewManager[*stubUnrestartableTask](tache.WithWorks(1))
	owner := &model.User{ID: 77, Username: "bob", Role: model.GENERAL}
	var attempts atomic.Int32
	tsk := &stubUnrestartableTask{
		stubHandleTask: stubHandleTask{
			TaskExtension: task.TaskExtension{Creator: owner},
			name:          "upload-once",
			runFn: func(_ *stubHandleTask) error {
				attempts.Add(1)
				return nil
			},
		},
	}
	tsk.SetState(tache.StateFailed)
	mgr.Add(tsk)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		ctx := context.WithValue(c.Request.Context(), conf.UserKey, owner)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	taskRoute(r.Group("/task"), mgr)

	// /retry must reject with 400.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/task/retry?tid="+tsk.GetID(), nil))
	var singleResp struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &singleResp); err != nil {
		t.Fatalf("decode /retry: %v (%s)", err, w.Body.String())
	}
	if singleResp.Code != 400 {
		t.Fatalf("/retry code = %d, want 400 (%s)", singleResp.Code, w.Body.String())
	}

	// /retry_some and /restart_some must report per-task error and never rerun.
	for _, ep := range []string{"/task/retry_some", "/task/restart_some"} {
		body, _ := json.Marshal([]string{tsk.GetID()})
		req := httptest.NewRequest(http.MethodPost, ep, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w = httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var batchResp struct {
			Code int               `json:"code"`
			Data map[string]string `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &batchResp); err != nil {
			t.Fatalf("decode %s: %v (%s)", ep, err, w.Body.String())
		}
		if batchResp.Data[tsk.GetID()] == "" {
			t.Fatalf("%s unexpectedly accepted unrestartable task: %+v", ep, batchResp.Data)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if attempts.Load() != 0 {
		t.Fatalf("unrestartable task ran %d times, want 0", attempts.Load())
	}
}

func TestConcurrentRestartSomeSerializedByTryBeginRestart(t *testing.T) {
	prevConf := conf.Conf
	conf.Conf = conf.DefaultConfig(t.TempDir())
	conf.Conf.Tasks.AllowRetryCanceled = false
	t.Cleanup(func() { conf.Conf = prevConf })

	mgr := tache.NewManager[*stubHookedTask](tache.WithWorks(1))
	owner := &model.User{ID: 88, Username: "carol", Role: model.GENERAL}
	started1 := make(chan struct{})
	var attempts atomic.Int32
	tsk := &stubHookedTask{
		TaskExtension: task.TaskExtension{Creator: owner},
		name:          "concurrent-restart-target",
		runFn: func(s *stubHookedTask) error {
			if attempts.Add(1) == 1 {
				close(started1)
				<-s.Ctx().Done()
				return s.Ctx().Err()
			}
			return nil
		},
		onFailedFn: func(_ *stubHookedTask) {
			time.Sleep(80 * time.Millisecond)
		},
	}
	mgr.Add(tsk)
	select {
	case <-started1:
	case <-time.After(2 * time.Second):
		t.Fatal("attempt 1 did not start")
	}

	results := make([]map[string]string, 2)
	var wg sync.WaitGroup
	startGate := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			results[idx] = restartTasksBatch(context.Background(), mgr, []*stubHookedTask{tsk})
		}(i)
	}
	close(startGate)
	wg.Wait()

	okCount := 0
	busyCount := 0
	for _, r := range results {
		if len(r) == 0 {
			okCount++
		} else if r[tsk.GetID()] == "restart already in progress" {
			busyCount++
		} else {
			t.Fatalf("unexpected concurrent restart error: %v", r)
		}
	}
	if okCount != 1 || busyCount != 1 {
		t.Fatalf("concurrent restart outcomes: ok=%d busy=%d (results=%v), want 1 ok and 1 busy", okCount, busyCount, results)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if tsk.GetState() == tache.StateSucceeded {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if tsk.GetState() != tache.StateSucceeded || attempts.Load() != 2 {
		t.Fatalf("final state=%v attempts=%d, want StateSucceeded & attempts=2", tsk.GetState(), attempts.Load())
	}
}
