package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"coderoom/internal/protocol"
)

type Exam struct {
	ID              int64  `json:"id"`
	Name            string `json:"name"`
	Type            string `json:"type"`
	PaperTemplateID *int64 `json:"paper_template_id"`
	PerStudentPaper bool   `json:"per_student_paper"`
	StartAt         *int64 `json:"start_at"`
	EndAt           *int64 `json:"end_at"`
	DurationMin     int    `json:"duration_min"`
	RosterRequired  bool   `json:"roster_required"`
	Passcode        string `json:"passcode"`
	ShowResults     bool   `json:"show_results"`
	AllowRejudge    bool   `json:"allow_rejudge"`
	// AutoSubmitOnEnd submits each student's last snapshot for them when the
	// exam ends, for any problem they wrote code in and never submitted.
	//
	// Off by default, and that default is the careful one: promoting a draft
	// turns something the student did not hand in into something they are
	// graded on, and a draft can just as easily be an attempt they abandoned
	// on purpose. With it on, every such submission is recorded as promoted
	// and marked 「自动补交」 wherever a score is shown, so a mark that did
	// not come from the student pressing 提交 always says so.
	AutoSubmitOnEnd bool `json:"auto_submit_on_end"`
	// Languages the students of this exam may answer in.
	//
	// It belongs here rather than on each problem: 「这是一场 C++ 上机考」 is a
	// fact about the session, and the same A+B 题 gets used in the C++ exam and
	// in the Python one. Empty means all of them, which is what an exam created
	// before this setting existed reads as.
	Languages []string `json:"languages"`
	// ScoreCap is the highest final mark this exam can produce, or 0 for no
	// cap. It bounds the total only - never a single question's mark, which
	// has to keep meaning "how this answer did" for the gradebook to be
	// readable at all.
	ScoreCap int `json:"score_cap"`
	// NoticeMD is the 考试说明 - notes and rules the student reads before the
	// first problem, in the same Markdown subset as a problem statement.
	//
	// It travels to the client while the paper is still locked, which is the
	// one thing that makes it worth having: before 开考 a student otherwise
	// sees an empty screen and a banner, and 「不许带手机、代码写在机房 IDE 里
	// 再粘过来、交卷不能撤」 is exactly what they should be reading in those
	// ten minutes. That also fixes what may go in it: it is read before the
	// exam exists for the student, so it must not mention a specific
	// question. The 题目一览表 that goes with it is derived from the student's
	// own paper by the client, not typed here.
	NoticeMD      string          `json:"notice_md"`
	Policy        protocol.Policy `json:"policy"`
	PolicyVersion int             `json:"policy_version"`
	State         string          `json:"state"`
	CreatedAt     int64           `json:"created_at"`
	UpdatedAt     int64           `json:"updated_at"`
}

// IsOpen reports whether a client may log in to this exam at all.
func (e *Exam) IsOpen() bool {
	return e.State == protocol.ExamStatePublished || e.State == protocol.ExamStateRunning
}

// PaperUnlocked decides whether problem statements may be sent to the client.
// Practice sessions are open as soon as they are published; exams withhold the
// statements until the teacher starts them and the start time has passed, so
// that a client cannot cache the paper ahead of time.
func (e *Exam) PaperUnlocked(nowMS int64) (bool, string) {
	if e.Type == protocol.ExamTypePractice {
		if e.IsOpen() {
			return true, ""
		}
		return false, "练习未开放"
	}
	switch e.State {
	case protocol.ExamStateDraft:
		return false, "考试未发布"
	case protocol.ExamStatePublished:
		return false, "考试尚未开始，请等待教师放行"
	case protocol.ExamStateRunning:
		if e.StartAt != nil && nowMS < *e.StartAt {
			return false, "考试尚未到开始时间"
		}
		return true, ""
	default:
		return false, "考试已结束"
	}
}

// Deadline is the server-authoritative moment submissions stop being accepted.
// end_at wins if set; otherwise it is derived from start_at + duration.
func (e *Exam) Deadline() *int64 {
	if e.EndAt != nil {
		return e.EndAt
	}
	if e.StartAt != nil && e.DurationMin > 0 {
		d := *e.StartAt + int64(e.DurationMin)*60_000
		return &d
	}
	return nil
}

