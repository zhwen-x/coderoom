package store

import (
	"context"
	"testing"

	"coderoom/internal/protocol"
)

// TestReopeningFinishedExamClearsOldClock covers 「再考一轮」 started with 开考
// rather than 发布. The old end_at has to go, or the new run is already over
// before it starts: start_at gets stamped now, the stale end_at sits in front
// of it, and EndExpiredExams closes the exam on its next pass.
func TestReopeningFinishedExamClearsOldClock(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	e := &Exam{Name: "补考", Type: protocol.ExamTypeExam, State: protocol.ExamStatePublished}
	if err := st.CreateExam(ctx, e, nil); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		protocol.ExamStateRunning, protocol.ExamStateEnded, protocol.ExamStateJudging,
	} {
		if err := st.SetExamState(ctx, e.ID, s); err != nil {
			t.Fatalf("set %s: %v", s, err)
		}
	}

	got, err := st.GetExam(ctx, e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.EndAt == nil {
		t.Fatal("ending the exam should have stamped end_at")
	}
	firstStart := got.StartAt

	// 再考一轮, started straight from 判题中.
	if err := st.SetExamState(ctx, e.ID, protocol.ExamStateRunning); err != nil {
		t.Fatal(err)
	}
	got, err = st.GetExam(ctx, e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.EndAt != nil {
		t.Errorf("end_at after reopening = %v, want nil", *got.EndAt)
	}
	if got.StartAt == nil {
		t.Fatal("start_at after reopening = nil, want the new run's start")
	}
	if firstStart != nil && *got.StartAt < *firstStart {
		t.Errorf("start_at went backwards: %d < %d", *got.StartAt, *firstStart)
	}
	if d := got.Deadline(); d != nil {
		t.Errorf("a reopened untimed exam has deadline %d, want none", *d)
	}

	// And the sweep must leave it alone.
	ended, err := st.EndExpiredExams(ctx, NowMS())
	if err != nil {
		t.Fatal(err)
	}
	if len(ended) != 0 {
		t.Errorf("the deadline sweep closed a freshly reopened exam")
	}
}

// TestStartingARunningExamDoesNotRestartTheClock is the other side of that
// rule: pressing 开考 again mid-exam must not reset the countdown under a room
// full of students.
func TestStartingARunningExamDoesNotRestartTheClock(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	e := &Exam{Name: "期末", Type: protocol.ExamTypeExam, DurationMin: 60,
		State: protocol.ExamStatePublished}
	if err := st.CreateExam(ctx, e, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.SetExamState(ctx, e.ID, protocol.ExamStateRunning); err != nil {
		t.Fatal(err)
	}
	first, err := st.GetExam(ctx, e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetExamState(ctx, e.ID, protocol.ExamStateRunning); err != nil {
		t.Fatal(err)
	}
	again, err := st.GetExam(ctx, e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if first.StartAt == nil || again.StartAt == nil || *first.StartAt != *again.StartAt {
		t.Errorf("start_at changed on a second 开考: %v -> %v", first.StartAt, again.StartAt)
	}
}
