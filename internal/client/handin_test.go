package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"coderoom/internal/protocol"
)

// handIn drives the local API the way the student UI's 交卷 button does.
func (a *App) handIn(t *testing.T) uiState {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/local/handin", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("交卷失败: HTTP %d %s", rec.Code, rec.Body.String())
	}
	return a.snapshotUI()
}

// 交卷 ends the session, the same as the exam ending does. It used to only
// stamp a time: the student stayed on the paper with the editor live, and the
// machine was left logged in as whoever had just finished - which is the wrong
// thing to hand to the next person sitting down.
func TestHandInReturnsToLogin(t *testing.T) {
	srv := newFakeServer(t)
	app := newTestApp(t, srv.URL[len("http://"):])
	app.testLogin(t, "2301")

	if !app.snapshotUI().LoggedIn {
		t.Fatal("登录没成功，测试前提不成立")
	}
	st := app.handIn(t)

	if st.LoggedIn {
		t.Error("交卷后仍然留在答题界面")
	}
	if n := srv.handinCount(); n != 1 {
		t.Errorf("交卷调用了 %d 次，应为 1 次", n)
	}
	// The student has to be told why their screen just emptied, or the first
	// thing they assume is that their code is gone.
	if !strings.Contains(st.Notice, "已交卷") {
		t.Errorf("没有告诉学生发生了什么: %q", st.Notice)
	}
	if st.Paper != nil {
		t.Error("试卷还留在内存里")
	}
	if st.HandedIn {
		t.Error("会话已经结束，不该再显示「已交卷」状态")
	}
}

// 交卷 is final: the student cannot come back. The client is told so by the
// server rather than deciding for itself, because the server is the only side
// that knows whether a teacher has since undone it.
func TestHandInThenCannotLogInAgain(t *testing.T) {
	srv := newFakeServer(t)
	app := newTestApp(t, srv.URL[len("http://"):])
	app.testLogin(t, "2301")
	app.handIn(t)

	app.mu.RLock()
	up := app.up
	app.mu.RUnlock()
	_, err := up.Login(context.Background(), protocol.LoginRequest{
		ExamID: 1, StudentNo: "2301", Name: "2301", ClientTime: 1,
	})
	if err == nil {
		t.Fatal("交卷之后还能再次登录")
	}
	if !strings.Contains(err.Error(), "交卷") {
		t.Errorf("拒绝的理由没说清: %v", err)
	}
	// A different student is unaffected.
	if _, err := up.Login(context.Background(), protocol.LoginRequest{
		ExamID: 1, StudentNo: "2302", Name: "2302", ClientTime: 1,
	}); err != nil {
		t.Errorf("把别的学生也挡住了: %v", err)
	}
}

// The lock has to come off. A machine left with no USB and no network because
// a student pressed 交卷 is the failure this whole subsystem is built to avoid.
func TestHandInReleasesTheGuard(t *testing.T) {
	srv := newFakeServer(t)
	app := newTestApp(t, srv.URL[len("http://"):])
	app.testLogin(t, "2301")

	app.handIn(t)
	if app.guard.Status().Active {
		t.Error("交卷后管控还held着")
	}
}

// Queued events must reach the server while the session can still
// authenticate - after endSession the token is gone.
func TestHandInFlushesQueuedEvents(t *testing.T) {
	srv := newFakeServer(t)
	app := newTestApp(t, srv.URL[len("http://"):])
	app.testLogin(t, "2301")

	app.local.QueueEvent(protocol.Event{Type: "paste", Severity: protocol.SevInfo})
	app.handIn(t)

	if n := len(srv.received()); n == 0 {
		t.Error("交卷时没有把排队的事件送上去")
	}
}
