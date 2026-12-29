package server

import (
	"encoding/csv"
	"net/http"
	"strings"
	"testing"
	"time"

	"coderoom/internal/store"
)

// capHarness builds an exam whose paper carries more than the exam is worth,
// with one student who answers everything correctly.
func capHarness(t *testing.T, cap int) *harness {
	t.Helper()
	h := newHarness(t)

	// Three problems, 50 marks each on the paper: 150 on offer.
	for i := 0; i < 3; i++ {
		status, raw := h.do(http.MethodPost, "/api/teacher/problems", map[string]any{
			"title": "题" + string(rune('A'+i)), "time_limit_ms": 2000,
		}, true)
		h.mustJSON(status, raw, nil)
		status, raw = h.do(http.MethodPut,
			"/api/teacher/problems/"+itoa(int64(i+1))+"/testcases", []map[string]any{
				{"input": "1\n", "output": "1\n", "score": 10},
			}, true)
		h.mustJSON(status, raw, nil)
	}

	status, raw := h.do(http.MethodPost, "/api/teacher/exams", map[string]any{
		"name": "超量卷", "type": "practice", "show_results": true,
		"allow_rejudge": true, "state": "published", "score_cap": cap,
		"items": []map[string]any{
			{"problem_id": 1, "score": 50},
			{"problem_id": 2, "score": 50},
			{"problem_id": 3, "score": 50},
		},
	}, true)
	h.mustJSON(status, raw, nil)
	return h
}

// answerAll hands in a correct answer for each problem and waits for judging.
func (h *harness) answerAll(examID int64, no, name string, problems ...int64) {
	h.t.Helper()
	h.login(examID, no, name, "")
	for _, pid := range problems {
		status, raw := h.do(http.MethodPost, "/api/client/submit", map[string]any{
			"problem_id": pid, "language": "python", "code": "print(1)", "kind": "final",
		}, false)
		h.mustJSON(status, raw, nil)
	}
}

