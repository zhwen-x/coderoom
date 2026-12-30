package server

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"

	"coderoom/internal/judge"
	"coderoom/internal/protocol"
	"coderoom/internal/store"
)

// ------------------------------------------------------------------- system

type systemInfo struct {
	Version       string          `json:"version"`
	Port          int             `json:"port"`
	LocalIPs      []string        `json:"local_ips"`
	DiscoveryPort int             `json:"discovery_port"`
	Workers       int             `json:"workers"`
	JudgeQueue    string          `json:"judge_queue"`
	Toolchain     judge.Toolchain `json:"toolchain"`
	Available     map[string]bool `json:"available"`
	Override      judge.Toolchain `json:"override"`
	Options       judge.Options   `json:"options"`
	Sandbox       string          `json:"sandbox"`
	Warnings      []string        `json:"warnings"`
	// DefaultPolicy is served so the console's "restore defaults" button does
	// not need its own copy of the defaults. One definition, in Go, means the
	// button can never restore something the server would not have chosen.
	DefaultPolicy map[string]protocol.Policy `json:"default_policy"`
}

func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	tc := s.judger.Toolchain()
	avail := tc.Available()

	warnings := []string{}
	for lang, name := range map[string]string{
		protocol.LangCPP: "C++", protocol.LangC: "C", protocol.LangPython: "Python",
	} {
		if !avail[lang] {
			warnings = append(warnings,
				fmt.Sprintf("%s 不可判题：未找到编译/解释器。考试前请配置路径或放入便携工具链。", name))
		}
	}
	sort.Strings(warnings)

	writeJSON(w, http.StatusOK, systemInfo{
		Version:       ClientVersion,
		Port:          s.Port(),
		LocalIPs:      LocalIPs(),
		DiscoveryPort: s.cfg.DiscoveryPort,
		Workers:       s.cfg.Workers,
		JudgeQueue:    s.judgeStatus(r.Context()),
		Toolchain:     tc,
		Available:     avail,
		Override:      s.cfg.Toolchain,
		Options:       s.judger.Options(),
		Sandbox:       judge.SandboxDescription(),
		Warnings:      warnings,
		DefaultPolicy: map[string]protocol.Policy{
			protocol.ExamTypeExam:     protocol.DefaultPolicyFor(protocol.ExamTypeExam),
			protocol.ExamTypePractice: protocol.DefaultPolicyFor(protocol.ExamTypePractice),
		},
	})
}

// handleSetToolchain lets the teacher pin the judge to specific compilers.
// This exists because a judge whose gcc differs from the lab's IDE produces
// "compiles on my machine, CE on the server" complaints.
type toolchainSettings struct {
	GXX    string `json:"gxx"`
	GCC    string `json:"gcc"`
	Python string `json:"python"`
	CPPStd string `json:"cpp_std"`
	CStd   string `json:"c_std"`
}

func (s *Server) handleSetToolchain(w http.ResponseWriter, r *http.Request) {
	var body toolchainSettings
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求格式错误")
		return
	}
	override := judge.Toolchain{GXX: body.GXX, GCC: body.GCC, Python: body.Python}
	warnings := s.judger.SetOptions(judge.Options{CPPStd: body.CPPStd, CStd: body.CStd})
	s.judger.SetToolchain(judge.DetectToolchain(s.baseDir, override))

	s.cfg.Toolchain = override
	s.cfg.Language = s.judger.Options()
	if err := s.saveConfig(); err != nil {
		writeError(w, http.StatusInternalServerError, "config_error", err.Error())
		return
	}
	s.audit(r, "system.toolchain", "", map[string]any{
		"cpp_std": s.cfg.Language.CPPStd, "c_std": s.cfg.Language.CStd,
	})
	for _, warn := range warnings {
		s.logger.Printf("判题配置: %s", warn)
	}
	s.handleSystem(w, r)
}

// ------------------------------------------------------------------ problems

