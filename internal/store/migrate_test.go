package store

import (
	"context"
	"testing"

	"coderoom/internal/protocol"
)

// An existing lab database has none of the columns added after it was created,
// and examCols selects every one of them - so a migration that does not run,
// or runs after the first query, breaks every exam on the teacher's screen the
// moment they upgrade. This drops the newest column from a live database and
// reopens it, which is what an upgrade actually looks like.
func TestUpgradeAddsScoreCapToAnOlderDatabase(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ctx := context.Background()
	e := &Exam{Name: "老库里的考试", Type: protocol.ExamTypeExam, ScoreCap: 100}
	if err := st.CreateExam(ctx, e, nil); err != nil {
		t.Fatalf("create: %v", err)
	}

	// Make it look like a database from before the column existed.
	if _, err := st.exec(ctx, `ALTER TABLE exams DROP COLUMN score_cap`); err != nil {
		t.Skipf("这个 SQLite 不支持 DROP COLUMN，无法模拟旧库: %v", err)
	}
	if has, err := st.hasColumn("exams", "score_cap"); err != nil || has {
		t.Fatalf("列没有删掉: has=%v err=%v", has, err)
	}
	st.Close()

	// Reopen: the migration has to put it back before anything reads an exam.
	st2, err := Open(dir)
	if err != nil {
		t.Fatalf("升级后打开失败: %v", err)
	}
	defer st2.Close()

	got, err := st2.GetExam(ctx, e.ID)
	if err != nil {
		t.Fatalf("升级后读不出考试: %v", err)
	}
	if got.Name != "老库里的考试" {
		t.Errorf("考试读错了: %+v", got)
	}
	// The column comes back with its default, so an exam that predates the
	// feature reads as "no cap" - it cannot change a mark already published.
	if got.ScoreCap != 0 {
		t.Errorf("老考试的成绩上限 = %d, 应为 0（不封顶）", got.ScoreCap)
	}
	// And it is writable again.
	if _, err := st2.UpdateExam(ctx, e.ID, ExamEdit{
		Name: "老库里的考试", Type: protocol.ExamTypeExam, ScoreCap: 100,
	}); err != nil {
		t.Fatalf("升级后改不了: %v", err)
	}
	got, err = st2.GetExam(ctx, e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ScoreCap != 100 {
		t.Errorf("升级后设的上限没存住: %d", got.ScoreCap)
	}
}
