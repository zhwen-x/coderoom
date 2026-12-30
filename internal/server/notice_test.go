package server

import (
	"net/http"
	"strings"
	"testing"

	"coderoom/internal/protocol"
	"coderoom/internal/store"
)

const sampleNotice = "## 注意事项\n\n- 代码在机房 IDE 里写好自测，再粘到本程序里提交。\n- 交卷不可撤销。"

// seedLockedExam creates a published-but-not-started exam carrying a 考试说明.
// Published rather than running is the whole point: this is the state the room
// sits in for the ten minutes before 开考.
func (h *harness) seedLockedExam(notice string) int64 {
	h.t.Helper()
	status, raw := h.do(http.MethodPost, "/api/teacher/problems", map[string]any{
		"title": "A+B", "time_limit_ms": 1000,
	}, true)
	h.mustJSON(status, raw, nil)

	var e store.Exam
	status, raw = h.do(http.MethodPost, "/api/teacher/exams", map[string]any{
		"name": "上机考", "type": "exam", "state": "published",
		"notice_md": notice, "score_cap": 100,
		"items": []map[string]any{
			{"problem_id": 1, "score": 60},
			{"problem_id": 1, "score": 60},
		},
	}, true)
	h.mustJSON(status, raw, &e)
	return e.ID
}

// The feature: the student can read the rules before the exam opens, and
// still cannot read a single statement.
func TestNoticeReachesTheStudentBeforeTheExamOpens(t *testing.T) {
	h := newHarness(t)
	examID := h.seedLockedExam(sampleNotice)
	h.login(examID, "2023001", "张三", "")

	var paper protocol.PaperResponse
	status, raw := h.do(http.MethodGet, "/api/client/paper", nil, false)
	h.mustJSON(status, raw, &paper)

	if !paper.Locked {
		t.Fatalf("考试还没开考，试卷却是解锁的: %+v", paper)
	}
	if paper.NoticeMD != sampleNotice {
		t.Errorf("考试说明没下发: %q", paper.NoticeMD)
	}
	if paper.ScoreCap != 100 {
		t.Errorf("成绩上限 = %d, 想要 100（一览表要用它算合计）", paper.ScoreCap)
	}
	// What must *not* have come with it.
	if len(paper.Items) != 2 {
		t.Fatalf("题位数 = %d", len(paper.Items))
	}
	for _, it := range paper.Items {
		if it.Problem != nil {
			t.Errorf("第 %d 题在开考前就下发了题面", it.Index)
		}
		if it.Score != 60 {
			t.Errorf("第 %d 题分值 = %d, 想要 60（一览表在开考前也要显示分值）", it.Index, it.Score)
		}
	}
}

// An exam without a 考试说明 sends an empty one, which is what tells the client
// there is no such page. Guards the upgrade path: every exam created before
// this feature existed is this case.
func TestExamWithoutNoticeSendsNothing(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedPractice()
	h.login(examID, "2023002", "李四", "")

	var paper protocol.PaperResponse
	status, raw := h.do(http.MethodGet, "/api/client/paper", nil, false)
	h.mustJSON(status, raw, &paper)
	if paper.NoticeMD != "" {
		t.Errorf("没设说明却下发了 %q", paper.NoticeMD)
	}
	if paper.Locked {
		t.Errorf("练习发布后就该是解锁的")
	}
}

// The notice is editable after the fact like everything else in the 修改
// dialog - including being cleared again.
func TestNoticeCanBeEditedAndCleared(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedPractice()

	var e store.Exam
	status, raw := h.do(http.MethodPut, "/api/teacher/exams/1", map[string]any{
		"name": "练习", "type": "practice", "allow_rejudge": true,
		"notice_md": sampleNotice,
	}, true)
	h.mustJSON(status, raw, &e)
	if e.NoticeMD != sampleNotice {
		t.Fatalf("保存后 = %q", e.NoticeMD)
	}

	// Read it back through the student's own endpoint: the gradebook-facing
	// struct agreeing with itself proves nothing about what gets delivered.
	h.login(examID, "2023003", "王五", "")
	var paper protocol.PaperResponse
	status, raw = h.do(http.MethodGet, "/api/client/paper", nil, false)
	h.mustJSON(status, raw, &paper)
	if paper.NoticeMD != sampleNotice {
		t.Errorf("学生端拿到的是 %q", paper.NoticeMD)
	}

	status, raw = h.do(http.MethodPut, "/api/teacher/exams/1", map[string]any{
		"name": "练习", "type": "practice", "allow_rejudge": true, "notice_md": "",
	}, true)
	var cleared store.Exam
	h.mustJSON(status, raw, &cleared)
	if cleared.NoticeMD != "" {
		t.Errorf("清空后还剩 %q", cleared.NoticeMD)
	}
}

// A notice too large to be worth sending to every machine in the room is
// refused with an explanation, not silently truncated.
func TestOversizedNoticeIsRefused(t *testing.T) {
	h := newHarness(t)
	_, _ = h.seedPractice()
	huge := strings.Repeat("注", maxNoticeBytes) // 3 bytes each

	status, raw := h.do(http.MethodPut, "/api/teacher/exams/1", map[string]any{
		"name": "练习", "type": "practice", "allow_rejudge": true, "notice_md": huge,
	}, true)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("HTTP %d: %s", status, raw)
	}
	if !strings.Contains(string(raw), "考试说明过长") {
		t.Errorf("拒绝信息没说清原因: %s", raw)
	}

	status, raw = h.do(http.MethodPost, "/api/teacher/exams", map[string]any{
		"name": "新的", "type": "practice", "notice_md": huge,
		"items": []map[string]any{{"problem_id": 1, "score": 10}},
	}, true)
	if status != http.StatusRequestEntityTooLarge {
		t.Errorf("新建时没挡住: HTTP %d: %s", status, raw)
	}
}