// waitForScores polls until the judge has produced a cell for every problem
// this student answered, the same way the M0 end-to-end test waits.
func (h *harness) waitForScores(examID int64, want int) {
	h.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		var resp scoresResponse
		status, raw := h.do(http.MethodGet,
			"/api/teacher/exams/"+itoa(examID)+"/scores", nil, true)
		h.mustJSON(status, raw, &resp)
		if len(resp.Rows) > 0 && len(resp.Rows[0].Cells) >= want {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	h.t.Fatalf("等了 60 秒，判题结果还不足 %d 个", want)
}

// The feature itself: 150 marks of questions, capped at 100.// The feature itself: 150 marks of questions, capped at 100.
func TestScoreCapBoundsTheTotal(t *testing.T) {
	h := capHarness(t, 100)
	h.startWorkers()
	h.answerAll(1, "2023", "张三", 1, 2, 3)
	h.waitForScores(1, 3)

	var resp scoresResponse
	status, raw := h.do(http.MethodGet, "/api/teacher/exams/1/scores", nil, true)
	h.mustJSON(status, raw, &resp)

	if resp.TotalScore != 150 {
		t.Errorf("卷面分 = %d, want 150（封顶不改变卷子值多少分）", resp.TotalScore)
	}
	if resp.ScoreCap != 100 {
		t.Errorf("上限 = %d", resp.ScoreCap)
	}
	if len(resp.Rows) != 1 {
		t.Fatalf("成绩行 %d 条", len(resp.Rows))
	}
	row := resp.Rows[0]
	if row.Total != 100 {
		t.Errorf("最终成绩 = %d, want 100", row.Total)
	}
	if row.RawTotal != 150 {
		t.Errorf("封顶前 = %d, want 150", row.RawTotal)
	}
	if !row.Capped {
		t.Error("封顶了却没有标出来")
	}
	// The cap bounds the total, never a question: each cell has to keep
	// meaning "how this answer did".
	for id, cell := range row.Cells {
		if cell.Scaled != 50 {
			t.Errorf("第 %s 题的分被动了: %+v", id, cell)
		}
	}
}

// Under the cap, nothing changes and nothing claims to have been capped.
func TestUnderCapIsUntouched(t *testing.T) {
	h := capHarness(t, 100)
	h.startWorkers()
	h.answerAll(1, "2023", "张三", 1)
	h.waitForScores(1, 1)

	var resp scoresResponse
	status, raw := h.do(http.MethodGet, "/api/teacher/exams/1/scores", nil, true)
	h.mustJSON(status, raw, &resp)
	row := resp.Rows[0]
	if row.Total != 50 || row.RawTotal != 50 || row.Capped {
		t.Errorf("没到上限却被动了: %+v", row)
	}
}

// Cap 0 is no cap, which is what every exam created before this existed reads
// as - the feature must not change a mark that has already been published.
func TestNoCapLeavesTotalsAlone(t *testing.T) {
	h := capHarness(t, 0)
	h.startWorkers()
	h.answerAll(1, "2023", "张三", 1, 2, 3)
	h.waitForScores(1, 3)

	var resp scoresResponse
	status, raw := h.do(http.MethodGet, "/api/teacher/exams/1/scores", nil, true)
	h.mustJSON(status, raw, &resp)
	row := resp.Rows[0]
	if row.Total != 150 || row.Capped {
		t.Errorf("没设上限却封了顶: %+v", row)
	}
	if resp.ScoreCap != 0 {
		t.Errorf("上限 = %d, want 0", resp.ScoreCap)
	}
}

// The CSV has to agree with the gradebook, and show both numbers.
func TestScoreCapInCSV(t *testing.T) {
	h := capHarness(t, 100)
	h.startWorkers()
	h.answerAll(1, "2023", "张三", 1, 2, 3)
	h.waitForScores(1, 3)

	status, raw := h.do(http.MethodGet, "/api/teacher/exams/1/scores.csv", nil, true)
	if status != http.StatusOK {
		t.Fatalf("HTTP %d", status)
	}
	text := strings.TrimPrefix(string(raw), "\ufeff")
	recs, err := csv.NewReader(strings.NewReader(text)).ReadAll()
	if err != nil {
		t.Fatalf("CSV 读不了: %v", err)
	}
	header := strings.Join(recs[0], "|")
	if !strings.Contains(header, "总分 (上限 100分)") {
		t.Errorf("表头没写上限: %s", header)
	}
	if !strings.Contains(header, "封顶前总分 (卷面 150分)") {
		t.Errorf("表头没有封顶前那一列: %s", header)
	}
	row := strings.Join(recs[1], "|")
	if !strings.Contains(row, "|100|150|") {
		t.Errorf("CSV 里的两个总分不对: %s", row)
	}
}

// A cap the paper can never reach is pointless but harmless, and must not
// quietly become a cap that does bite.
func TestCapAbovePaperTotalNeverBinds(t *testing.T) {
	h := capHarness(t, 500)
	h.startWorkers()
	h.answerAll(1, "2023", "张三", 1, 2, 3)
	h.waitForScores(1, 3)

	var resp scoresResponse
	status, raw := h.do(http.MethodGet, "/api/teacher/exams/1/scores", nil, true)
	h.mustJSON(status, raw, &resp)
	if resp.Rows[0].Total != 150 || resp.Rows[0].Capped {
		t.Errorf("上限高于卷面分却生效了: %+v", resp.Rows[0])
	}
}

// The cap is editable after the fact, like every other exam field - a teacher
// who decides to cap after seeing the marks must not have to rebuild the exam.
func TestScoreCapIsEditable(t *testing.T) {
	h := capHarness(t, 0)
	var e store.Exam
	status, raw := h.do(http.MethodPut, "/api/teacher/exams/1", map[string]any{
		"name": "超量卷", "type": "practice", "score_cap": 100,
	}, true)
	h.mustJSON(status, raw, &e)
	if e.ScoreCap != 100 {
		t.Errorf("上限没保存: %d", e.ScoreCap)
	}
	// And back off again.
	status, raw = h.do(http.MethodPut, "/api/teacher/exams/1", map[string]any{
		"name": "超量卷", "type": "practice", "score_cap": 0,
	}, true)
	h.mustJSON(status, raw, &e)
	if e.ScoreCap != 0 {
		t.Errorf("上限取消不掉: %d", e.ScoreCap)
	}
}

// A negative cap would turn every mark into that negative number.
func TestNegativeCapIsClampedToNone(t *testing.T) {
	h := capHarness(t, -5)
	var e store.Exam
	status, raw := h.do(http.MethodGet, "/api/teacher/exams/1", nil, true)
	h.mustJSON(status, raw, &e)
	if e.ScoreCap != 0 {
		t.Errorf("负的上限没有被收成 0: %d", e.ScoreCap)
	}
}