func (s *Server) handleListProblems(w http.ResponseWriter, r *http.Request) {
	list, err := s.st.ListProblems(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleCreateProblem(w http.ResponseWriter, r *http.Request) {
	var p store.Problem
	if err := readJSON(r, &p); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求格式错误")
		return
	}
	if strings.TrimSpace(p.Title) == "" {
		writeError(w, http.StatusBadRequest, "missing_title", "题目标题不能为空")
		return
	}
	if _, err := s.st.CreateProblem(r.Context(), &p); err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if err := s.st.SetTemplates(r.Context(), p.ID, p.Templates); err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.audit(r, "problem.create", fmt.Sprint(p.ID), map[string]any{"title": p.Title})
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleGetProblem(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "题目 ID 无效")
		return
	}
	p, err := s.st.GetProblem(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "题目不存在")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleUpdateProblem(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "题目 ID 无效")
		return
	}
	var p store.Problem
	if err := readJSON(r, &p); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求格式错误")
		return
	}
	p.ID = id
	if err := s.st.UpdateProblem(r.Context(), &p); errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "题目不存在")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if err := s.st.SetTemplates(r.Context(), id, p.Templates); err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.audit(r, "problem.update", fmt.Sprint(id), map[string]any{"title": p.Title})
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleDeleteProblem(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "题目 ID 无效")
		return
	}
	if err := s.st.DeleteProblem(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.audit(r, "problem.delete", fmt.Sprint(id), nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// testcaseView carries case contents inline so the teacher UI can edit them
// without a separate file-fetch round trip per case.
type testcaseView struct {
	Idx      int    `json:"idx"`
	Input    string `json:"input"`
	Output   string `json:"output"`
	Score    int    `json:"score"`
	IsSample bool   `json:"is_sample"`
}

func (s *Server) handleGetTestcases(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "题目 ID 无效")
		return
	}
	cases, err := s.st.ListTestcases(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	out := []testcaseView{}
	for _, c := range cases {
		in, _ := os.ReadFile(c.InputPath)
		exp, _ := os.ReadFile(c.OutputPath)
		out = append(out, testcaseView{
			Idx: c.Idx, Input: string(in), Output: string(exp),
			Score: c.Score, IsSample: c.IsSample,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePutTestcases(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "题目 ID 无效")
		return
	}
	var in []store.TestcaseInput
	if err := readJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求格式错误")
		return
	}
	if err := s.st.ReplaceTestcases(r.Context(), id, in); err != nil {
		writeError(w, http.StatusInternalServerError, "io_error", err.Error())
		return
	}
	s.audit(r, "problem.testcases", fmt.Sprint(id), map[string]any{"count": len(in)})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(in)})
}

// --------------------------------------------------------------------- exams

type examPayload struct {
	store.Exam
	Items []store.PaperItemInput `json:"items"`
}

// maxNoticeBytes bounds the 考试说明. It rides down with every paper fetch, so
// a teacher who pastes a whole handout in by accident would send it to every
// machine in the room on every login and reconnect. 20 KB is some 6,000
// Chinese characters - several screens of notes, and far more than anyone
// reads before an exam.
const maxNoticeBytes = 20 << 10

// checkNotice reports whether the 考试说明 in a create/update payload is
// within bounds, writing the refusal itself when it is not.
func checkNotice(w http.ResponseWriter, md string) bool {
	if len(md) <= maxNoticeBytes {
		return true
	}
	writeError(w, http.StatusRequestEntityTooLarge, "notice_too_large",
		fmt.Sprintf("考试说明过长（%d 字节，上限 %d 字节）。"+
			"它会随每次下发试卷发给每台学生机，请只写注意事项，"+
			"题目内容放在题库里。", len(md), maxNoticeBytes))
	return false
}

