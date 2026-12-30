package store

import (
	"context"
	"testing"

	"coderoom/internal/protocol"
)

// An existing lab database has none of the columns added after it was created,
// and examCols selects every one of them - so a migration that does not run,
// or runs after the first query, breaks every exam on the teacher's screen the
// moment they upgrade. This drops every column that was added to `exams` from
// a live database and reopens it, which is what an upgrade actually looks
// like.
//
// Driven off addedColumns rather than a hand-written list so that the next
// column added is covered by this test without anyone remembering to come
// back here.
func TestUpgradeAddsMissingExamColumns(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ctx := context.Background()
	e := &Exam{
		Name: "老库里的考试", Type: protocol.ExamTypeExam,
		ScoreCap: 100, NoticeMD: "## 注意事项\n\n- 不许带手机",
	}
	if err := st.CreateExam(ctx, e, nil); err != nil {
		t.Fatalf("create: %v", err)
	}

	// Make it look like a database from before those columns existed.
	dropped := 0
	for _, c := range addedColumns {
		if c.table != "exams" {
			continue
		}
		if _, err := st.exec(ctx, `ALTER TABLE exams DROP COLUMN `+c.column); err != nil {
			t.Skipf("这个 SQLite 不支持 DROP COLUMN，无法模拟旧库: %v", err)
		}
		if has, err := st.hasColumn("exams", c.column); err != nil || has {
			t.Fatalf("列 %s 没有删掉: has=%v err=%v", c.column, has, err)
		}
		dropped++
	}
	if dropped == 0 {
		t.Fatal("addedColumns 里一个 exams 的列都没有，这个测试什么都没验")
	}
	st.Close()

	// Reopen: the migration has to put them back before anything reads an exam.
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
	// The columns come back with their defaults, so an exam that predates a
	// feature reads as "not using it" - the upgrade cannot change a mark that
	// has already been published, or put a 考试说明 in front of a class that
	// was never promised one.
	if got.ScoreCap != 0 {
		t.Errorf("老考试的成绩上限 = %d, 应为 0（不封顶）", got.ScoreCap)
	}
	if got.NoticeMD != "" {
		t.Errorf("老考试的考试说明 = %q, 应为空", got.NoticeMD)
	}

	// And they are writable again.
	notice := "## 注意事项\n\n- 交卷不可撤销"
	if _, err := st2.UpdateExam(ctx, e.ID, ExamEdit{
		Name: "老库里的考试", Type: protocol.ExamTypeExam,
		ScoreCap: 100, NoticeMD: notice,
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
	if got.NoticeMD != notice {
		t.Errorf("升级后写的考试说明没存住: %q", got.NoticeMD)
	}
}
