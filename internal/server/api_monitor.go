package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"coderoom/internal/protocol"
	"coderoom/internal/store"
)

// The invigilation side of the server (M3): the control policy the teacher
// edits, the dashboard's live feed, and the one alert a client cannot raise
// for itself.

// A client that has not been heard from for this long is treated as gone. It
// has to be comfortably longer than the heartbeat interval (10s by default) so
// a single dropped packet on a busy lab switch does not read as a student
// pulling the network cable.
const heartbeatGraceMS = 45_000

// offlineSweepInterval is how often the server looks for clients that have
// stopped reporting.
const offlineSweepInterval = 10 * time.Second

// examSweepInterval is how often the server looks for exams whose time is up.
// Ten seconds of lag on a 「已结束」 label is invisible to a teacher and keeps
// this off the heartbeat path, where it would run once per student per beat.
const examSweepInterval = 10 * time.Second

// sweepOfflineSessions raises the one event no client can send: its own death.
//
// Everything else in the event log is self-reported, which means a student who
// kills the client process goes quiet - and quiet is exactly what a well
// behaved student also looks like. Watching for absence from this side is what
// closes that gap.
func (s *Server) sweepOfflineSessions(ctx context.Context) {
	ticker := time.NewTicker(offlineSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			list, err := s.st.ClaimSilentSessions(ctx, store.NowMS()-heartbeatGraceMS)
			if err != nil {
				s.logger.Printf("心跳巡检: %v", err)
				continue
			}
			for _, sess := range list {
				s.logEventCtx(ctx, sess, protocol.Event{
					Type:     protocol.EvHeartbeatLost,
					Severity: protocol.SevAlert,
					Payload: map[string]any{
						"silent_ms": store.NowMS() - sess.LastHeartbeatAt,
						"machine":   sess.MachineName,
					},
				})
				s.logger.Printf("告警: %s(%s) 客户端失联，机器 %s",
					sess.Name, sess.StudentNo, sess.MachineName)
			}
		}
	}
}

// sweepExpiredExams ends exams whose deadline has passed, and closes the
// judging of the ones that are already over.
//
// The transition nobody else can make. A teacher who set 「时长 60 分钟」 has
// said when the exam ends and has no reason to come back and say it again,
// the client cannot end an exam for the whole room, and the deadline was
// previously consulted only when a submission was written - so an exam whose
// time was up went on calling itself 「进行中」 on the teacher's own screen
// while refusing every 提交 behind the scenes. That gap is this loop.
func (s *Server) sweepExpiredExams(ctx context.Context) {
	ticker := time.NewTicker(examSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ended, err := s.st.EndExpiredExams(ctx, store.NowMS())
			if err != nil {
				s.logger.Printf("考试到点巡检: %v", err)
				continue
			}
			for _, e := range ended {
				s.logger.Printf("考试「%s」(#%d) 已到交卷时间，状态改为已结束", e.Name, e.ID)
				s.onExamEnded(ctx, e)
			}

			// Same ticker on purpose: both transitions are "the teacher's page
			// should stop saying something that is no longer true", and ten
			// seconds of lag on either is invisible.
			graded, err := s.st.GradeDrainedExams(ctx)
			if err != nil {
				s.logger.Printf("判题收尾巡检: %v", err)
				continue
			}
			for _, e := range graded {
				s.logger.Printf("考试「%s」(#%d) 的提交已全部判完，状态改为已评分", e.Name, e.ID)
			}
		}
	}
}

// onExamEnded runs the exam's own end-of-exam rule. Called from both paths
// that can end one - the deadline sweep above and the teacher's 「结束」
// button - because an exam that ends by the clock and one that ends by hand
// have to leave the same records behind.
//
// Idempotent on purpose: PromoteSnapshot refuses a problem that already has a
// final submission, so ending an already-ended exam promotes nothing twice.
func (s *Server) onExamEnded(ctx context.Context, exam *store.Exam) {
	if !exam.AutoSubmitOnEnd {
		return
	}
	report, err := s.st.Reconcile(ctx, exam.ID)
	if err != nil {
		s.logger.Printf("考试「%s」自动补交：读取对账报表失败: %v", exam.Name, err)
		return
	}
	promoted, failed := 0, 0
	for _, row := range report.Rows {
		if row.SessionID == 0 {
			continue // never logged in: there is nothing of theirs to submit
		}
		for _, p := range row.Problems {
			if !p.Recoverable() {
				continue
			}
			sub, err := s.st.PromoteSnapshot(ctx, row.SessionID, p.ProblemID,
				store.PromotedByAuto)
			if err != nil {
				// One student's snapshot failing must not stop the rest: the
				// whole point is that nobody is left out by accident.
				s.logger.Printf("考试「%s」自动补交 %s 第 %d 题失败: %v",
					exam.Name, row.StudentNo, p.Idx, err)
				failed++
				continue
			}
			if err := s.st.Enqueue(ctx, sub.ID, 5); err != nil {
				s.logger.Printf("自动补交的提交 %d 入队失败: %v", sub.ID, err)
			}
			promoted++
		}
	}
	if promoted == 0 && failed == 0 {
		s.logger.Printf("考试「%s」结束：没有需要自动补交的代码", exam.Name)
		return
	}
	s.logger.Printf("考试「%s」结束：自动补交 %d 份代码（失败 %d 份），已加入判题队列",
		exam.Name, promoted, failed)
	s.auditSystem(ctx, "exam.auto_submit", fmt.Sprint(exam.ID), map[string]any{
		"exam": exam.Name, "promoted": promoted, "failed": failed,
	})
}