func (s *Server) handleListExams(w http.ResponseWriter, r *http.Request) {
	list, err := s.st.ListExams(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleCreateExam(w http.ResponseWriter, r *http.Request) {
	var payload examPayload
	if err := readJSON(r, &payload); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求格式错误")
		return
	}
	if strings.TrimSpace(payload.Name) == "" {
		writeError(w, http.StatusBadRequest, "missing_name", "名称不能为空")
		return
	}
	// An exam gets its problems either from an explicit list or from a
	// template. Per-student papers can only come from a template, since each
	// student's draw happens at their first login.
	if len(payload.Items) == 0 && payload.PaperTemplateID == nil {
		writeError(w, http.StatusBadRequest, "no_items", "请选择题目或指定组卷模板")
		return
	}
	if payload.PerStudentPaper && payload.PaperTemplateID == nil {
		writeError(w, http.StatusBadRequest, "no_template", "「每人一卷」需要先选择组卷模板")
		return
	}
	if !checkNotice(w, payload.NoticeMD) {
		return
	}
	e := payload.Exam
	if err := s.st.CreateExam(r.Context(), &e, payload.Items); err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.audit(r, "exam.create", fmt.Sprint(e.ID), map[string]any{
		"name": e.Name, "type": e.Type, "items": len(payload.Items),
	})
	writeJSON(w, http.StatusOK, e)
}

type examUpdatePayload struct {
	store.Exam
	// Items nil means "leave the paper alone"; see store.ExamEdit.
	Items *[]store.PaperItemInput `json:"items"`
	// Force confirms an edit the server refused once because it would zero
	// work students have already handed in. The refusal names what is at
	// stake; the decision is the teacher's, so it is taken in their UI and
	// sent back here rather than guessed at either end.
	Force bool `json:"force"`
}

// handleUpdateExam changes an exam that already exists, paper included.
//
// Without it the only way to fix a wrong 时长, a typo in the name or a
// mis-picked question was to delete the exam and build it again - which on an
// exam that has already run means deleting the submissions with it.
func (s *Server) handleUpdateExam(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	var payload examUpdatePayload
	if err := readJSON(r, &payload); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求格式错误")
		return
	}
	if strings.TrimSpace(payload.Name) == "" {
		writeError(w, http.StatusBadRequest, "missing_name", "名称不能为空")
		return
	}
	cur, err := s.st.GetExam(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "考试不存在")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if payload.PerStudentPaper && payload.PaperTemplateID == nil {
		writeError(w, http.StatusBadRequest, "no_template", "「每人一卷」需要先选择组卷模板")
		return
	}
	if !checkNotice(w, payload.NoticeMD) {
		return
	}
	if payload.Items != nil && len(*payload.Items) == 0 && payload.PaperTemplateID == nil {
		writeError(w, http.StatusBadRequest, "no_items", "请选择题目或指定组卷模板")
		return
	}

	// Changing where the paper comes from after students have drawn theirs
	// would leave the room sitting two different exams: the ones already
	// logged in keep the paper they drew, and nothing re-draws it for them.
	sourceChanged := payload.PerStudentPaper != cur.PerStudentPaper ||
		!sameTemplate(payload.PaperTemplateID, cur.PaperTemplateID)
	if sourceChanged {
		n, err := s.st.CountSessions(r.Context(), id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
		if n > 0 {
			writeError(w, http.StatusConflict, "paper_source_locked",
				fmt.Sprintf("已经有 %d 名学生登录过这一场，不能再改「题目来源」"+
					"（手动选题 / 组卷模板 / 每人一卷）。"+
					"已登录的学生保留他们抽到的那套卷，改来源只会让同一场里出现两种卷。"+
					"要换来源请新建一场。", n))
			return
		}
	}

	// A per-student paper is drawn per login and never read from the class
	// paper, so writing one here would look like it worked and change nothing.
	if payload.Items != nil && len(*payload.Items) > 0 && payload.PerStudentPaper {
		writeError(w, http.StatusBadRequest, "per_student_paper",
			"本场是「每人一卷」，题目由组卷模板在学生登录时各自抽取，"+
				"不能在这里直接指定题目。要改出题规则请到「组卷」里改模板。")
		return
	}

	if payload.Items != nil && !payload.Force {
		dropped, err := s.droppedWithWork(r.Context(), id, *payload.Items)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
		if len(dropped) > 0 {
			writeJSONError(w, http.StatusConflict, "drops_graded_work",
				"这次改动会把已经有学生作答的题目从试卷上拿掉，请确认后再提交。",
				map[string]any{"dropped": dropped})
			return
		}
	}

	ed := store.ExamEdit{
		Name:            strings.TrimSpace(payload.Name),
		Type:            payload.Type,
		DurationMin:     payload.DurationMin,
		RosterRequired:  payload.RosterRequired,
		Passcode:        strings.TrimSpace(payload.Passcode),
		AllowRejudge:    payload.AllowRejudge,
		AutoSubmitOnEnd: payload.AutoSubmitOnEnd,
		ScoreCap:        payload.ScoreCap,
		NoticeMD:        payload.NoticeMD,
		PaperTemplateID: payload.PaperTemplateID,
		PerStudentPaper: payload.PerStudentPaper,
		Items:           payload.Items,
	}
	updated, err := s.st.UpdateExam(r.Context(), id, ed)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "考试不存在")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	detail := map[string]any{"name": updated.Name, "type": updated.Type}
	if payload.Items != nil {
		detail["items"] = len(*payload.Items)
	}
	if cur.ShowResults && !updated.ShowResults {
		detail["results_hidden"] = true
	}
	s.audit(r, "exam.update", fmt.Sprint(id), detail)
	s.handleGetExam(w, r)
}

