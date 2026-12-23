package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"coderoom/internal/protocol"
	"coderoom/internal/store"
)

// TestRejudgeKeepsLivePracticeOpen pins the thing a teacher does on purpose: a
// practice is open, the test data turns out to be wrong, the teacher fixes it
// and presses 全部重判. That must not end the practice.
//
// It used to. 全部重判 marked the exam 判题中, which is not an open state, so
// every client in the room auto-handed-in and returned to the login screen and
// nobody could get back in.
func TestRejudgeKeepsLivePracticeOpen(t *testing.T) {
	h := newHarness(t)
	problemID, examID := h.seedPractice()
	h.login(examID, "2023", "张三", "")

	status, raw := h.do(http.MethodPost, "/api/client/submit", map[string]any{
		"problem_id": problemID, "language": "python", "code": "print(3)", "kind": "final",
	}, false)
	h.mustJSON(status, raw, nil)
	studentToken := h.token

	var jr struct {
		Queued int `json:"queued"`
	}
	status, raw = h.do(http.MethodPost, "/api/teacher/exams/1/judge", nil, true)
	h.mustJSON(status, raw, &jr)
	if jr.Queued == 0 {
		t.Fatal("nothing was queued, so this is not exercising the bug")
	}

	var e store.Exam
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/1", nil, true)
	h.mustJSON(status, raw, &e)
	if e.State != protocol.ExamStatePublished {
		t.Errorf("state after 全部重判 = %q, want %q", e.State, protocol.ExamStatePublished)
	}

	// What the student's own client sees on its next heartbeat: anything that
	// is not underway makes it hand in and drop to the login screen.
	h.token = studentToken
	var hb protocol.HeartbeatResponse
	status, raw = h.do(http.MethodPost, "/api/client/heartbeat", map[string]any{
		"client_time": 1, "focused": true,
	}, false)
	h.mustJSON(status, raw, &hb)
	if hb.ExamState != protocol.ExamStatePublished {
		t.Errorf("heartbeat exam_state = %q, want %q", hb.ExamState, protocol.ExamStatePublished)
	}

	// And whether the next student can still get in at all.
	h.token = ""
	status, raw = h.do(http.MethodPost, "/api/client/login", protocol.LoginRequest{
		ExamID: examID, StudentNo: "2024", Name: "李四", ClientTime: 1,
	}, false)
	if status != http.StatusOK {
		t.Errorf("login to a practice after 全部重判: HTTP %d %s", status, raw)
	}
}

// TestRejudgeMarksFinishedExamJudgingThenGraded covers the other half: on an
// exam that is over, 判题中 is the honest label - and it has to come off again
// once the queue drains, or it sits there for ever.
func TestRejudgeMarksFinishedExamJudgingThenGraded(t *testing.T) {
	h := newHarness(t)
	problemID, examID := h.seedPractice()
	h.login(examID, "2023", "张三", "")
	status, raw := h.do(http.MethodPost, "/api/client/submit", map[string]any{
		"problem_id": problemID, "language": "python", "code": "print(3)", "kind": "final",
	}, false)
	h.mustJSON(status, raw, nil)

	status, raw = h.do(http.MethodPost, "/api/teacher/exams/1/state",
		map[string]any{"state": "ended"}, true)
	h.mustJSON(status, raw, nil)

	status, raw = h.do(http.MethodPost, "/api/teacher/exams/1/judge", nil, true)
	h.mustJSON(status, raw, nil)

	var e store.Exam
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/1", nil, true)
	h.mustJSON(status, raw, &e)
	if e.State != protocol.ExamStateJudging {
		t.Fatalf("state after rejudging a finished exam = %q, want %q",
			e.State, protocol.ExamStateJudging)
	}

	// Still judging while the task is waiting.
	graded, err := h.st.GradeDrainedExams(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(graded) != 0 {
		t.Fatalf("graded %d exams while a task was still pending", len(graded))
	}

	// Let a worker take it, then sweep again.
	h.startWorkers()
	deadline := time.Now().Add(20 * time.Second)
	for {
		graded, err = h.st.GradeDrainedExams(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(graded) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("exam %d never left 判题中", examID)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if graded[0].State != protocol.ExamStateGraded {
		t.Errorf("state = %q, want %q", graded[0].State, protocol.ExamStateGraded)
	}
}
