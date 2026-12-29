package server

import (
	"net/http"
	"strings"
	"testing"

	"coderoom/internal/protocol"
	"coderoom/internal/store"
)

const cppSkeleton = "#include <iostream>\nusing namespace std;\n" +
	"int solve(int a, int b);\nint main(){int a,b;cin>>a>>b;cout<<solve(a,b)<<endl;}\n" +
	"// TODO: 在下面实现 solve\n"

const pySkeleton = "def solve(a, b):\n    # TODO: 在这里实现\n    pass\n\n" +
	"a, b = map(int, input().split())\nprint(solve(a, b))\n"

// The template round-trips through the problem editor's own save path.
func TestTemplatesRoundTripThroughTheProblemEditor(t *testing.T) {
	h := newHarness(t)
	var p store.Problem
	status, raw := h.do(http.MethodPost, "/api/teacher/problems", map[string]any{
		"title": "补全 solve", "templates": map[string]string{
			"cpp": cppSkeleton, "python": pySkeleton,
		},
	}, true)
	h.mustJSON(status, raw, &p)

	var back store.Problem
	status, raw = h.do(http.MethodGet, "/api/teacher/problems/1", nil, true)
	h.mustJSON(status, raw, &back)
	if back.Templates["cpp"] != cppSkeleton || back.Templates["python"] != pySkeleton {
		t.Errorf("框架没有 round-trip: %+v", back.Templates)
	}
	if _, ok := back.Templates["c"]; ok {
		t.Error("没填的语言不该有条目")
	}

	// Clearing one box removes it, rather than leaving a stale framework being
	// handed out.
	status, raw = h.do(http.MethodPut, "/api/teacher/problems/1", map[string]any{
		"title": "补全 solve", "templates": map[string]string{"cpp": cppSkeleton},
	}, true)
	h.mustJSON(status, raw, nil)

	// A fresh variable on purpose: json.Unmarshal MERGES into an existing map
	// rather than replacing it, so decoding into `back` again would leave the
	// python key from the decode above and this check would pass whatever the
	// server did.
	var after store.Problem
	status, raw = h.do(http.MethodGet, "/api/teacher/problems/1", nil, true)
	h.mustJSON(status, raw, &after)
	if _, ok := after.Templates["python"]; ok {
		t.Error("清空的那一种语言还留着框架")
	}
	if after.Templates["cpp"] != cppSkeleton {
		t.Error("没动的那一种被连累了")
	}
}

// The framework reaches the student through the paper, which is what makes
// random drawing work: it travels with the problem, so whichever questions a
// student draws, they get the right frameworks.
func TestTemplateReachesTheStudentThroughThePaper(t *testing.T) {
	h := newHarness(t)
	problemID, examID := h.seedPractice()
	status, raw := h.do(http.MethodPut, "/api/teacher/problems/1", map[string]any{
		"title": "A+B", "templates": map[string]string{"python": pySkeleton},
	}, true)
	h.mustJSON(status, raw, nil)

	h.login(examID, "2023", "张三", "")
	var paper protocol.PaperResponse
	status, raw = h.do(http.MethodGet, "/api/client/paper", nil, false)
	h.mustJSON(status, raw, &paper)
	if len(paper.Items) != 1 || paper.Items[0].Problem == nil {
		t.Fatalf("试卷 = %+v", paper.Items)
	}
	got := paper.Items[0].Problem.Templates
	if got["python"] != pySkeleton {
		t.Errorf("学生没拿到框架: %+v", got)
	}
	_ = problemID
}

// And it rides the same gate as the statement: nothing before 开考.
func TestTemplateIsWithheldWhileThePaperIsLocked(t *testing.T) {
	h := newHarness(t)
	var p store.Problem
	status, raw := h.do(http.MethodPost, "/api/teacher/problems", map[string]any{
		"title": "密题", "templates": map[string]string{"cpp": cppSkeleton},
	}, true)
	h.mustJSON(status, raw, &p)
	var e store.Exam
	status, raw = h.do(http.MethodPost, "/api/teacher/exams", map[string]any{
		"name": "期末", "type": "exam", "state": "published",
		"items": []map[string]any{{"problem_id": p.ID, "score": 100}},
	}, true)
	h.mustJSON(status, raw, &e)

	h.login(e.ID, "2023", "张三", "")
	var paper protocol.PaperResponse
	status, raw = h.do(http.MethodGet, "/api/client/paper", nil, false)
	h.mustJSON(status, raw, &paper)
	if !paper.Locked {
		t.Fatal("开考前试卷应该是锁着的")
	}
	if paper.Items[0].Problem != nil {
		t.Errorf("锁着的时候把题目内容发出去了: %+v", paper.Items[0].Problem)
	}
	if strings.Contains(string(raw), "TODO") {
		t.Error("锁着的时候框架泄露了")
	}
}