func sameTemplate(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// droppedProblem is one question an edit would take off the paper although
// students have already handed work in for it.
type droppedProblem struct {
	ProblemID   int64  `json:"problem_id"`
	Title       string `json:"title"`
	Submissions int    `json:"submissions"`
}

// droppedWithWork lists the questions that are on the paper now, have
// submissions, and would not be on the paper after this edit.
func (s *Server) droppedWithWork(ctx context.Context, examID int64,
	items []store.PaperItemInput) ([]droppedProblem, error) {

	counts, err := s.st.FinalSubmissionCounts(ctx, examID)
	if err != nil {
		return nil, err
	}
	if len(counts) == 0 {
		return nil, nil
	}
	keep := map[int64]bool{}
	for _, it := range items {
		keep[it.ProblemID] = true
	}
	paper, err := s.st.PaperForStudent(ctx, examID, "")
	if err != nil {
		// No paper to drop anything from.
		return nil, nil
	}
	var out []droppedProblem
	for _, it := range paper.Items {
		if keep[it.ProblemID] || counts[it.ProblemID] == 0 {
			continue
		}
		d := droppedProblem{ProblemID: it.ProblemID, Submissions: counts[it.ProblemID]}
		if p, err := s.st.GetProblem(ctx, it.ProblemID); err == nil {
			d.Title = p.Title
		}
		out = append(out, d)
	}
	return out, nil
}

// examDetail bundles everything the teacher's exam page needs in one request.// examDetail bundles everything the teacher's exam page needs in one request.
type examDetail struct {
	*store.Exam
	Items []examDetailItem `json:"items"`
}

type examDetailItem struct {
	Idx       int    `json:"idx"`
	ProblemID int64  `json:"problem_id"`
	Title     string `json:"title"`
	Score     int    `json:"score"`
	CaseCount int    `json:"case_count"`
}

func (s *Server) handleGetExam(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	e, err := s.st.GetExam(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "考试不存在")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	detail := examDetail{Exam: e, Items: []examDetailItem{}}
	if e.PerStudentPaper {
		// There is no single paper to show: every student draws their own.
		// The template preview is where the teacher inspects the rules.
		writeJSON(w, http.StatusOK, detail)
		return
	}
	if paper, err := s.st.PaperForStudent(r.Context(), id, ""); err == nil {
		for _, it := range paper.Items {
			dit := examDetailItem{Idx: it.Idx, ProblemID: it.ProblemID, Score: it.Score}
			if p, err := s.st.GetProblem(r.Context(), it.ProblemID); err == nil {
				dit.Title = p.Title
				dit.CaseCount = p.CaseCount
			}
			detail.Items = append(detail.Items, dit)
		}
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleDeleteExam(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	if err := s.st.DeleteExam(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.audit(r, "exam.delete", fmt.Sprint(id), nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSetExamState(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	var body struct {
		State string `json:"state"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求格式错误")
		return
	}
	valid := map[string]bool{
		protocol.ExamStateDraft: true, protocol.ExamStatePublished: true,
		protocol.ExamStateRunning: true, protocol.ExamStateEnded: true,
		protocol.ExamStateJudging: true, protocol.ExamStateGraded: true,
	}
	if !valid[body.State] {
		writeError(w, http.StatusBadRequest, "bad_state", "状态无效")
		return
	}
	if err := s.st.SetExamState(r.Context(), id, body.State); err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.audit(r, "exam.state", fmt.Sprint(id), map[string]any{"state": body.State})
	// Ending by hand has to leave the same records behind as ending on the
	// clock, or 「结束时自动提交」 would quietly mean "only if you let it run
	// out" - and a teacher ending an exam a minute early is the normal case,
	// not the exception.
	if body.State == protocol.ExamStateEnded {
		if exam, err := s.st.GetExam(r.Context(), id); err == nil {
			s.onExamEnded(r.Context(), exam)
		}
	}
	s.handleGetExam(w, r)
}

// handleSetExamLanguages changes which languages this exam accepts. Separate
// from the create call because a teacher decides 「这场改用 Python」 late often
// enough that rebuilding the exam to change it would be absurd.
func (s *Server) handleSetExamLanguages(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	var body struct {
		Languages []string `json:"languages"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求格式错误")
		return
	}
	langs, err := s.st.SetExamLanguages(r.Context(), id, body.Languages)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "考试不存在")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.audit(r, "exam.languages", fmt.Sprint(id), map[string]any{"languages": langs})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "languages": langs})
}

func (s *Server) handleSetExamPaper(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	var items []store.PaperItemInput
	if err := readJSON(r, &items); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求格式错误")
		return
	}
	if len(items) == 0 {
		writeError(w, http.StatusBadRequest, "no_items", "请至少选择一道题目")
		return
	}
	// Same guard as the full edit. Two ways to replace a paper must not mean
	// one that warns and one that does not: this endpoint takes a bare array
	// and has nowhere to put a force flag, so it refuses outright and points
	// at the one that can ask.
	dropped, err := s.droppedWithWork(r.Context(), id, items)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if len(dropped) > 0 {
		writeJSONError(w, http.StatusConflict, "drops_graded_work",
			"这次改动会把已经有学生作答的题目从试卷上拿掉，请在「修改信息/题目」里确认后再提交。",
			map[string]any{"dropped": dropped})
		return
	}
	if err := s.st.ReplaceClassPaper(r.Context(), id, items); err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.audit(r, "exam.paper", fmt.Sprint(id), map[string]any{"items": len(items)})
	s.handleGetExam(w, r)
}

// handleJudgeExam queues the latest final submission of every student+problem.
// Submissions are normally judged as they arrive; this is the teacher's
// explicit "(re)judge everything", needed after fixing test data.
func (s *Server) handleJudgeExam(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	n, err := s.st.EnqueueExamFinals(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	// 判题中 says where the exam is in its life, not what the judge queue is
	// doing, so only an exam that has already finished may be moved into it.
	//
	// An exam or practice that is still open stays open. Fixing the test data
	// and pressing 全部重判 is a normal thing to do in the middle of a practice,
	// and marking the session 判题中 closed it: 判题中 is not an open state, so
	// every client in the room auto-handed-in and dropped back to the login
	// screen, nobody could log in again, and the dashboard stopped recording
	// heartbeats - all from a button whose job is to re-run the judge.
	if n > 0 {
		if exam, err := s.st.GetExam(r.Context(), id); err == nil && !exam.IsOpen() {
			_ = s.st.SetExamState(r.Context(), id, protocol.ExamStateJudging)
		}
	}
	s.audit(r, "exam.judge", fmt.Sprint(id), map[string]any{"queued": n})
	writeJSON(w, http.StatusOK, map[string]any{"queued": n})
}

func (s *Server) handleReleaseResults(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	var body struct {
		Show bool `json:"show"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求格式错误")
		return
	}
	if err := s.st.SetShowResults(r.Context(), id, body.Show); err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.audit(r, "exam.release", fmt.Sprint(id), map[string]any{"show": body.Show})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "show": body.Show})
}

func (s *Server) handleExamSubmissions(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	kind := r.URL.Query().Get("kind")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	rows, err := s.st.ListSubmissionRows(r.Context(), id, kind, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

// ------------------------------------------------------------------- scores

type scoreCell struct {
	SubmissionID int64  `json:"submission_id"`
	Verdict      string `json:"verdict"`
	CaseScore    int    `json:"case_score"`
	CaseMax      int    `json:"case_max"`
	PaperScore   int    `json:"paper_score"`
	Scaled       int    `json:"scaled"`
	Language     string `json:"language"`
	TimeMS       int    `json:"time_ms"`
	// PromotedBy says this score came from a snapshot promoted into a
	// submission rather than from the student pressing 提交: "teacher" for a
	// repair made by hand in 对账, "auto" for the exam's own 「结束时自动提交」
	// rule. Empty otherwise.
	PromotedBy string `json:"promoted_by,omitempty"`
}

type scoreRow struct {
	StudentNo string `json:"student_no"`
	Name      string `json:"name"`
	Class     string `json:"class"`
	// Total is the mark that counts: the sum of the cells, then capped.
	// Everything downstream prints this, so the cap cannot be forgotten by a
	// consumer that only knows about one field.
	Total int `json:"total"`
	// RawTotal is that sum before the cap. Carried because 「分数的来路永远写在
	// 分数旁边」: a 100 that is really a 112 has to say so, or a teacher
	// comparing two students who both show 100 has no way to tell them apart.
	// Equal to Total when nothing was capped.
	RawTotal int                  `json:"raw_total"`
	Capped   bool                 `json:"capped"`
	Cells    map[string]scoreCell `json:"cells"`
}

type scoresResponse struct {
	ExamID   int64  `json:"exam_id"`
	ExamName string `json:"exam_name"`
	// TotalScore is what the paper is worth - the sum of its questions - which
	// stays what it is whether or not a cap is set. ScoreCap is the ceiling on
	// the mark, 0 for none; the two differ on purpose when a paper carries
	// more than the exam is worth.
	TotalScore int              `json:"total_score"`
	ScoreCap   int              `json:"score_cap"`
	Problems   []examDetailItem `json:"problems"`
	Rows       []scoreRow       `json:"rows"`
}

// buildScores assembles the gradebook.
//
// Two score scales meet here. Judge results are in test-case scale (intrinsic
// to the problem, e.g. 5 cases x 10 = 50). The paper assigns a weight per
// problem (e.g. this problem is worth 25 marks in this exam). The cell's
// Scaled value converts the former into the latter, which keeps test data
// independent of how any particular exam weights a problem.
func (s *Server) buildScores(r *http.Request, examID int64) (*scoresResponse, error) {
	exam, err := s.st.GetExam(r.Context(), examID)
	if err != nil {
		return nil, err
	}
	resp := &scoresResponse{
		ExamID:   exam.ID,
		ExamName: exam.Name,
		ScoreCap: exam.ScoreCap,
		Problems: []examDetailItem{},
		Rows:     []scoreRow{},
	}

	paperScore := map[int64]int{}
	if paper, err := s.st.PaperForStudent(r.Context(), examID, ""); err == nil {
		for _, it := range paper.Items {
			dit := examDetailItem{Idx: it.Idx, ProblemID: it.ProblemID, Score: it.Score}
			if p, err := s.st.GetProblem(r.Context(), it.ProblemID); err == nil {
				dit.Title = p.Title
				dit.CaseCount = p.CaseCount
			}
			resp.Problems = append(resp.Problems, dit)
			paperScore[it.ProblemID] = it.Score
			resp.TotalScore += it.Score
		}
	}

	// Rows are seeded from sessions so a student who logged in but submitted
	// nothing still appears (with zeros) instead of vanishing.
	sessions, err := s.st.ListSessions(r.Context(), examID)
	if err != nil {
		return nil, err
	}
	byStudent := map[string]*scoreRow{}
	for _, sess := range sessions {
		byStudent[sess.StudentNo] = &scoreRow{
			StudentNo: sess.StudentNo,
			Name:      sess.Name,
			Class:     sess.Class,
			Cells:     map[string]scoreCell{},
		}
	}

	best, err := s.st.ExamScores(r.Context(), examID)
	if err != nil {
		return nil, err
	}
	for _, b := range best {
		row, ok := byStudent[b.StudentNo]
		if !ok {
			row = &scoreRow{
				StudentNo: b.StudentNo, Name: b.Name, Class: b.Class,
				Cells: map[string]scoreCell{},
			}
			byStudent[b.StudentNo] = row
		}
		ps := paperScore[b.ProblemID]
		scaled := 0
		if b.MaxScore > 0 {
			scaled = int(float64(ps)*float64(b.Score)/float64(b.MaxScore) + 0.5)
		}
		row.Cells[fmt.Sprint(b.ProblemID)] = scoreCell{
			SubmissionID: b.SubmissionID,
			Verdict:      b.Verdict,
			CaseScore:    b.Score,
			CaseMax:      b.MaxScore,
			PaperScore:   ps,
			Scaled:       scaled,
			Language:     b.Language,
			TimeMS:       b.TimeMS,
			PromotedBy:   b.PromotedBy,
		}
		row.Total += scaled
	}

	// The cap, applied in exactly one place so that the gradebook, the CSV and
	// the archive's summary cannot disagree about what a student scored.
	for _, row := range byStudent {
		row.RawTotal = row.Total
		if resp.ScoreCap > 0 && row.Total > resp.ScoreCap {
			row.Total = resp.ScoreCap
			row.Capped = true
		}
		resp.Rows = append(resp.Rows, *row)
	}
	sort.Slice(resp.Rows, func(i, j int) bool {
		if resp.Rows[i].Class != resp.Rows[j].Class {
			return resp.Rows[i].Class < resp.Rows[j].Class
		}
		return resp.Rows[i].StudentNo < resp.Rows[j].StudentNo
	})
	return resp, nil
}

// totalHeader names the total column, saying both numbers when they differ:
// what the paper carries and what the mark can reach.
func totalHeader(resp *scoresResponse) string {
	if resp.ScoreCap > 0 {
		return fmt.Sprintf("总分 (上限 %d分)", resp.ScoreCap)
	}
	return fmt.Sprintf("总分 (%d分)", resp.TotalScore)
}

func (s *Server) handleExamScores(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	resp, err := s.buildScores(r, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleExamScoresCSV(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	resp, err := s.buildScores(r, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="scores-%d.csv"`, id))
	// Excel on Windows reads a BOM-less UTF-8 CSV as the local ANSI codepage
	// and mangles every Chinese name, so the BOM is required, not cosmetic.
	_, _ = w.Write([]byte{0xEF, 0xBB, 0xBF})

	cw := csv.NewWriter(w)
	defer cw.Flush()

	header := []string{"班级", "学号", "姓名"}
	for _, p := range resp.Problems {
		header = append(header, fmt.Sprintf("第%d题 %s (%d分)", p.Idx, p.Title, p.Score))
	}
	header = append(header, totalHeader(resp))
	if resp.ScoreCap > 0 {
		// Its own column rather than a note in the cell: a teacher sorts and
		// filters this file in Excel, and "100" that is really 112 has to be
		// a number they can see, not prose they have to read.
		header = append(header, fmt.Sprintf("封顶前总分 (卷面 %d分)", resp.TotalScore))
	}
	// A score that did not come from the student pressing 提交 has to say so
	// where the score is read, not only in the exported code bundle. One
	// column rather than a mark inside a cell: a teacher sorting or filtering
	// in Excel can then see at a glance whose marks came from a promotion.
	header = append(header, "补交说明")
	_ = cw.Write(header)

	for _, row := range resp.Rows {
		rec := []string{row.Class, row.StudentNo, row.Name}
		var promoted []string
		for _, p := range resp.Problems {
			cell, ok := row.Cells[fmt.Sprint(p.ProblemID)]
			if !ok {
				rec = append(rec, "")
				continue
			}
			rec = append(rec, fmt.Sprintf("%d (%s)", cell.Scaled, cell.Verdict))
			if note := promotedShort(cell.PromotedBy); note != "" {
				promoted = append(promoted, fmt.Sprintf("第%d题%s", p.Idx, note))
			}
		}
		rec = append(rec, strconv.Itoa(row.Total))
		if resp.ScoreCap > 0 {
			rec = append(rec, strconv.Itoa(row.RawTotal))
		}
		rec = append(rec, strings.Join(promoted, "；"))
		_ = cw.Write(rec)
	}
}

// promotedShort names the origin of a score in the few characters a
// spreadsheet cell can carry.
func promotedShort(by string) string {
	switch by {
	case store.PromotedByAuto:
		return "自动补交"
	case store.PromotedByTeacher:
		return "教师补交"
	default:
		return ""
	}
}

// -------------------------------------------------------------- submissions

type submissionDetail struct {
	*store.Submission
	ProblemTitle string                `json:"problem_title"`
	StudentName  string                `json:"student_name"`
	Code         string                `json:"code"`
	Result       *store.JudgeResult    `json:"result"`
	Timeline     []store.SubmissionRow `json:"timeline"`
}

func (s *Server) handleGetSubmission(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "提交 ID 无效")
		return
	}
	sub, err := s.st.GetSubmission(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "提交不存在")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	detail := submissionDetail{Submission: sub, Timeline: []store.SubmissionRow{}}
	if code, err := s.st.ReadSubmissionCode(sub); err == nil {
		detail.Code = code
	} else {
		detail.Code = "// 读取代码文件失败: " + err.Error()
	}
	if p, err := s.st.GetProblem(r.Context(), sub.ProblemID); err == nil {
		detail.ProblemTitle = p.Title
	}
	if res, err := s.st.GetJudgeResult(r.Context(), id); err == nil {
		detail.Result = res
	}
	if tl, err := s.st.SnapshotTimeline(r.Context(), sub.SessionID, sub.ProblemID); err == nil {
		detail.Timeline = tl
		if len(tl) > 0 {
			detail.StudentName = tl[0].Name
		}
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleRejudge(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "提交 ID 无效")
		return
	}
	if _, err := s.st.GetSubmission(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "提交不存在")
		return
	}
	if err := s.st.Enqueue(r.Context(), id, 20); err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.audit(r, "submission.rejudge", fmt.Sprint(id), nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ------------------------------------------------------------------ students

func (s *Server) handleImportStudents(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Batch string `json:"batch"`
		CSV   string `json:"csv"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求格式错误")
		return
	}
	list, warnings := parseRosterCSV(body.CSV)
	if len(list) == 0 {
		writeError(w, http.StatusBadRequest, "empty_roster",
			"未解析到任何学生，请检查格式（每行：学号,姓名,班级）")
		return
	}
	n, err := s.st.ImportStudents(r.Context(), list, body.Batch)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.audit(r, "students.import", body.Batch, map[string]any{"count": n})
	writeJSON(w, http.StatusOK, map[string]any{"imported": n, "warnings": warnings})
}

// parseRosterCSV accepts "学号,姓名,班级" with optional header, tolerating
// commas, tabs and full-width commas so a teacher can paste from Excel.
func parseRosterCSV(text string) ([]store.Student, []string) {
	var out []store.Student
	var warnings []string
	text = strings.TrimPrefix(text, "\ufeff")

	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.ReplaceAll(line, "\r", ""))
		if line == "" {
			continue
		}
		line = strings.NewReplacer("\t", ",", "，", ",", ";", ",").Replace(line)
		parts := strings.Split(line, ",")
		for j := range parts {
			parts[j] = strings.TrimSpace(parts[j])
		}
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			warnings = append(warnings, fmt.Sprintf("第 %d 行格式不足，已跳过: %q", i+1, line))
			continue
		}
		// Skip a header row rather than importing a student called "姓名".
		if i == 0 && (parts[0] == "学号" || strings.EqualFold(parts[0], "student_no")) {
			continue
		}
		st := store.Student{StudentNo: parts[0], Name: parts[1]}
		if len(parts) >= 3 {
			st.Class = parts[2]
		}
		out = append(out, st)
	}
	return out, warnings
}

func (s *Server) handleListStudents(w http.ResponseWriter, r *http.Request) {
	list, err := s.st.ListStudents(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// audit records a teacher action. Best-effort: an audit failure must not break
// the action the teacher asked for.
// auditSystem records something the server did on its own, with no teacher
// behind it - an exam that ended on the clock, code submitted by the exam's
// own rule. Same log as the teacher's actions, and deliberately so: "who did
// this" is the question the log exists to answer, and 「系统」 is an answer.
func (s *Server) auditSystem(ctx context.Context, action, target string, payload map[string]any) {
	if payload == nil {
		payload = map[string]any{}
	}
	if err := s.st.LogAudit(ctx, "system", action, target, payload); err != nil {
		s.logger.Printf("audit %s: %v", action, err)
	}
}

func (s *Server) audit(r *http.Request, action, target string, payload map[string]any) {
	if payload == nil {
		payload = map[string]any{}
	}
	payload["from"] = clientIP(r)
	if err := s.st.LogAudit(r.Context(), "teacher", action, target, payload); err != nil {
		s.logger.Printf("audit %s: %v", action, err)
	}
}
