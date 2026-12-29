package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"coderoom/internal/protocol"
)

var ErrNotFound = errors.New("not found")

// Score modes for a problem.
const (
	ScoreModeSum          = "sum"          // sum of passed test cases
	ScoreModeAllOrNothing = "allornothing" // full marks only if every case passes
)

type Problem struct {
	ID            int64             `json:"id"`
	Title         string            `json:"title"`
	DescriptionMD string            `json:"description_md"`
	InputDesc     string            `json:"input_desc"`
	OutputDesc    string            `json:"output_desc"`
	Samples       []protocol.Sample `json:"samples"`
	TimeLimitMS   int               `json:"time_limit_ms"`
	MemoryLimitMB int               `json:"memory_limit_mb"`
	Difficulty    int               `json:"difficulty"`
	Tags          []string          `json:"tags"`
	ScoreMode     string            `json:"score_mode"`
	// FloatEps is the tolerance for numeric output; 0 means an exact match.
	// Set it on problems whose answer is a real number, where demanding the
	// same digits would fail every correct submission.
	FloatEps  float64 `json:"float_eps"`
	CreatedAt int64   `json:"created_at"`
	UpdatedAt int64   `json:"updated_at"`

	// Templates is the handed-out 代码框架 per language, filled by Get and
	// written by Create/Update. Nil on List: the bank table does not show it
	// and a bank of long skeletons would be a lot of bytes for nothing.
	Templates map[string]string `json:"templates,omitempty"`

	// Derived, filled by List/Get for the teacher UI.
	CaseCount int `json:"case_count"`
	CaseScore int `json:"case_score"`
}

// ToProtocol strips everything the student must not see (test data lives in
// separate rows, but this also drops tags/difficulty/score mode).
func (p *Problem) ToProtocol() *protocol.Problem {
	return &protocol.Problem{
		ID:            p.ID,
		Title:         p.Title,
		DescriptionMD: p.DescriptionMD,
		InputDesc:     p.InputDesc,
		OutputDesc:    p.OutputDesc,
		Samples:       p.Samples,
		TimeLimitMS:   p.TimeLimitMS,
		MemoryLimitMB: p.MemoryLimitMB,
		Templates:     p.Templates,
	}
}

type Testcase struct {
	ID         int64  `json:"id"`
	ProblemID  int64  `json:"problem_id"`
	Idx        int    `json:"idx"`
	InputPath  string `json:"-"`
	OutputPath string `json:"-"`
	Score      int    `json:"score"`
	IsSample   bool   `json:"is_sample"`
}

// TestcaseInput is a case as supplied by the teacher UI, contents inline.
type TestcaseInput struct {
	Input    string `json:"input"`
	Output   string `json:"output"`
	Score    int    `json:"score"`
	IsSample bool   `json:"is_sample"`
}

func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (p *Problem) normalize() {
	if p.TimeLimitMS <= 0 {
		p.TimeLimitMS = 1000
	}
	if p.MemoryLimitMB <= 0 {
		p.MemoryLimitMB = 256
	}
	if p.Difficulty < 1 || p.Difficulty > 5 {
		p.Difficulty = 2
	}
	// A negative or absurd tolerance would silently accept anything.
	if p.FloatEps < 0 || p.FloatEps > 1 {
		p.FloatEps = 0
	}
	if p.ScoreMode != ScoreModeAllOrNothing {
		p.ScoreMode = ScoreModeSum
	}
	if p.Samples == nil {
		p.Samples = []protocol.Sample{}
	}
}

