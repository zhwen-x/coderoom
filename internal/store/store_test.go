package store

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"coderoom/internal/protocol"
)

// itoa keeps the hand-built legacy paths in the tests below readable.
func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func seedProblem(t *testing.T, s *Store, title string, cases int) int64 {
	t.Helper()
	ctx := context.Background()
	p := &Problem{Title: title, TimeLimitMS: 1000, MemoryLimitMB: 256}
	id, err := s.CreateProblem(ctx, p)
	if err != nil {
		t.Fatalf("create problem: %v", err)
	}
	in := make([]TestcaseInput, 0, cases)
	for i := 0; i < cases; i++ {
		in = append(in, TestcaseInput{Input: "1 2\n", Output: "3\n", Score: 10})
	}
	if cases > 0 {
		if err := s.ReplaceTestcases(ctx, id, in); err != nil {
			t.Fatalf("replace testcases: %v", err)
		}
	}
	return id
}

func TestProblemRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	p := &Problem{
		Title:         "A+B",
		DescriptionMD: "求和",
		Samples:       []protocol.Sample{{Input: "1 2", Output: "3"}},
		Tags:          []string{"入门", "顺序"},
		Languages:     []string{"cpp", "python"},
	}
	id, err := s.CreateProblem(ctx, p)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := s.GetProblem(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Title != "A+B" || len(got.Samples) != 1 || got.Samples[0].Output != "3" {
		t.Errorf("round trip lost data: %+v", got)
	}
	if len(got.Tags) != 2 || got.Tags[0] != "入门" {
		t.Errorf("tags round trip: %v", got.Tags)
	}
	// Defaults must be applied for fields the teacher left blank.
	if got.TimeLimitMS != 1000 || got.MemoryLimitMB != 256 || got.ScoreMode != ScoreModeSum {
		t.Errorf("defaults not applied: %+v", got)
	}
}

func TestReplaceTestcasesIsAFullReplacement(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	id := seedProblem(t, s, "P", 3)

	if cases, _ := s.ListTestcases(ctx, id); len(cases) != 3 {
		t.Fatalf("got %d cases, want 3", len(cases))
	}
	// Replacing with fewer cases must drop the extras, not merge.
	if err := s.ReplaceTestcases(ctx, id, []TestcaseInput{{Input: "x", Output: "y", Score: 5}}); err != nil {
		t.Fatal(err)
	}
	cases, _ := s.ListTestcases(ctx, id)
	if len(cases) != 1 || cases[0].Score != 5 || cases[0].Idx != 1 {
		t.Fatalf("replacement left stale cases: %+v", cases)
	}

	p, _ := s.GetProblem(ctx, id)
	if p.CaseCount != 1 || p.CaseScore != 5 {
		t.Errorf("derived counts stale: count=%d score=%d", p.CaseCount, p.CaseScore)
	}
}

func TestExamGatesByState(t *testing.T) {
	now := int64(1_000_000)
	start := now - 1000
	future := now + 60_000

	cases := []struct {
		name     string
		exam     Exam
		unlocked bool
	}{
		{"练习已发布即开放", Exam{Type: protocol.ExamTypePractice, State: protocol.ExamStatePublished}, true},
		{"练习草稿不开放", Exam{Type: protocol.ExamTypePractice, State: protocol.ExamStateDraft}, false},
		{"考试已发布但未开考", Exam{Type: protocol.ExamTypeExam, State: protocol.ExamStatePublished}, false},
		{"考试进行中且已到时间", Exam{Type: protocol.ExamTypeExam, State: protocol.ExamStateRunning, StartAt: &start}, true},
		{"考试进行中但未到开始时间", Exam{Type: protocol.ExamTypeExam, State: protocol.ExamStateRunning, StartAt: &future}, false},
		{"考试已结束", Exam{Type: protocol.ExamTypeExam, State: protocol.ExamStateEnded}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := tc.exam.PaperUnlocked(now)
			if got != tc.unlocked {
				t.Fatalf("PaperUnlocked = %v (%s), want %v", got, reason, tc.unlocked)
			}
			if !got && reason == "" {
				t.Error("locked paper with no explanation for the student")
			}
		})
	}
}

