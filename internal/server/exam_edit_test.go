package server

import (
	"net/http"
	"testing"

	"coderoom/internal/protocol"
	"coderoom/internal/store"
)

// The plain case: fix a name, a duration and a passcode after the fact.
func TestUpdateExamChangesInfo(t *testing.T) {
	h := newHarness(t)
	h.seedPractice()

	var e store.Exam
	status, raw := h.do(http.MethodPut, "/api/teacher/exams/1", map[string]any{
		"name": "周四练习（改）", "type": "practice", "duration_min": 90,
		"passcode": " 1234 ", "roster_required": true, "allow_rejudge": true,
		"auto_submit_on_end": true,
	}, true)
	h.mustJSON(status, raw, &e)

	if e.Name != "周四练习（改）" || e.DurationMin != 90 {
		t.Errorf("name=%q duration=%d", e.Name, e.DurationMin)
	}
	if e.Passcode != "1234" {
		t.Errorf("passcode = %q, 应该去掉首尾空格", e.Passcode)
	}
	if !e.RosterRequired || !e.AutoSubmitOnEnd {
		t.Errorf("开关没保存: %+v", e)
	}
	// Nothing that has its own endpoint may be touched from here.
	if e.State != protocol.ExamStatePublished {
		t.Errorf("state 被改成了 %q", e.State)
	}
}

// An edit that says nothing about the paper must not wipe it. Absent and empty
// are different things, which is why Items is a pointer.
func TestUpdateExamWithoutItemsKeepsThePaper(t *testing.T) {
	h := newHarness(t)
	h.seedPractice()

	var before examDetail
	status, raw := h.do(http.MethodGet, "/api/teacher/exams/1", nil, true)
	h.mustJSON(status, raw, &before)
	if len(before.Items) != 1 {
		t.Fatalf("起点就不对: %d 道题", len(before.Items))
	}

	status, raw = h.do(http.MethodPut, "/api/teacher/exams/1", map[string]any{
		"name": "只改个名字", "type": "practice",
	}, true)
	h.mustJSON(status, raw, nil)

	var after examDetail
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/1", nil, true)
	h.mustJSON(status, raw, &after)
	if len(after.Items) != 1 || after.Items[0].ProblemID != before.Items[0].ProblemID {
		t.Errorf("试卷被改动了: %+v", after.Items)
	}
}

func TestUpdateExamReplacesThePaper(t *testing.T) {
	h := newHarness(t)
	_, _ = h.seedPractice()

	var p2 store.Problem
	status, raw := h.do(http.MethodPost, "/api/teacher/problems", map[string]any{
		"title": "第二题", "time_limit_ms": 1000, "memory_limit_mb": 128,
	}, true)
	h.mustJSON(status, raw, &p2)

	status, raw = h.do(http.MethodPut, "/api/teacher/exams/1", map[string]any{
		"name": "练习", "type": "practice",
		"items": []map[string]any{
			{"problem_id": 1, "score": 40},
			{"problem_id": p2.ID, "score": 60},
		},
	}, true)
	h.mustJSON(status, raw, nil)

	var after examDetail
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/1", nil, true)
	h.mustJSON(status, raw, &after)
	if len(after.Items) != 2 {
		t.Fatalf("题目数 = %d, want 2", len(after.Items))
	}
	if after.Items[0].Score != 40 || after.Items[1].Score != 60 {
		t.Errorf("分值没保存: %+v", after.Items)
	}
	if after.Items[0].Idx != 1 || after.Items[1].Idx != 2 {
		t.Errorf("题号没有重排: %+v", after.Items)
	}
}

// Dropping a question students have answered is refused once, with the list of
// what is at stake, and goes through when the teacher confirms.
func TestDroppingAnsweredProblemNeedsConfirmation(t *testing.T) {
	h := newHarness(t)
	problemID, examID := h.seedPractice()
	h.login(examID, "2023", "张三", "")
	status, raw := h.do(http.MethodPost, "/api/client/submit", map[string]any{
		"problem_id": problemID, "language": "python", "code": "print(3)", "kind": "final",
	}, false)
	h.mustJSON(status, raw, nil)

	var p2 store.Problem
	status, raw = h.do(http.MethodPost, "/api/teacher/problems", map[string]any{
		"title": "换成这道", "time_limit_ms": 1000, "memory_limit_mb": 128,
	}, true)
	h.mustJSON(status, raw, &p2)

	body := map[string]any{
		"name": "练习", "type": "practice",
		"items": []map[string]any{{"problem_id": p2.ID, "score": 20}},
	}
	status, raw = h.do(http.MethodPut, "/api/teacher/exams/1", body, true)
	if status != http.StatusConflict {
		t.Fatalf("把有人作答的题目拿掉却没有被拦下: HTTP %d %s", status, raw)
	}
	var refusal struct {
		Error   string `json:"error"`
		Dropped []struct {
			ProblemID   int64  `json:"problem_id"`
			Title       string `json:"title"`
			Submissions int    `json:"submissions"`
		} `json:"dropped"`
	}
	h.mustJSON(http.StatusOK, raw, &refusal) // decode only
	if refusal.Error != "drops_graded_work" {
		t.Errorf("error = %q", refusal.Error)
	}
	if len(refusal.Dropped) != 1 || refusal.Dropped[0].ProblemID != problemID ||
		refusal.Dropped[0].Submissions != 1 || refusal.Dropped[0].Title == "" {
		t.Errorf("拒绝里没说清是哪道题、有多少份作答: %+v", refusal.Dropped)
	}

	// The paper must be untouched by a refused edit.
	var mid examDetail
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/1", nil, true)
	h.mustJSON(status, raw, &mid)
	if len(mid.Items) != 1 || mid.Items[0].ProblemID != problemID {
		t.Errorf("被拒绝的改动却动了试卷: %+v", mid.Items)
	}

	body["force"] = true
	status, raw = h.do(http.MethodPut, "/api/teacher/exams/1", body, true)
	h.mustJSON(status, raw, nil)
	var after examDetail
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/1", nil, true)
	h.mustJSON(status, raw, &after)
	if len(after.Items) != 1 || after.Items[0].ProblemID != p2.ID {
		t.Errorf("确认之后仍然没改成: %+v", after.Items)
	}
}