// AcceptsSubmissions is the single gate every write path consults, so an
// expired or ended exam cannot be written to even by a tampered client.
func (e *Exam) AcceptsSubmissions(nowMS int64) (bool, string) {
	if ok, reason := e.PaperUnlocked(nowMS); !ok {
		return false, reason
	}
	if d := e.Deadline(); d != nil && nowMS > *d {
		return false, "已超过交卷时间"
	}
	return true, ""
}

func (e *Exam) ToBrief() protocol.ExamBrief {
	return protocol.ExamBrief{
		ID:               e.ID,
		Name:             e.Name,
		Type:             e.Type,
		State:            e.State,
		RosterRequired:   e.RosterRequired,
		PasscodeRequired: e.Passcode != "",
		StartAt:          e.StartAt,
		EndAt:            e.EndAt,
		DurationMin:      e.DurationMin,
		AllowRejudge:     e.AllowRejudge,
		ShowResults:      e.ShowResults,
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (e *Exam) normalize() {
	if e.Type != protocol.ExamTypeExam {
		e.Type = protocol.ExamTypePractice
	}
	if e.State == "" {
		e.State = protocol.ExamStateDraft
	}
	if e.Policy.Version == 0 {
		e.Policy = protocol.DefaultPolicyFor(e.Type)
	}
	if e.PolicyVersion <= 0 {
		e.PolicyVersion = 1
	}
	e.Policy.Version = e.PolicyVersion
	// An exam must never leak results before the teacher releases them.
	if e.Type == protocol.ExamTypeExam {
		e.ShowResults = false
	}
}

// PaperItemInput is one line of a paper as composed in the teacher UI.
type PaperItemInput struct {
	ProblemID int64 `json:"problem_id"`
	Score     int   `json:"score"`
}

// CreateExam inserts the exam and materialises its paper where it can.
//
// Three shapes are supported, all landing in the same papers/paper_items
// tables:
//
//   - an explicit problem list, which becomes one class-wide paper;
//   - a template with per_student_paper off, generated once here so the
//     teacher can review the actual paper before the exam;
//   - a template with per_student_paper on, where nothing is generated now -
//     each student's paper is drawn on their first login.
func (s *Store) CreateExam(ctx context.Context, e *Exam, items []PaperItemInput) error {
	e.normalize()
	policy, err := json.Marshal(e.Policy)
	if err != nil {
		return err
	}
	now := NowMS()

	err = s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO exams(name, type, paper_template_id, per_student_paper,
			  start_at, end_at, duration_min, roster_required, passcode,
			  show_results, allow_rejudge, auto_submit_on_end, languages,
			  score_cap, notice_md, policy_json, policy_version, state,
			  created_at, updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			e.Name, e.Type, e.PaperTemplateID, b2i(e.PerStudentPaper),
			e.StartAt, e.EndAt, e.DurationMin, b2i(e.RosterRequired), e.Passcode,
			b2i(e.ShowResults), b2i(e.AllowRejudge), b2i(e.AutoSubmitOnEnd),
			strings.Join(normalizeLanguages(e.Languages), ","),
			maxInt(e.ScoreCap, 0), e.NoticeMD,
			string(policy), e.PolicyVersion, e.State, now, now)
		if err != nil {
			return err
		}
		if e.ID, err = res.LastInsertId(); err != nil {
			return err
		}
		e.CreatedAt, e.UpdatedAt = now, now
		if len(items) == 0 {
			// Template-driven: generated here for a class paper, or lazily at
			// login for per-student papers.
			return nil
		}
		return insertPaperTx(ctx, tx, e.ID, nil, "class", "", items)
	})
	if err != nil {
		return err
	}

	if len(items) == 0 && e.PaperTemplateID != nil && !e.PerStudentPaper {
		if _, err := s.EnsurePaperForStudent(ctx, e, ""); err != nil {
			return fmt.Errorf("按模板生成班级试卷失败: %w", err)
		}
	}
	return nil
}