// Inserting the framework and writing nothing is not work: promoting it would
// record a skeleton that does not compile as the student's answer, and with
// 「结束时自动提交」 on that happens to the whole class at once.
func TestUntouchedTemplateIsNotCountedAsWork(t *testing.T) {
	h := newHarness(t)
	problemID, examID := h.seedPractice()
	status, raw := h.do(http.MethodPut, "/api/teacher/problems/1", map[string]any{
		"title": "A+B", "templates": map[string]string{"python": pySkeleton},
	}, true)
	h.mustJSON(status, raw, nil)

	h.login(examID, "2023", "张三", "")
	// A snapshot of exactly the framework, which is what the client uploads
	// right after 插入代码框架.
	status, raw = h.do(http.MethodPost, "/api/client/snapshot", map[string]any{
		"items": []map[string]any{
			{"problem_id": problemID, "language": "python", "code": pySkeleton,
				"hash": store.HashCode(pySkeleton)},
		},
		"client_time": 1,
	}, false)
	h.mustJSON(status, raw, nil)

	var rep store.ReconcileReport
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/1/reconcile", nil, true)
	h.mustJSON(status, raw, &rep)
	if len(rep.Rows) != 1 || len(rep.Rows[0].Problems) != 1 {
		t.Fatalf("对账报表 = %+v", rep.Rows)
	}
	pr := rep.Rows[0].Problems[0]
	if !pr.SnapshotIsTemplate {
		t.Error("原样未动的框架没有被认出来")
	}
	if pr.Recoverable() {
		t.Error("原样未动的框架被当成了「有代码未提交」")
	}
	// And the student's own status: 「什么也没写」, not 「交了一部分题」.
	if rep.Rows[0].Status != store.ReconcileNoWork {
		t.Errorf("状态 = %q，应为 %q", rep.Rows[0].Status, store.ReconcileNoWork)
	}

	// One character of the student's own, and it counts again.
	own := pySkeleton + "# 我的思路\n"
	status, raw = h.do(http.MethodPost, "/api/client/snapshot", map[string]any{
		"items": []map[string]any{
			{"problem_id": problemID, "language": "python", "code": own,
				"hash": store.HashCode(own)},
		},
		"client_time": 2,
	}, false)
	h.mustJSON(status, raw, nil)
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/1/reconcile", nil, true)
	h.mustJSON(status, raw, &rep)
	pr = rep.Rows[0].Problems[0]
	if pr.SnapshotIsTemplate {
		t.Error("学生改过之后仍被当成原样框架")
	}
	if !pr.Recoverable() {
		t.Error("学生自己写的东西没有被算成可补交")
	}
	if rep.Rows[0].Status != store.ReconcileRecoverable {
		t.Errorf("状态 = %q，应为 %q", rep.Rows[0].Status, store.ReconcileRecoverable)
	}
}

// A problem with no framework behaves exactly as before.
func TestNoTemplateLeavesReconcileAlone(t *testing.T) {
	h := newHarness(t)
	problemID, examID := h.seedPractice()
	h.login(examID, "2023", "张三", "")
	code := "print(1)\n"
	status, raw := h.do(http.MethodPost, "/api/client/snapshot", map[string]any{
		"items": []map[string]any{
			{"problem_id": problemID, "language": "python", "code": code,
				"hash": store.HashCode(code)},
		},
		"client_time": 1,
	}, false)
	h.mustJSON(status, raw, nil)

	var rep store.ReconcileReport
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/1/reconcile", nil, true)
	h.mustJSON(status, raw, &rep)
	pr := rep.Rows[0].Problems[0]
	if pr.SnapshotIsTemplate || !pr.Recoverable() {
		t.Errorf("没有框架的题目行为变了: %+v", pr)
	}
}

// The bank package carries the framework, or moving a bank loses it.
func TestBankPackageCarriesTemplates(t *testing.T) {
	h := newHarness(t)
	status, raw := h.do(http.MethodPost, "/api/teacher/problems", map[string]any{
		"title": "补全 solve", "templates": map[string]string{
			"cpp": cppSkeleton, "python": pySkeleton,
		},
	}, true)
	h.mustJSON(status, raw, nil)

	status, zr := h.getZip("/api/teacher/problems/export.zip")
	if status != http.StatusOK {
		t.Fatalf("导出失败: HTTP %d", status)
	}
	if got := zipRead(t, zr, "补全 solve/template.cpp"); got != cppSkeleton {
		t.Errorf("template.cpp = %q", got)
	}
	if got := zipRead(t, zr, "补全 solve/template.py"); got != pySkeleton {
		t.Errorf("template.py = %q", got)
	}

	// Import into a fresh bank and check they came back.
	h2 := newHarness(t)
	status, raw = h2.postZip("/api/teacher/problems/import", zipBytesFrom(t, zr))
	h2.mustJSON(status, raw, nil)
	var back store.Problem
	status, raw = h2.do(http.MethodGet, "/api/teacher/problems/1", nil, true)
	h2.mustJSON(status, raw, &back)
	if back.Templates["cpp"] != cppSkeleton || back.Templates["python"] != pySkeleton {
		t.Errorf("导入后框架不对: %+v", back.Templates)
	}
}

// A framework is part of the question, not the answer, so it travels even with
// a 「不含数据」 export.
func TestTemplatesTravelEvenWithoutData(t *testing.T) {
	h := newHarness(t)
	status, raw := h.do(http.MethodPost, "/api/teacher/problems", map[string]any{
		"title": "补全 solve", "templates": map[string]string{"cpp": cppSkeleton},
	}, true)
	h.mustJSON(status, raw, nil)

	status, zr := h.getZip("/api/teacher/problems/export.zip?data=0")
	if status != http.StatusOK {
		t.Fatalf("HTTP %d", status)
	}
	if zipRead(t, zr, "补全 solve/template.cpp") != cppSkeleton {
		t.Error("不含数据的导出里没有代码框架")
	}
}