func (s *Store) CreateProblem(ctx context.Context, p *Problem) (int64, error) {
	p.normalize()
	samples, err := json.Marshal(p.Samples)
	if err != nil {
		return 0, err
	}
	now := NowMS()
	res, err := s.exec(ctx, `
		INSERT INTO problems(title, description_md, input_desc, output_desc, samples_json,
		  time_limit_ms, memory_limit_mb, difficulty, tags, score_mode,
		  float_eps, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.Title, p.DescriptionMD, p.InputDesc, p.OutputDesc, string(samples),
		p.TimeLimitMS, p.MemoryLimitMB, p.Difficulty,
		strings.Join(p.Tags, ","), p.ScoreMode,
		p.FloatEps, now, now)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	p.ID, p.CreatedAt, p.UpdatedAt = id, now, now
	return id, nil
}

func (s *Store) UpdateProblem(ctx context.Context, p *Problem) error {
	p.normalize()
	samples, err := json.Marshal(p.Samples)
	if err != nil {
		return err
	}
	res, err := s.exec(ctx, `
		UPDATE problems SET title=?, description_md=?, input_desc=?, output_desc=?,
		  samples_json=?, time_limit_ms=?, memory_limit_mb=?, difficulty=?, tags=?,
		  score_mode=?, float_eps=?, updated_at=?
		WHERE id=?`,
		p.Title, p.DescriptionMD, p.InputDesc, p.OutputDesc, string(samples),
		p.TimeLimitMS, p.MemoryLimitMB, p.Difficulty,
		strings.Join(p.Tags, ","), p.ScoreMode,
		p.FloatEps, NowMS(), p.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

const problemCols = `p.id, p.title, p.description_md, p.input_desc, p.output_desc,
	p.samples_json, p.time_limit_ms, p.memory_limit_mb, p.difficulty, p.tags,
	p.score_mode, p.float_eps, p.created_at, p.updated_at,
	(SELECT COUNT(*) FROM testcases t WHERE t.problem_id=p.id),
	(SELECT COALESCE(SUM(t.score),0) FROM testcases t WHERE t.problem_id=p.id)`

func scanProblem(sc interface{ Scan(...any) error }) (*Problem, error) {
	var p Problem
	var samples, tags string
	err := sc.Scan(&p.ID, &p.Title, &p.DescriptionMD, &p.InputDesc, &p.OutputDesc,
		&samples, &p.TimeLimitMS, &p.MemoryLimitMB, &p.Difficulty, &tags,
		&p.ScoreMode, &p.FloatEps, &p.CreatedAt, &p.UpdatedAt,
		&p.CaseCount, &p.CaseScore)
	if err != nil {
		return nil, err
	}
	if samples != "" {
		_ = json.Unmarshal([]byte(samples), &p.Samples)
	}
	if p.Samples == nil {
		p.Samples = []protocol.Sample{}
	}
	p.Tags = splitCSV(tags)
	return &p, nil
}

func (s *Store) GetProblem(ctx context.Context, id int64) (*Problem, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+problemCols+` FROM problems p WHERE p.id=?`, id)
	p, err := scanProblem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if p.Templates, err = s.Templates(ctx, id); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *Store) ListProblems(ctx context.Context) ([]*Problem, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+problemCols+` FROM problems p ORDER BY p.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []*Problem{}
	for rows.Next() {
		p, err := scanProblem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) DeleteProblem(ctx context.Context, id int64) error {
	if _, err := s.exec(ctx, `DELETE FROM problems WHERE id=?`, id); err != nil {
		return err
	}
	// The row is what makes the problem gone; the files are housekeeping. A
	// judge worker running this problem right now holds its input file open,
	// and on Windows that makes the delete fail - reporting that as a failed
	// deletion would be a lie, and refusing to delete the problem because of
	// it would be worse.
	if err := os.RemoveAll(s.ProblemDir(id)); err != nil {
		log.Printf("删除题目 %d 的测试数据目录失败（题目已删除，残留文件可手动清理）: %v",
			id, err)
	}
	return nil
}

// ReplaceTestcases rewrites a problem's entire test data set: files on disk
// first, then rows in one transaction. Cases are fully replaced rather than
// merged so the teacher UI never has to reason about partial state.
//
// Each save goes into a fresh directory under the problem's own folder, and
// the old one is removed only after the rows have been swapped. The reason is
// a judge worker: it opens a test case's input file as the student program's
// stdin and keeps it open for the whole run, so on Windows deleting that
// directory fails with 「文件正被另一个进程使用」 - and during 练习, when
// students submit continuously, something is nearly always being judged.
//
// Deleting first was not merely fragile, it was destructive: os.RemoveAll
// keeps going after a sharing violation, so one locked file meant the rest of
// the test data was deleted while the rows still pointed at it. A momentary
// lock turned into a problem with no test data, and the teacher saw one
// error message about a file being in use.
//
// Writing somewhere new also means a judge that is already running finishes
// against the data it started with, instead of having the answers swapped
// underneath it halfway through.
func (s *Store) ReplaceTestcases(ctx context.Context, problemID int64, cases []TestcaseInput) error {
	gen, err := newGeneration()
	if err != nil {
		return err
	}
	dir := filepath.Join(s.ProblemDir(problemID), gen)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	type written struct {
		in, out string
		score   int
		sample  bool
	}
	files := make([]written, 0, len(cases))
	for i, c := range cases {
		inPath := filepath.Join(dir, fmt.Sprintf("%d.in", i+1))
		outPath := filepath.Join(dir, fmt.Sprintf("%d.out", i+1))
		if err := os.WriteFile(inPath, []byte(c.Input), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(outPath, []byte(c.Output), 0o644); err != nil {
			return err
		}
		score := c.Score
		if score <= 0 {
			score = 10
		}
		files = append(files, written{inPath, outPath, score, c.IsSample})
	}

	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM testcases WHERE problem_id=?`, problemID); err != nil {
			return err
		}
		for i, f := range files {
			sample := 0
			if f.sample {
				sample = 1
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO testcases(problem_id, idx, input_path, output_path, score, is_sample)
				VALUES(?,?,?,?,?,?)`,
				problemID, i+1, s.relPath(f.in), s.relPath(f.out), f.score, sample)
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		// The rows still describe the previous data set, which is still on
		// disk, so the only casualty is the directory just written.
		_ = os.RemoveAll(dir)
		return err
	}

	// Old generations are swept, but not this one's predecessor - see
	// pruneProblemDir for why the previous data has to outlive the save.
	s.pruneProblemDir(problemID, gen)
	return nil
}

// staleGenerationAge is how long a replaced test data set is kept after
// nothing in the database refers to it any more.
//
// It exists because a judge task resolves its paths when it is built and uses
// them for the rest of the run: it opens the input file as the student's
// stdin and reads the expected output after the program exits, with a compile
// in between. Deleting the previous generation as soon as the rows were
// swapped pulled the data out from under any task already in flight - caught
// on real hardware, where saving test data during a 练习 left the submission
// that was compiling at that moment with 「运行失败: open ...\1.in: The system
// cannot find the path specified」.
//
// Half an hour is far longer than any single judge task can last (the wall
// limit is a few seconds per case) and costs a few kilobytes per save.
const staleGenerationAge = 30 * time.Minute

// pruneProblemDir removes test data generations that nothing refers to any
// more and that are old enough for every judge task that could have been
// using them to be long finished.
//
// Best effort twice over: leftovers are harmless, and failing to remove one
// must never fail a save that has already succeeded. On Windows the file a
// judge still holds open cannot be deleted at all, so leaving it is not just
// acceptable, it is the only option.
func (s *Store) pruneProblemDir(problemID int64, keep string) {
	root := s.ProblemDir(problemID)
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-staleGenerationAge)
	for _, e := range entries {
		if e.Name() == keep {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().After(cutoff) {
			continue // young enough that a judge task may still be reading it
		}
		if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
			log.Printf("清理题目 %d 的旧测试数据 %s 失败（不影响本次保存，下次保存会再试）: %v",
				problemID, e.Name(), err)
		}
	}
}