// ExamEdit is the set of fields a teacher may change after an exam exists.
//
// Spelled out as its own struct rather than reusing Exam, because the
// interesting part of "what can be edited" is what is missing from it:
//
//   - state, policy and languages each have their own endpoint, and routing
//     two ways to change one thing through here is how they drift apart.
//   - show_results is not here either. Exam.normalize() forces it false for an
//     exam type, so letting an edit carry it would mean renaming an exam
//     silently un-publishes results the teacher had already released.
//   - start_at and end_at are not here because 开考 and 结束 own them. The
//     teacher's handle on the clock is DurationMin, which is what the creation
//     dialog offers too.
type ExamEdit struct {
	Name            string
	Type            string
	DurationMin     int
	RosterRequired  bool
	Passcode        string
	AllowRejudge    bool
	AutoSubmitOnEnd bool
	ScoreCap        int
	// NoticeMD replaces the 考试说明 outright, like every other field here and
	// unlike Items: it is cheap to send back in full, and the only writer is
	// the 修改 dialog, which loads the current text before it opens.
	NoticeMD        string
	PaperTemplateID *int64
	PerStudentPaper bool
	// Items replaces the class paper. Nil leaves the paper alone - which is
	// not the same as empty, and is why this is a pointer: an edit that only
	// renames an exam must not wipe its questions.
	Items *[]PaperItemInput
}

// UpdateExam applies an edit, paper included, in one transaction.
//
// One transaction rather than "update the exam, then replace the paper"
// because the two halves can fail independently: a teacher who changed the
// name and the questions together and got only the name would have no way to
// tell, and the exam would be a shape nobody asked for.
//
// Converting a practice into an exam hides its results. That is Exam's
// standing invariant - an exam must never show results the teacher has not
// released - and the alternative is a conversion that publishes a whole
// gradebook as a side effect of changing a dropdown. Callers are expected to
// say so out loud; the returned Exam shows what it ended up as.
func (s *Store) UpdateExam(ctx context.Context, id int64, ed ExamEdit) (*Exam, error) {
	if ed.Type != protocol.ExamTypeExam {
		ed.Type = protocol.ExamTypePractice
	}
	var out *Exam
	err := s.write(ctx, func(tx *sql.Tx) error {
		var prevType string
		var prevShow int
		err := tx.QueryRowContext(ctx,
			`SELECT type, show_results FROM exams WHERE id=?`, id).Scan(&prevType, &prevShow)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}

		show := prevShow
		if ed.Type == protocol.ExamTypeExam && prevType != protocol.ExamTypeExam {
			show = 0
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE exams SET name=?, type=?, duration_min=?, roster_required=?,
			  passcode=?, allow_rejudge=?, auto_submit_on_end=?, score_cap=?,
			  notice_md=?, paper_template_id=?, per_student_paper=?,
			  show_results=?, updated_at=?
			WHERE id=?`,
			ed.Name, ed.Type, ed.DurationMin, b2i(ed.RosterRequired),
			ed.Passcode, b2i(ed.AllowRejudge), b2i(ed.AutoSubmitOnEnd),
			maxInt(ed.ScoreCap, 0), ed.NoticeMD,
			ed.PaperTemplateID, b2i(ed.PerStudentPaper), show, NowMS(), id); err != nil {
			return err
		}

		if ed.Items != nil {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM papers WHERE exam_id=? AND scope='class'`, id); err != nil {
				return err
			}
			if err := insertPaperTx(ctx, tx, id, nil, "class", "", *ed.Items); err != nil {
				return err
			}
		}

		row := tx.QueryRowContext(ctx, `SELECT `+examCols+` FROM exams WHERE id=?`, id)
		out, err = scanExam(row)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// FinalSubmissionCounts reports how many handed-in submissions this exam
// already has for each problem.
//
// Used before a paper is replaced, to find out what the edit would cost. The
// gradebook builds its columns from the paper but its cells from every
// submission, and a cell whose problem is no longer on the paper is scored
// against a paper value of zero - so dropping a question silently zeroes work
// that is still sitting in the database. That is worth telling a teacher
// before they do it, not after.
func (s *Store) FinalSubmissionCounts(ctx context.Context, examID int64) (map[int64]int, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT problem_id, COUNT(*) FROM submissions
		WHERE exam_id=? AND kind='final' GROUP BY problem_id`, examID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var pid int64
		var n int
		if err := rows.Scan(&pid, &n); err != nil {
			return nil, err
		}
		out[pid] = n
	}
	return out, rows.Err()
}

// CountSessions reports how many students have logged in to this exam, which
// is the test for "has anyone drawn a paper yet".
func (s *Store) CountSessions(ctx context.Context, examID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sessions WHERE exam_id=?`, examID).Scan(&n)
	return n, err
}