// ------------------------------------------------------------------- policy

func (s *Server) handleSetExamPolicy(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	var p protocol.Policy
	if err := readJSON(r, &p); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求格式错误")
		return
	}
	p = sanitizePolicy(p)

	version, err := s.st.SetExamPolicy(r.Context(), id, p)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	p.Version = version
	s.audit(r, "exam.policy", fmt.Sprint(id), map[string]any{
		"version": version, "monitors": monitorSummary(p),
	})
	writeJSON(w, http.StatusOK, p)
}

// sanitizePolicy bounds what a teacher can save.
//
// AllowedHosts is kept as typed apart from trimming: the client is what turns
// a line into addresses, and it is the only side that can - a name has to be
// resolved on the machine that will be blocked, from inside the classroom,
// before the block goes in. Validating the syntax here and rejecting the save
// would also stop a teacher fixing a whitelist mid-exam, which is exactly when
// they need to. Unusable lines are ignored by the client and reported back on
// the dashboard instead.
func sanitizePolicy(p protocol.Policy) protocol.Policy {
	p.AllowedHosts = cleanHosts(p.AllowedHosts)

	p.SnapshotIntervalSec = clampInt(p.SnapshotIntervalSec, 10, 600, 30)
	p.HeartbeatIntervalSec = clampInt(p.HeartbeatIntervalSec, 5, 120, 10)
	p.ProcessBlacklist = cleanNames(p.ProcessBlacklist)
	p.ProcessWhitelist = cleanNames(p.ProcessWhitelist)
	return p
}

func clampInt(v, lo, hi, fallback int) int {
	if v == 0 {
		return fallback
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// cleanHosts trims and de-duplicates the internet whitelist, keeping the
// teacher's own order. Unlike the process lists it is not sorted: these lines
// are read as a list of exceptions someone decided on, and reshuffling them on
// every save makes that list harder to check.
func cleanHosts(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, raw := range in {
		h := strings.TrimSpace(raw)
		if h == "" || len(h) > 128 {
			continue
		}
		key := strings.ToLower(h)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, h)
		if len(out) >= 64 {
			// A whitelist this long is not a whitelist. The firewall takes a
			// long remoteip list without complaint, so the cap is about the
			// teacher being able to read what they granted.
			break
		}
	}
	return out
}

// cleanNames trims, de-duplicates and sorts a process list. Sorting is for the
// teacher's benefit: the list is edited as text in a textarea, and a stable
// order means a save does not reshuffle what they are reading.
func cleanNames(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, raw := range in {
		n := strings.TrimSpace(raw)
		if n == "" || len(n) > 128 {
			continue
		}
		key := strings.ToLower(strings.TrimSuffix(n, ".exe"))
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i]) < strings.ToLower(out[j])
	})
	if len(out) == 0 {
		return nil
	}
	return out
}

func monitorSummary(p protocol.Policy) []string {
	var out []string
	for _, c := range []struct {
		on   bool
		name string
	}{
		{p.MonitorUSB, "usb"}, {p.MonitorProcess, "process"},
		{p.MonitorForeground, "foreground"}, {p.MonitorPaste, "paste"},
		{p.MonitorNetwork, "network"},
		{p.BlockUSBStorage, "block_usb"}, {p.BlockInternet, "block_internet"},
	} {
		if c.on {
			out = append(out, c.name)
		}
	}
	return out
}

// handleReleaseGuard is the emergency escape: drop every lock in this exam,
// now.
//
// It works by turning the enforcement flags off and bumping the policy
// version, which is the same path every other policy change takes - so there
// is no second mechanism that might be the broken one on the day it is needed.
// Every client unlocks on its next heartbeat, including machines that were
// asleep or rebooting when the button was pressed.
//
// For a single machine whose client is gone, the escape is local and needs no
// server: coderoom-client.exe -restore.
func (s *Server) handleReleaseGuard(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	exam, err := s.st.GetExam(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "考试不存在")
		return
	}
	p := exam.Policy
	p.BlockUSBStorage = false
	p.BlockInternet = false
	version, err := s.st.SetExamPolicy(r.Context(), id, sanitizePolicy(p))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.audit(r, "exam.release_guard", fmt.Sprint(id), map[string]any{"version": version})
	s.logger.Printf("已对考试 %d 下发全局解除管控（策略 v%d）", id, version)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "policy_version": version,
		"message": "已解除；各学生机将在下一次心跳（默认 10 秒内）自动恢复 U 盘与网络。",
	})
}