// newGeneration names one save of a problem's test data. Random rather than a
// timestamp: Windows' clock ticks about once every 15ms, and two saves inside
// one tick would land in the same directory - which is the exact situation
// this is here to avoid.
func newGeneration() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成测试数据目录名失败: %w", err)
	}
	return "v" + hex.EncodeToString(b), nil
}

func (s *Store) ListTestcases(ctx context.Context, problemID int64) ([]Testcase, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, problem_id, idx, input_path, output_path, score, is_sample
		FROM testcases WHERE problem_id=? ORDER BY idx`, problemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Testcase{}
	for rows.Next() {
		var t Testcase
		var sample int
		if err := rows.Scan(&t.ID, &t.ProblemID, &t.Idx, &t.InputPath,
			&t.OutputPath, &t.Score, &sample); err != nil {
			return nil, err
		}
		// Resolved here so everything downstream - the judge, the teacher's
		// test-data view - keeps receiving a path it can simply open.
		t.InputPath = s.absPath(t.InputPath)
		t.OutputPath = s.absPath(t.OutputPath)
		t.IsSample = sample != 0
		out = append(out, t)
	}
	return out, rows.Err()
}

// ------------------------------------------------------- code templates

// Templates returns the handed-out code for one problem, keyed by language.
func (s *Store) Templates(ctx context.Context, problemID int64) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT language, code FROM problem_templates WHERE problem_id=?`, problemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var lang, code string
		if err := rows.Scan(&lang, &code); err != nil {
			return nil, err
		}
		out[lang] = code
	}
	return out, rows.Err()
}

// SetTemplates replaces a problem's handed-out code.
//
// Replace rather than merge, and an empty string deletes: the teacher's editor
// shows one box per language, so what they saved is the whole truth about that
// problem. Merging would make a cleared box mean nothing, and a teacher who
// deleted a stale C template would find it still being handed out.
func (s *Store) SetTemplates(ctx context.Context, problemID int64, byLang map[string]string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM problem_templates WHERE problem_id=?`, problemID); err != nil {
			return err
		}
		for _, lang := range protocol.AllLanguages() {
			code := strings.TrimSpace(byLang[lang])
			if code == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO problem_templates(problem_id, language, code)
				 VALUES(?,?,?)`, problemID, lang, byLang[lang]); err != nil {
				return err
			}
		}
		return nil
	})
}