func TestExamDeadlineAndSubmissionWindow(t *testing.T) {
	start := int64(1_000_000)
	e := Exam{
		Type: protocol.ExamTypeExam, State: protocol.ExamStateRunning,
		StartAt: &start, DurationMin: 60,
	}
	d := e.Deadline()
	if d == nil || *d != start+60*60_000 {
		t.Fatalf("deadline derived from duration = %v", d)
	}
	if ok, _ := e.AcceptsSubmissions(start + 1000); !ok {
		t.Error("should accept inside the window")
	}
	if ok, reason := e.AcceptsSubmissions(*d + 1); ok {
		t.Error("must reject after the deadline")
	} else if reason == "" {
		t.Error("rejection needs a reason")
	}

	// An explicit end time wins over the derived one.
	end := start + 1000
	e.EndAt = &end
	if got := e.Deadline(); got == nil || *got != end {
		t.Errorf("explicit end_at should win, got %v", got)
	}
}

func TestLoginResumesSessionAndFlagsMachineChange(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pid := seedProblem(t, s, "P", 2)

	e := &Exam{Name: "练习", Type: protocol.ExamTypePractice, State: protocol.ExamStatePublished}
	if err := s.CreateExam(ctx, e, []PaperItemInput{{ProblemID: pid, Score: 20}}); err != nil {
		t.Fatal(err)
	}

	first, err := s.Login(ctx, &Session{
		ExamID: e.ID, StudentNo: "2023", Name: "张三", MachineName: "PC-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.PrevMachine != "" {
		t.Error("first login should not report a machine change")
	}

	// Re-login on the same machine resumes rather than creating a second row.
	same, err := s.Login(ctx, &Session{
		ExamID: e.ID, StudentNo: "2023", Name: "张三", MachineName: "PC-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	if same.Session.ID != first.Session.ID {
		t.Errorf("re-login created a new session %d (was %d)", same.Session.ID, first.Session.ID)
	}
	if same.Session.Token == first.Session.Token {
		t.Error("token should be rotated on re-login")
	}
	// The old token must stop working, or a copied token would stay valid.
	if _, err := s.SessionByToken(ctx, first.Session.Token); err == nil {
		t.Error("the previous token is still accepted")
	}

	moved, err := s.Login(ctx, &Session{
		ExamID: e.ID, StudentNo: "2023", Name: "张三", MachineName: "PC-99",
	})
	if err != nil {
		t.Fatal(err)
	}
	if moved.PrevMachine != "PC-01" {
		t.Errorf("machine change not reported, got %q", moved.PrevMachine)
	}

	if list, _ := s.ListSessions(ctx, e.ID); len(list) != 1 {
		t.Errorf("got %d sessions for one student, want 1", len(list))
	}
}

func TestPaperForStudentPrefersPerStudentPaper(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a := seedProblem(t, s, "班级卷题", 1)
	b := seedProblem(t, s, "个人卷题", 1)

	e := &Exam{Name: "考试", Type: protocol.ExamTypeExam, State: protocol.ExamStateRunning}
	if err := s.CreateExam(ctx, e, []PaperItemInput{{ProblemID: a, Score: 10}}); err != nil {
		t.Fatal(err)
	}

	got, err := s.PaperForStudent(ctx, e.ID, "2023")
	if err != nil {
		t.Fatal(err)
	}
	if got.Scope != "class" || got.Items[0].ProblemID != a {
		t.Fatalf("expected the class paper, got %+v", got)
	}

	_ = b // a per-student paper is generated in M2; the lookup above is what it will hit
}

func TestSubmissionSnapshotsAccumulateAndDedup(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pid := seedProblem(t, s, "P", 2)
	e := &Exam{Name: "练习", Type: protocol.ExamTypePractice, State: protocol.ExamStatePublished}
	if err := s.CreateExam(ctx, e, []PaperItemInput{{ProblemID: pid, Score: 20}}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Login(ctx, &Session{ExamID: e.ID, StudentNo: "2023", Name: "张三"})
	if err != nil {
		t.Fatal(err)
	}
	sess := res.Session

	for i, code := range []string{"v1", "v2", "v3"} {
		sub := &Submission{
			SessionID: sess.ID, ExamID: e.ID, StudentNo: "2023",
			ProblemID: pid, Language: "cpp", Kind: protocol.KindSnapshot,
		}
		if err := s.SaveSubmission(ctx, sub, code); err != nil {
			t.Fatal(err)
		}
		if sub.Seq != i+1 {
			t.Errorf("seq = %d, want %d", sub.Seq, i+1)
		}
	}

	// LatestHash is what lets the server skip an unchanged snapshot.
	h, err := s.LatestHash(ctx, sess.ID, pid)
	if err != nil {
		t.Fatal(err)
	}
	if h != HashCode("v3") {
		t.Errorf("LatestHash did not track the newest snapshot")
	}

	// Every version is kept: that archive is the editing timeline.
	tl, err := s.SnapshotTimeline(ctx, sess.ID, pid)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl) != 3 {
		t.Errorf("timeline has %d entries, want 3", len(tl))
	}

	drafts, err := s.LatestDrafts(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 1 || drafts[0].Code != "v3" {
		t.Errorf("draft recovery returned %+v", drafts)
	}
}

func TestJudgeQueueClaimIsExclusiveAndRecoverable(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pid := seedProblem(t, s, "P", 1)
	e := &Exam{Name: "练习", Type: protocol.ExamTypePractice, State: protocol.ExamStatePublished}
	if err := s.CreateExam(ctx, e, []PaperItemInput{{ProblemID: pid, Score: 10}}); err != nil {
		t.Fatal(err)
	}
	res, _ := s.Login(ctx, &Session{ExamID: e.ID, StudentNo: "2023", Name: "张三"})

	sub := &Submission{
		SessionID: res.Session.ID, ExamID: e.ID, StudentNo: "2023",
		ProblemID: pid, Language: "cpp", Kind: protocol.KindFinal,
	}
	if err := s.SaveSubmission(ctx, sub, "code"); err != nil {
		t.Fatal(err)
	}
	if err := s.Enqueue(ctx, sub.ID, 5); err != nil {
		t.Fatal(err)
	}

	task, err := s.ClaimTask(ctx, "w1")
	if err != nil || task == nil {
		t.Fatalf("claim: task=%v err=%v", task, err)
	}
	// A second worker must not get the same task.
	if again, err := s.ClaimTask(ctx, "w2"); err != nil || again != nil {
		t.Fatalf("second claim got task=%v err=%v, want nil", again, err)
	}

	// Simulating a crash: the task is stuck in 'running' and must be requeued.
	n, err := s.RequeueStaleTasks(ctx)
	if err != nil || n != 1 {
		t.Fatalf("requeue returned %d, %v", n, err)
	}
	if recovered, err := s.ClaimTask(ctx, "w3"); err != nil || recovered == nil {
		t.Fatalf("task not recoverable after restart: %v %v", recovered, err)
	}
}

func TestExamScoresKeepsBestFinalPerProblem(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pid := seedProblem(t, s, "P", 3)
	e := &Exam{Name: "练习", Type: protocol.ExamTypePractice, State: protocol.ExamStatePublished, AllowRejudge: true}
	if err := s.CreateExam(ctx, e, []PaperItemInput{{ProblemID: pid, Score: 25}}); err != nil {
		t.Fatal(err)
	}
	res, _ := s.Login(ctx, &Session{ExamID: e.ID, StudentNo: "2023", Name: "张三"})

	// Three attempts: 10, then 30 (best), then 20. The best must win even
	// though it is not the most recent.
	for _, score := range []int{10, 30, 20} {
		sub := &Submission{
			SessionID: res.Session.ID, ExamID: e.ID, StudentNo: "2023",
			ProblemID: pid, Language: "cpp", Kind: protocol.KindFinal,
		}
		if err := s.SaveSubmission(ctx, sub, "code-"+string(rune('a'+score))); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveJudgeResult(ctx, &JudgeResult{
			SubmissionID: sub.ID, Verdict: protocol.VerdictWA,
			Score: score, MaxScore: 30,
		}); err != nil {
			t.Fatal(err)
		}
	}

	rows, err := s.ExamScores(ctx, e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d score rows, want 1", len(rows))
	}
	if rows[0].Score != 30 {
		t.Errorf("best score = %d, want 30", rows[0].Score)
	}
}

func TestEventsAreRecordedWithBothClocks(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	examID := int64(7)
	if err := s.LogEvent(ctx, nil, &examID, "2023", protocol.Event{
		Type:       protocol.EvUSBInserted,
		Severity:   protocol.SevAlert,
		ClientTime: 123,
		Payload:    map[string]any{"drive": "E:"},
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.QueryEvents(ctx, EventQuery{ExamID: examID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d events, want 1", len(rows))
	}
	ev := rows[0]
	if ev.ClientTime != 123 {
		t.Error("client-reported time not preserved")
	}
	if ev.ServerTime == 0 {
		t.Error("server time must always be stamped; the client clock is untrusted")
	}
	if ev.Payload["drive"] != "E:" {
		t.Errorf("payload lost: %+v", ev.Payload)
	}
}

func TestSanitizeRejectsPathTraversal(t *testing.T) {
	// Student numbers come from an untrusted client and become path elements.
	for _, in := range []string{"../../etc", "a/b", `c\d`, "..", ""} {
		got := sanitize(in)
		for _, bad := range []string{"/", `\`, ".."} {
			if got == bad || (len(got) >= 2 && got[:2] == "..") {
				t.Errorf("sanitize(%q) = %q, still traversal-capable", in, got)
			}
		}
		if got == "" {
			t.Errorf("sanitize(%q) returned empty", in)
		}
	}
}

// ------------------------------------------------- 数据目录被搬走以后 (路径)

// copyTree duplicates a data directory the way a teacher copies 考场数据 to
// another machine: same contents, different absolute path.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The bug this exists for: 考试、题库、成绩 all survived a move because they
// live in the database, while every path to a *file* broke - submitted code
// could not be opened, 查重 and 回放 had nothing to read, and a re-judge would
// have failed on missing test data.
func TestDataDirSurvivesBeingMoved(t *testing.T) {
	ctx := context.Background()
	first := t.TempDir()

	st, err := Open(first)
	if err != nil {
		t.Fatal(err)
	}
	p := &Problem{Title: "A+B", TimeLimitMS: 1000, MemoryLimitMB: 256,
		Languages: []string{"cpp"}}
	if _, err := st.CreateProblem(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceTestcases(ctx, p.ID, []TestcaseInput{
		{Input: "1 2\n", Output: "3\n", Score: 10},
	}); err != nil {
		t.Fatal(err)
	}
	exam := &Exam{Name: "期末", Type: "exam", State: "running"}
	if err := st.CreateExam(ctx, exam, []PaperItemInput{{ProblemID: p.ID, Score: 100}}); err != nil {
		t.Fatal(err)
	}
	res, err := st.Login(ctx, &Session{ExamID: exam.ID, StudentNo: "2301", Name: "张三"})
	if err != nil {
		t.Fatal(err)
	}
	const code = "int main(){return 0;}"
	sub := &Submission{SessionID: res.Session.ID, ExamID: exam.ID, StudentNo: "2301",
		ProblemID: p.ID, Language: "cpp", Kind: "final"}
	if err := st.SaveSubmission(ctx, sub, code); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Move it: same bytes, new absolute path, old one gone.
	second := t.TempDir()
	copyTree(t, first, second)
	if err := os.RemoveAll(first); err != nil {
		t.Fatal(err)
	}

	moved, err := Open(second)
	if err != nil {
		t.Fatal(err)
	}
	defer moved.Close()

	got, err := moved.GetSubmission(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	read, err := moved.ReadSubmissionCode(got)
	if err != nil {
		t.Fatalf("搬到新目录后读不到提交的代码: %v", err)
	}
	if read != code {
		t.Errorf("读到的代码不对: %q", read)
	}
	// 查重与回放走的是同一条读取路径，但它们是按会话查的，一并确认。
	drafts, err := moved.LatestDrafts(ctx, res.Session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 1 || drafts[0].Code != code {
		t.Errorf("搬家后草稿读不回来: %+v", drafts)
	}
	// 判题要用的测试数据同样不能断。
	cases, err := moved.ListTestcases(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 1 {
		t.Fatalf("测试数据丢了: %+v", cases)
	}
	if b, err := os.ReadFile(cases[0].InputPath); err != nil || string(b) != "1 2\n" {
		t.Errorf("搬家后打不开测试数据 %q: %v", cases[0].InputPath, err)
	}
	// 存进库里的应当是相对路径，否则下一次搬家又会断。
	var stored string
	if err := moved.db.QueryRow(
		`SELECT code_path FROM submissions WHERE id=?`, sub.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if filepath.IsAbs(stored) {
		t.Errorf("库里存的仍是绝对路径: %q", stored)
	}
}

// A database written by a build that stored absolute paths has to be repaired
// on open, including one written on Windows and opened somewhere else.
func TestRepairsAbsolutePathsFromOlderBuilds(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := &Problem{Title: "A+B", TimeLimitMS: 1000, MemoryLimitMB: 256,
		Languages: []string{"cpp"}}
	if _, err := st.CreateProblem(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceTestcases(ctx, p.ID, []TestcaseInput{{Input: "1\n", Output: "1\n"}}); err != nil {
		t.Fatal(err)
	}
	exam := &Exam{Name: "期末", Type: "exam", State: "running"}
	if err := st.CreateExam(ctx, exam, []PaperItemInput{{ProblemID: p.ID, Score: 100}}); err != nil {
		t.Fatal(err)
	}
	res, err := st.Login(ctx, &Session{ExamID: exam.ID, StudentNo: "2301", Name: "张三"})
	if err != nil {
		t.Fatal(err)
	}
	const code = "int main(){}"
	sub := &Submission{SessionID: res.Session.ID, ExamID: exam.ID, StudentNo: "2301",
		ProblemID: p.ID, Language: "cpp", Kind: "final"}
	if err := st.SaveSubmission(ctx, sub, code); err != nil {
		t.Fatal(err)
	}

	// Put the rows back the way the old build wrote them: the same files, named
	// by a Windows absolute path under a data directory that does not exist
	// here. Built from the paths actually in the database rather than from a
	// hand-written layout, so this keeps testing the repair and not the
	// directory naming of whichever build wrote them.
	const oldRoot = `D:\机房\coderoom-data\`
	for _, q := range []string{
		`UPDATE submissions SET code_path = ? || replace(code_path, '/', '\')`,
		`UPDATE testcases SET input_path = ? || replace(input_path, '/', '\'),
		                      output_path = ? || replace(output_path, '/', '\')`,
	} {
		args := []any{oldRoot}
		if strings.Contains(q, "output_path") {
			args = append(args, oldRoot)
		}
		if _, err := st.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	repaired, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer repaired.Close()

	got, err := repaired.GetSubmission(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if read, err := repaired.ReadSubmissionCode(got); err != nil || read != code {
		t.Errorf("旧库里的绝对路径没有被修复: %v / %q", err, read)
	}
	cases, err := repaired.ListTestcases(ctx, p.ID)
	if err != nil || len(cases) != 1 {
		t.Fatalf("测试数据: %v / %+v", err, cases)
	}
	if b, err := os.ReadFile(cases[0].InputPath); err != nil || string(b) != "1\n" {
		t.Errorf("旧库里的测试数据路径没有被修复 %q: %v", cases[0].InputPath, err)
	}
}

func TestTailFrom(t *testing.T) {
	for _, tc := range []struct {
		in, marker, want string
		ok               bool
	}{
		{`D:\lab\coderoom-data\submissions\1\2301\7\final-001.cpp`, "submissions",
			"submissions/1/2301/7/final-001.cpp", true},
		{"/srv/coderoom-data/problems/7/1.in", "problems", "problems/7/1.in", true},
		// 数据目录自己就在一个同名文件夹里：取最后一次出现的那个。
		{`D:\submissions\coderoom-data\submissions\1\2301\7\final-001.cpp`, "submissions",
			"submissions/1/2301/7/final-001.cpp", true},
		// 已经是相对路径：不要动。
		{"submissions/1/2301/7/final-001.cpp", "submissions", "", false},
		// 认不出来：宁可不动，也不要指向一个不存在的地方。
		{"/var/tmp/whatever.cpp", "submissions", "", false},
		{"", "submissions", "", false},
	} {
		got, ok := tailFrom(tc.in, tc.marker)
		if got != tc.want || ok != tc.ok {
			t.Errorf("tailFrom(%q, %q) = %q,%v；应为 %q,%v",
				tc.in, tc.marker, got, ok, tc.want, tc.ok)
		}
	}
}

// looksAbsolute has to answer for the platform that *wrote* the path, not the
// one reading it: a lab database opened on a Mac for inspection, or a
// development database copied onto a lab machine.
func TestLooksAbsolute(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"", false},
		{"submissions/1/2301/7/final-001.cpp", false},
		{"/srv/coderoom-data/problems/7/1.in", true},
		{`D:\机房\coderoom-data\submissions\1\2301\7\final-001.cpp`, true},
		{`C:/lab/coderoom-data/problems/7/1.in`, true},
		{`\\school-nas\share\coderoom-data\problems\7\1.in`, true},
	} {
		if got := looksAbsolute(tc.in); got != tc.want {
			t.Errorf("looksAbsolute(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// ------------------------------------------------- 编辑测试数据时文件被占用

func seedProblemWithCases(t *testing.T, st *Store, in, out string) int64 {
	t.Helper()
	ctx := context.Background()
	p := &Problem{Title: "A+B", TimeLimitMS: 1000, MemoryLimitMB: 256,
		Languages: []string{"cpp"}}
	if _, err := st.CreateProblem(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceTestcases(ctx, p.ID, []TestcaseInput{
		{Input: in, Output: out, Score: 100},
	}); err != nil {
		t.Fatal(err)
	}
	return p.ID
}

// A judge worker opens a test case's input file as the student program's stdin
// and holds it open for the whole run. On Windows that makes deleting the
// directory fail - and during 练习 something is nearly always being judged, so
// saving test data would report 「文件正被另一个进程使用」. Worse, the old
// implementation deleted first: os.RemoveAll carries on past a sharing
// violation, so one locked file meant the rest of the test data was deleted
// while the rows still pointed at it.
func TestReplaceTestcasesWhileAFileIsOpen(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	problemID := seedProblemWithCases(t, st, "1 2\n", "3\n")

	before, err := st.ListTestcases(ctx, problemID)
	if err != nil || len(before) != 1 {
		t.Fatalf("测试数据没存上: %v / %+v", err, before)
	}
	// Exactly what the judge does, and the reason the save used to fail.
	held, err := os.Open(before[0].InputPath)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	if err := st.ReplaceTestcases(ctx, problemID, []TestcaseInput{
		{Input: "5 6\n", Output: "11\n", Score: 100},
	}); err != nil {
		t.Fatalf("有文件被判题器占用时保存测试数据失败: %v", err)
	}

	after, err := st.ListTestcases(ctx, problemID)
	if err != nil || len(after) != 1 {
		t.Fatalf("保存后读不到测试数据: %v / %+v", err, after)
	}
	for _, c := range []struct{ path, want string }{
		{after[0].InputPath, "5 6\n"},
		{after[0].OutputPath, "11\n"},
	} {
		b, err := os.ReadFile(c.path)
		if err != nil {
			t.Errorf("新的测试数据打不开 %q: %v", c.path, err)
			continue
		}
		if string(b) != c.want {
			t.Errorf("新的测试数据内容不对 %q: %q", c.path, string(b))
		}
	}

	// The other half of writing somewhere new: a judge already running keeps
	// reading the data it started with, instead of having the answers swapped
	// underneath it halfway through.
	b, err := io.ReadAll(held)
	if err != nil {
		t.Errorf("判题器手里的那份读不下去了: %v", err)
	} else if string(b) != "1 2\n" {
		t.Errorf("判题器手里的那份内容变了: %q", string(b))
	}
}

// A replaced test data set has to outlive the save: a judge task resolves its
// paths when it is built and keeps using them through a compile and a run, so
// deleting the previous generation immediately pulled the data out from under
// anything already in flight. It is swept later, once no task could still be
// using it.
func TestReplaceTestcasesKeepsRecentGenerationsAndSweepsOldOnes(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	problemID := seedProblemWithCases(t, st, "1\n", "1\n")

	for i := 0; i < 2; i++ {
		if err := st.ReplaceTestcases(ctx, problemID, []TestcaseInput{
			{Input: "2\n", Output: "2\n", Score: 100},
		}); err != nil {
			t.Fatal(err)
		}
	}
	root := st.ProblemDir(problemID)
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) < 2 {
		t.Errorf("刚被替换的测试数据立刻就被删了，正在判的作业会读不到: %v", entries)
	}

	// Age everything except the live generation past the grace period: the
	// next save must clear them out rather than letting them pile up for ever.
	cases, err := st.ListTestcases(ctx, problemID)
	if err != nil || len(cases) != 1 {
		t.Fatalf("%v / %+v", err, cases)
	}
	live := filepath.Base(filepath.Dir(cases[0].InputPath))
	long := time.Now().Add(-staleGenerationAge - time.Hour)
	for _, e := range entries {
		if e.Name() == live {
			continue
		}
		if err := os.Chtimes(filepath.Join(root, e.Name()), long, long); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.ReplaceTestcases(ctx, problemID, []TestcaseInput{
		{Input: "3\n", Output: "3\n", Score: 100},
	}); err != nil {
		t.Fatal(err)
	}

	entries, err = os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	// What is left: the generation just written, plus the one it replaced.
	if len(entries) != 2 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("过期的测试数据目录没有被清理，剩下 %d 份: %v", len(entries), names)
	}
	cases, err = st.ListTestcases(ctx, problemID)
	if err != nil || len(cases) != 1 {
		t.Fatalf("%v / %+v", err, cases)
	}
	if b, err := os.ReadFile(cases[0].InputPath); err != nil || string(b) != "3\n" {
		t.Errorf("库里指向的测试数据不对: %v / %q", err, string(b))
	}
}