// ---------------------------------------------------------------- dashboard

// sessionView adds the derived invigilation state the dashboard needs.
type sessionView struct {
	*store.Session
	Online      bool             `json:"online"`
	SilentForMS int64            `json:"silent_for_ms"`
	Events      store.EventTally `json:"events"`
}

func (s *Server) buildSessionViews(ctx context.Context, examID int64) ([]sessionView, error) {
	list, err := s.st.ListSessions(ctx, examID)
	if err != nil {
		return nil, err
	}
	tally, err := s.st.EventCountsByStudent(ctx, examID)
	if err != nil {
		return nil, err
	}
	now := store.NowMS()
	out := []sessionView{}
	for _, x := range list {
		silent := now - x.LastHeartbeatAt
		out = append(out, sessionView{
			Session:     x,
			Online:      silent <= heartbeatGraceMS,
			SilentForMS: silent,
			Events:      tally[x.StudentNo],
		})
	}
	return out, nil
}

func (s *Server) handleExamSessions(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	out, err := s.buildSessionViews(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleReopenSession undoes one student's hand-in so they can log in again.
//
// The remedy for a misclick. Handing in is one confirmation away and closes
// the exam for that student, so without a way back a single stray click would
// end their exam with nothing anyone could do about it - and the first time
// that happens will be in the middle of a real one.
func (s *Server) handleReopenSession(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "会话 ID 无效")
		return
	}
	sess, err := s.st.SessionByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "会话不存在")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if sess.SubmittedAt == nil {
		writeError(w, http.StatusConflict, "not_handed_in",
			"这名学生还没有交卷，不需要撤销")
		return
	}
	if err := s.st.ReopenSession(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.audit(r, "session.reopen", fmt.Sprint(id), map[string]any{
		"student_no": sess.StudentNo, "name": sess.Name,
		"was_submitted_at": *sess.SubmittedAt,
	})
	s.logger.Printf("撤销交卷：%s(%s) 可以重新登录了", sess.Name, sess.StudentNo)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": fmt.Sprintf("已撤销 %s 的交卷，他可以重新登录继续作答", sess.Name),
	})
}

func (s *Server) handleExamEvents(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	q := store.EventQuery{ExamID: id, StudentNo: r.URL.Query().Get("student")}
	q.AfterID, _ = strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	q.Limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
	if sev := r.URL.Query().Get("severity"); sev != "" {
		q.Severities = strings.Split(sev, ",")
	}
	rows, err := s.st.QueryEvents(r.Context(), q)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

// ---------------------------------------------------------------- live feed

const (
	streamEventTick   = 1 * time.Second
	streamSessionTick = 3 * time.Second
	streamKeepalive   = 15 * time.Second
)

// handleExamStream is the dashboard's live feed, as Server-Sent Events.
//
// It polls the database and pushes the deltas, rather than having logEvent
// publish into an in-memory hub. The hub would shave a second off the latency
// and cost rather more than that is worth: the cursor in this loop is the
// single source of truth, so a teacher who reloads the page, loses the Wi-Fi
// for a minute or reconnects after a server restart resumes exactly where they
// stopped, with nothing buffered anywhere and nothing to miss. A second of
// delay does not matter to someone who then has to walk across the room.
//
// What SSE buys over the polling the dashboard used to do is not freshness but
// stability: new events arrive as a delta and are prepended, so the table the
// teacher is reading stops being rebuilt from scratch underneath them.
func (s *Server) handleExamStream(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "考试 ID 无效")
		return
	}
	if _, err := s.st.GetExam(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "not_found", "考试不存在")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "no_flush", "连接不支持流式推送")
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // in case anyone ever puts a proxy in front
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	cursor, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	ctx := r.Context()
	ticker := time.NewTicker(streamEventTick)
	defer ticker.Stop()

	var nextSessions, nextPing time.Time
	for {
		now := time.Now()

		if rows, err := s.st.QueryEvents(ctx, store.EventQuery{
			ExamID: id, AfterID: cursor, Limit: 200, Ascending: true,
		}); err == nil && len(rows) > 0 {
			cursor = rows[len(rows)-1].ID
			if !sseSend(w, flusher, "events", rows) {
				return
			}
		}

		if now.After(nextSessions) {
			nextSessions = now.Add(streamSessionTick)
			if views, err := s.buildSessionViews(ctx, id); err == nil {
				if !sseSend(w, flusher, "sessions", views) {
					return
				}
			}
		}

		if now.After(nextPing) {
			nextPing = now.Add(streamKeepalive)
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}

		select {
		case <-ctx.Done():
			return
		case <-s.stopping:
			return
		case <-ticker.C:
		}
	}
}

// sseSend writes one event frame, reporting whether the client is still there.
func sseSend(w http.ResponseWriter, flusher http.Flusher, name string, payload any) bool {
	body, err := jsonLine(payload)
	if err != nil {
		return true // a payload that will not marshal is a bug, not a disconnect
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, body); err != nil {
		return false
	}
	flusher.Flush()
	return true
}
