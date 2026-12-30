package server

import (
	"net/http"
	"strings"
	"testing"

	"coderoom/internal/protocol"
)

// handIn calls the client hand-in endpoint with the current session token.
func (h *harness) handIn() (int, []byte) {
	h.t.Helper()
	return h.do(http.MethodPost, "/api/client/handin",
		map[string]any{"client_time": 1}, false)
}

// 交卷 closes the exam for that student: they cannot log in again.
func TestHandInBarsFurtherLogin(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedPractice()
	h.login(examID, "2023", "张三", "")
	status, raw := h.handIn()
	h.mustJSON(status, raw, nil)

	h.token = ""
	status, raw = h.do(http.MethodPost, "/api/client/login", protocol.LoginRequest{
		ExamID: examID, StudentNo: "2023", Name: "张三", ClientTime: 1,
	}, false)
	if status != http.StatusForbidden {
		t.Fatalf("交卷之后还能登录: HTTP %d %s", status, raw)
	}
	if !strings.Contains(string(raw), "already_handed_in") {
		t.Errorf("拒绝的 error code 不对: %s", raw)
	}
	if !strings.Contains(string(raw), "撤销") {
		t.Errorf("没有告诉学生误操作时该找谁: %s", raw)
	}

	// Another student is unaffected.
	status, raw = h.do(http.MethodPost, "/api/client/login", protocol.LoginRequest{
		ExamID: examID, StudentNo: "2024", Name: "李四", ClientTime: 1,
	}, false)
	if status != http.StatusOK {
		t.Errorf("把别的学生也挡住了: HTTP %d %s", status, raw)
	}
}

// A token outlives the client that was issued it, so the submit path has its
// own gate rather than trusting that login already stopped them.
func TestHandInBarsFurtherSubmission(t *testing.T) {
	h := newHarness(t)
	problemID, examID := h.seedPractice()
	h.login(examID, "2023", "张三", "")
	kept := h.token

	status, raw := h.handIn()
	h.mustJSON(status, raw, nil)

	h.token = kept // the client drops its token; a crafted one would not
	status, raw = h.do(http.MethodPost, "/api/client/submit", map[string]any{
		"problem_id": problemID, "language": "python", "code": "print(3)", "kind": "final",
	}, false)
	if status != http.StatusForbidden {
		t.Fatalf("交卷之后还能提交: HTTP %d %s", status, raw)
	}
	if !strings.Contains(string(raw), "already_handed_in") {
		t.Errorf("拒绝的 error code 不对: %s", raw)
	}
}

// The teacher's remedy for a misclick. Without it one stray click would end a
// student's exam with nothing anyone could do about it.
func TestTeacherCanUndoAHandIn(t *testing.T) {
	h := newHarness(t)
	problemID, examID := h.seedPractice()
	h.login(examID, "2023", "张三", "")
	status, raw := h.handIn()
	h.mustJSON(status, raw, nil)

	var sessions []struct {
		ID          int64  `json:"id"`
		StudentNo   string `json:"student_no"`
		SubmittedAt *int64 `json:"submitted_at"`
	}
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/1/sessions", nil, true)
	h.mustJSON(status, raw, &sessions)
	if len(sessions) != 1 || sessions[0].SubmittedAt == nil {
		t.Fatalf("交卷时间没记上: %+v", sessions)
	}
	sid := sessions[0].ID

	status, raw = h.do(http.MethodPost, "/api/teacher/sessions/"+itoa(sid)+"/reopen", nil, true)
	h.mustJSON(status, raw, nil)
	if !strings.Contains(string(raw), "张三") {
		t.Errorf("提示里没写是谁: %s", raw)
	}

	// The student can get back in, and submit.
	h.token = ""
	status, raw = h.do(http.MethodPost, "/api/client/login", protocol.LoginRequest{
		ExamID: examID, StudentNo: "2023", Name: "张三", ClientTime: 1,
	}, false)
	var login protocol.LoginResponse
	h.mustJSON(status, raw, &login)
	h.token = login.Token
	status, raw = h.do(http.MethodPost, "/api/client/submit", map[string]any{
		"problem_id": problemID, "language": "python", "code": "print(3)", "kind": "final",
	}, false)
	h.mustJSON(status, raw, nil)

	// And the stale hand-in time is gone, rather than left claiming the
	// student finished while they are still answering.
	var after []struct {
		SubmittedAt *int64 `json:"submitted_at"`
	}
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/1/sessions", nil, true)
	h.mustJSON(status, raw, &after)
	if after[0].SubmittedAt != nil {
		t.Errorf("撤销之后交卷时间还在: %v", *after[0].SubmittedAt)
	}
}

// Undoing a hand-in that never happened is refused rather than silently doing
// nothing, which would read as "done" to the teacher.
func TestUndoWithoutHandInIsRefused(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedPractice()
	h.login(examID, "2023", "张三", "")

	var sessions []struct {
		ID int64 `json:"id"`
	}
	status, raw := h.do(http.MethodGet, "/api/teacher/exams/1/sessions", nil, true)
	h.mustJSON(status, raw, &sessions)

	status, raw = h.do(http.MethodPost,
		"/api/teacher/sessions/"+itoa(sessions[0].ID)+"/reopen", nil, true)
	if status != http.StatusConflict {
		t.Errorf("撤销一个没交过的卷，HTTP %d %s", status, raw)
	}
}

func TestUndoMissingSessionIs404(t *testing.T) {
	h := newHarness(t)
	h.seedPractice()
	if status, _ := h.do(http.MethodPost, "/api/teacher/sessions/999/reopen",
		nil, true); status != http.StatusNotFound {
		t.Errorf("撤销不存在的会话没有返回 404: HTTP %d", status)
	}
}