// Keeping an answered question - even while adding others, or changing its
// score - is not a drop and must not ask.
func TestKeepingAnsweredProblemDoesNotAsk(t *testing.T) {
	h := newHarness(t)
	problemID, examID := h.seedPractice()
	h.login(examID, "2023", "张三", "")
	status, raw := h.do(http.MethodPost, "/api/client/submit", map[string]any{
		"problem_id": problemID, "language": "python", "code": "print(3)", "kind": "final",
	}, false)
	h.mustJSON(status, raw, nil)

	status, raw = h.do(http.MethodPut, "/api/teacher/exams/1", map[string]any{
		"name": "练习", "type": "practice",
		"items": []map[string]any{{"problem_id": problemID, "score": 50}},
	}, true)
	h.mustJSON(status, raw, nil)
}

// Converting a practice into an exam must not leave a released gradebook
// visible: an exam shows results only once the teacher releases them.
func TestPracticeToExamHidesResults(t *testing.T) {
	h := newHarness(t)
	_, _ = h.seedPractice()

	var e store.Exam
	status, raw := h.do(http.MethodPut, "/api/teacher/exams/1", map[string]any{
		"name": "改成考试", "type": "exam",
	}, true)
	h.mustJSON(status, raw, &e)
	if e.Type != protocol.ExamTypeExam {
		t.Fatalf("type = %q", e.Type)
	}
	if e.ShowResults {
		t.Error("练习改成考试后成绩仍然对学生可见")
	}
}

// And an exam whose results the teacher已经公布 must not have them hidden by an
// unrelated edit - that was the trap in reusing Exam.normalize() here.
func TestEditingAnExamKeepsReleasedResults(t *testing.T) {
	h := newHarness(t)
	_, _ = h.seedPractice()
	status, raw := h.do(http.MethodPut, "/api/teacher/exams/1",
		map[string]any{"name": "考试", "type": "exam"}, true)
	h.mustJSON(status, raw, nil)
	status, raw = h.do(http.MethodPost, "/api/teacher/exams/1/release",
		map[string]any{"show": true}, true)
	h.mustJSON(status, raw, nil)

	var e store.Exam
	status, raw = h.do(http.MethodPut, "/api/teacher/exams/1",
		map[string]any{"name": "考试（改名）", "type": "exam"}, true)
	h.mustJSON(status, raw, &e)
	if !e.ShowResults {
		t.Error("只是改了个名字，已公布的成绩却被藏了起来")
	}
}

// Changing where the paper comes from after students have drawn theirs would
// leave one exam being sat two different ways.
func TestPaperSourceLockedOnceStudentsHaveLoggedIn(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedPractice()
	h.login(examID, "2023", "张三", "")

	status, raw := h.do(http.MethodPut, "/api/teacher/exams/1", map[string]any{
		"name": "练习", "type": "practice",
		"paper_template_id": 1, "per_student_paper": true,
	}, true)
	if status != http.StatusConflict {
		t.Fatalf("学生登录后仍然改掉了题目来源: HTTP %d %s", status, raw)
	}

	// The same change is fine before anyone logs in.
	h2 := newHarness(t)
	h2.seedPractice()
	status, raw = h2.do(http.MethodPut, "/api/teacher/exams/1", map[string]any{
		"name": "练习", "type": "practice", "per_student_paper": false,
		"items": []map[string]any{{"problem_id": 1, "score": 20}},
	}, true)
	h2.mustJSON(status, raw, nil)
}

func TestUpdateExamRejectsEmptyName(t *testing.T) {
	h := newHarness(t)
	h.seedPractice()
	if status, _ := h.do(http.MethodPut, "/api/teacher/exams/1",
		map[string]any{"name": "   ", "type": "practice"}, true); status != http.StatusBadRequest {
		t.Errorf("空名称被接受了: HTTP %d", status)
	}
}

func TestUpdateMissingExamIs404(t *testing.T) {
	h := newHarness(t)
	h.seedPractice()
	if status, _ := h.do(http.MethodPut, "/api/teacher/exams/99",
		map[string]any{"name": "x", "type": "practice"}, true); status != http.StatusNotFound {
		t.Errorf("改不存在的考试没有返回 404: HTTP %d", status)
	}
}