// EnsurePaperForStudent returns the student's paper, drawing one from the// EnsurePaperForStudent returns the student's paper, drawing one from the
// exam's template if they do not have it yet.
//
// Generating on first login (rather than up front from a roster) is what lets
// an exam run in free-entry mode and still accept a student who arrives late:
// nobody needs to exist in a list beforehand. The draw is deterministic in
// (template nonce, exam, student), so a client restart hands back the same
// paper rather than reshuffling the questions mid-exam.
func (s *Store) EnsurePaperForStudent(ctx context.Context, e *Exam, studentNo string) (*Paper, error) {
	if p, err := s.PaperForStudent(ctx, e.ID, studentNo); err == nil {
		return p, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if e.PaperTemplateID == nil {
		return nil, ErrNotFound // explicit paper expected, but none was created
	}

	scope, owner := "class", ""
	if e.PerStudentPaper {
		scope, owner = "student", studentNo
	}
	gen, err := s.GeneratePaperFor(ctx, *e.PaperTemplateID, e.ID, owner)
	if err != nil {
		return nil, err
	}

	err = s.write(ctx, func(tx *sql.Tx) error {
		// Two students logging in at the same moment would otherwise both
		// generate the class paper. Re-check inside the write transaction.
		var existing int64
		row := tx.QueryRowContext(ctx, `
			SELECT id FROM papers
			WHERE exam_id=? AND scope=? AND student_no=? LIMIT 1`, e.ID, scope, owner)
		switch err := row.Scan(&existing); {
		case err == nil:
			return nil // someone else won the race; their paper stands
		case errors.Is(err, sql.ErrNoRows):
		default:
			return err
		}
		return insertPaperTx(ctx, tx, e.ID, e.PaperTemplateID, scope, owner, gen.Items)
	})
	if err != nil {
		return nil, err
	}
	return s.PaperForStudent(ctx, e.ID, studentNo)
}

// insertPaperTx materialises one paper with its items.
func insertPaperTx(ctx context.Context, tx *sql.Tx, examID int64, templateID *int64,
	scope, studentNo string, items []PaperItemInput) error {

	res, err := tx.ExecContext(ctx, `
		INSERT INTO papers(exam_id, template_id, scope, student_no, generated_at)
		VALUES(?,?,?,?,?)`, examID, templateID, scope, studentNo, NowMS())
	if err != nil {
		return err
	}
	paperID, err := res.LastInsertId()
	if err != nil {
		return err
	}
	for i, it := range items {
		score := it.Score
		if score <= 0 {
			score = 10
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO paper_items(paper_id, idx, problem_id, score) VALUES(?,?,?,?)`,
			paperID, i+1, it.ProblemID, score)
		if err != nil {
			return err
		}
	}
	return nil
}

const examCols = `id, name, type, paper_template_id, per_student_paper, start_at, end_at,
	duration_min, roster_required, passcode, show_results, allow_rejudge,
	auto_submit_on_end, languages, score_cap, notice_md, policy_json,
	policy_version, state, created_at, updated_at`

func scanExam(sc interface{ Scan(...any) error }) (*Exam, error) {
	var e Exam
	var perStudent, roster, show, rejudge, autoSubmit int
	var policyJSON, langs string
	err := sc.Scan(&e.ID, &e.Name, &e.Type, &e.PaperTemplateID, &perStudent,
		&e.StartAt, &e.EndAt, &e.DurationMin, &roster, &e.Passcode, &show,
		&rejudge, &autoSubmit, &langs, &e.ScoreCap, &e.NoticeMD, &policyJSON,
		&e.PolicyVersion, &e.State, &e.CreatedAt, &e.UpdatedAt)
	if err != nil {
		return nil, err
	}
	e.PerStudentPaper = perStudent != 0
	e.RosterRequired = roster != 0
	e.ShowResults = show != 0
	e.AllowRejudge = rejudge != 0
	e.AutoSubmitOnEnd = autoSubmit != 0
	e.Languages = normalizeLanguages(splitCSV(langs))
	// Whether a policy was stored is decided by the column being populated,
	// never by a field inside it. Keying off Policy.Version would conflate "no
	// policy saved" with "a policy that happens to carry no version", and a
	// teacher who saved an all-off policy would silently get the defaults back.
	if policyJSON != "" && policyJSON != "{}" {
		_ = json.Unmarshal([]byte(policyJSON), &e.Policy)
	} else {
		// Predates policy storage: the default for its type, not a zero value,
		// which would read as "every check deliberately switched off".
		e.Policy = protocol.DefaultPolicyFor(e.Type)
	}
	// policy_version is the authority; the copy inside the JSON is only there
	// so a client that reads the blob directly sees a consistent value.
	e.Policy.Version = e.PolicyVersion
	return &e, nil
}

func (s *Store) GetExam(ctx context.Context, id int64) (*Exam, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+examCols+` FROM exams WHERE id=?`, id)
	e, err := scanExam(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return e, err
}

func (s *Store) ListExams(ctx context.Context) ([]*Exam, error) {
	return s.queryExams(ctx, `SELECT `+examCols+` FROM exams ORDER BY id DESC`)
}

// ListOpenExams is what an unauthenticated client sees on its login screen.
func (s *Store) ListOpenExams(ctx context.Context) ([]*Exam, error) {
	return s.queryExams(ctx, `SELECT `+examCols+` FROM exams
		WHERE state IN ('published','running') ORDER BY id DESC`)
}

func (s *Store) queryExams(ctx context.Context, query string, args ...any) ([]*Exam, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []*Exam{}
	for rows.Next() {
		e, err := scanExam(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SetExamPolicy stores a new control policy and bumps the version.
//
// The bump is the whole mechanism. Clients compare their own policy_version
// against the one in every response envelope, so raising it here is what makes
// fifty machines pull the new policy on their next heartbeat - including the
// one that was still booting when the teacher pressed save, and the one that
// gets rebooted an hour later. Nothing is pushed, so nothing can be missed.
//
// The version is bumped even when the policy is unchanged. One redundant pull
// per client costs a few hundred bytes; a save that silently did not take
// effect costs an exam.
func (s *Store) SetExamPolicy(ctx context.Context, id int64, p protocol.Policy) (int, error) {
	var version int
	err := s.write(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT policy_version FROM exams WHERE id=?`, id)
		if err := row.Scan(&version); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		version++
		p.Version = version
		blob, err := json.Marshal(p)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE exams SET policy_json=?, policy_version=?, updated_at=? WHERE id=?`,
			string(blob), version, NowMS(), id)
		return err
	})
	if err != nil {
		return 0, err
	}
	return version, nil
}

// hasFinished reports whether an exam in this state has already been through
// to the end of a run, and therefore carries an end_at from that run.
func hasFinished(state string) bool {
	switch state {
	case protocol.ExamStateEnded, protocol.ExamStateJudging, protocol.ExamStateGraded:
		return true
	}
	return false
}

// hasRun reports whether an exam in this state has already been opened once,
// and therefore carries timestamps from that run.
func hasRun(state string) bool {
	switch state {
	case protocol.ExamStateRunning, protocol.ExamStateEnded,
		protocol.ExamStateJudging, protocol.ExamStateGraded:
		return true
	}
	return false
}

// EndExpiredExams moves running exams whose deadline has passed to 「已结束」,
// and returns the ones it changed so the caller can log them.
//
// Until this existed, the deadline was enforced only where submissions are
// written: the exam stayed 「进行中」 for ever, the teacher's page kept saying
// so, and the only thing that actually knew the exam was over was the error a
// student got when they pressed 提交. Nobody was going to flip that state -
// the teacher has gone home, and the client has no business ending an exam
// for the whole room - so it has to happen here.
//
// end_at is stamped with the deadline rather than with now: the sweep runs on
// a timer, and recording the moment the sweep noticed would quietly move the
// exam's own finishing time by however long the tick happened to be.
func (s *Store) EndExpiredExams(ctx context.Context, nowMS int64) ([]*Exam, error) {
	var out []*Exam
	err := s.write(ctx, func(tx *sql.Tx) error {
		// The deadline is end_at when set, otherwise start_at + duration. An
		// exam with neither runs until the teacher ends it, which is what a
		// teacher who left both blank asked for.
		//
		// duration_min = 0 means 不限时 and must be excluded explicitly. Folded
		// into a COALESCE it reads as "deadline = 开考时刻", and since 开考
		// stamps start_at, every untimed exam would have ended itself seconds
		// after the teacher started it.
		const deadline = `CASE
			WHEN end_at IS NOT NULL THEN end_at
			WHEN start_at IS NOT NULL AND duration_min > 0
			  THEN start_at + duration_min * 60000
			ELSE NULL END`
		rows, err := tx.QueryContext(ctx, `
			SELECT `+examCols+` FROM exams
			WHERE state = ? AND `+deadline+` IS NOT NULL AND `+deadline+` <= ?`,
			protocol.ExamStateRunning, nowMS)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanExam(rows)
			if err != nil {
				return err
			}
			out = append(out, e)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, e := range out {
			if _, err := tx.ExecContext(ctx, `
				UPDATE exams SET state=?, end_at=`+deadline+`, updated_at=?
				WHERE id=?`, protocol.ExamStateEnded, nowMS, e.ID); err != nil {
				return err
			}
			e.State = protocol.ExamStateEnded
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GradeDrainedExams moves 「判题中」 exams whose queue has emptied to 「已评分」,
// and returns the ones it changed so the caller can log them.
//
// Without this, 判题中 is a one-way door: 全部重判 puts an exam into it and
// nothing ever takes it out, so a finished exam sits on the teacher's page
// claiming to be judging hours after the last task was judged - and the label
// that was supposed to mean "results are not final yet" comes to mean nothing.
//
// Draining is judged from the queue, not from a count of what was enqueued: a
// task requeued by RequeueStaleTasks after a crash, or one a teacher sent back
// with 单独重判, has to keep the exam in 判题中 for as long as it is waiting.
func (s *Store) GradeDrainedExams(ctx context.Context) ([]*Exam, error) {
	var out []*Exam
	err := s.write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+examCols+` FROM exams
			WHERE state = ? AND NOT EXISTS (
			  SELECT 1 FROM judge_tasks t
			  JOIN submissions sub ON sub.id = t.submission_id
			  WHERE sub.exam_id = exams.id AND t.state IN ('pending','running'))`,
			protocol.ExamStateJudging)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanExam(rows)
			if err != nil {
				return err
			}
			out = append(out, e)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		now := NowMS()
		for _, e := range out {
			if _, err := tx.ExecContext(ctx,
				`UPDATE exams SET state=?, updated_at=? WHERE id=?`,
				protocol.ExamStateGraded, now, e.ID); err != nil {
				return err
			}
			e.State = protocol.ExamStateGraded
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// normalizeLanguages keeps only languages this build knows, in a fixed order,
// and reads an empty set as "all of them" - which is what an exam created
// before this setting existed stores.
func normalizeLanguages(in []string) []string {
	seen := map[string]bool{}
	for _, l := range in {
		seen[strings.ToLower(strings.TrimSpace(l))] = true
	}
	out := []string{}
	for _, l := range protocol.AllLanguages() {
		if seen[l] {
			out = append(out, l)
		}
	}
	if len(out) == 0 {
		return protocol.AllLanguages()
	}
	return out
}

// SetExamLanguages changes which languages this exam accepts. Editable after
// creation on purpose: a teacher who picked the wrong one would otherwise have
// to rebuild the whole exam, and 「这场改用 Python」 is a normal thing to decide
// late.
func (s *Store) SetExamLanguages(ctx context.Context, id int64, langs []string) ([]string, error) {
	out := normalizeLanguages(langs)
	res, err := s.exec(ctx, `UPDATE exams SET languages=?, updated_at=? WHERE id=?`,
		strings.Join(out, ","), NowMS(), id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return out, nil
}

// SetExamState advances the lifecycle. start_at is stamped on the transition
// into running when the teacher did not schedule one, so the countdown always
// has a server-side origin.
//
// Going backwards clears that run's clock. A teacher who ends a session and
// then publishes it again means "run it again" - but end_at is still sitting
// there from the first run, so every client that joined would be told the
// deadline passed before they logged in, and the server would refuse their
// submissions. The old start_at is just as wrong: 开考 keeps whichever start
// is already there, so the countdown would resume from yesterday.
//
// Only a state that actually ran is cleared, so a start time scheduled on a
// draft exam survives being published.
func (s *Store) SetExamState(ctx context.Context, id int64, state string) error {
	now := NowMS()
	return s.write(ctx, func(tx *sql.Tx) error {
		var prev string
		err := tx.QueryRowContext(ctx, `SELECT state FROM exams WHERE id=?`, id).Scan(&prev)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}

		switch {
		case state == protocol.ExamStateRunning && hasFinished(prev):
			// 开考 on an exam that has already finished means 「再考一轮」, the
			// same as 发布 then 开考 does - so it has to clear the same clock.
			//
			// It did not, and the result was an exam that ended itself within
			// seconds: start_at was stamped now, the old end_at was left
			// sitting in front of it, and the deadline sweep read that as
			// 「时间到了」. Before the sweep existed it was quieter and worse -
			// the exam called itself 进行中 and refused every 提交.
			//
			// Keyed on "has finished" rather than "has run": re-running start
			// on an exam that is still 进行中 would restart the countdown under
			// a room full of students.
			if _, err := tx.ExecContext(ctx,
				`UPDATE exams SET start_at=?, end_at=NULL WHERE id=?`, now, id); err != nil {
				return err
			}
		case state == protocol.ExamStateRunning:
			if _, err := tx.ExecContext(ctx,
				`UPDATE exams SET start_at=COALESCE(start_at, ?) WHERE id=?`, now, id); err != nil {
				return err
			}
		case state == protocol.ExamStateEnded:
			if _, err := tx.ExecContext(ctx,
				`UPDATE exams SET end_at=COALESCE(end_at, ?) WHERE id=?`, now, id); err != nil {
				return err
			}
		case (state == protocol.ExamStateDraft || state == protocol.ExamStatePublished) && hasRun(prev):
			if _, err := tx.ExecContext(ctx,
				`UPDATE exams SET start_at=NULL, end_at=NULL WHERE id=?`, id); err != nil {
				return err
			}
		}

		res, err := tx.ExecContext(ctx,
			`UPDATE exams SET state=?, updated_at=? WHERE id=?`, state, now, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// SetShowResults releases (or hides) judge results for an exam.
func (s *Store) SetShowResults(ctx context.Context, id int64, show bool) error {
	_, err := s.exec(ctx, `UPDATE exams SET show_results=?, updated_at=? WHERE id=?`,
		b2i(show), NowMS(), id)
	return err
}

func (s *Store) DeleteExam(ctx context.Context, id int64) error {
	_, err := s.exec(ctx, `DELETE FROM exams WHERE id=?`, id)
	return err
}

type Paper struct {
	ID        int64       `json:"id"`
	ExamID    int64       `json:"exam_id"`
	Scope     string      `json:"scope"`
	StudentNo string      `json:"student_no"`
	Items     []PaperItem `json:"items"`
}

type PaperItem struct {
	ID        int64 `json:"id"`
	Idx       int   `json:"idx"`
	ProblemID int64 `json:"problem_id"`
	Score     int   `json:"score"`
}

// PaperForStudent resolves which paper a student sits. A per-student paper
// wins when one exists, otherwise the class-wide paper. M0 only ever creates
// the latter; M2 fills in the former without changing this lookup.
func (s *Store) PaperForStudent(ctx context.Context, examID int64, studentNo string) (*Paper, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, exam_id, scope, student_no FROM papers
		WHERE exam_id=? AND ((scope='student' AND student_no=?) OR scope='class')
		ORDER BY CASE scope WHEN 'student' THEN 0 ELSE 1 END
		LIMIT 1`, examID, studentNo)

	var p Paper
	if err := row.Scan(&p.ID, &p.ExamID, &p.Scope, &p.StudentNo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	items, err := s.listPaperItems(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	p.Items = items
	return &p, nil
}

func (s *Store) listPaperItems(ctx context.Context, paperID int64) ([]PaperItem, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, idx, problem_id, score FROM paper_items WHERE paper_id=? ORDER BY idx`,
		paperID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []PaperItem{}
	for rows.Next() {
		var it PaperItem
		if err := rows.Scan(&it.ID, &it.Idx, &it.ProblemID, &it.Score); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ReplaceClassPaper rewrites the class-wide paper for an exam.
func (s *Store) ReplaceClassPaper(ctx context.Context, examID int64, items []PaperItemInput) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM papers WHERE exam_id=? AND scope='class'`, examID); err != nil {
			return err
		}
		return insertPaperTx(ctx, tx, examID, nil, "class", "", items)
	})
}
