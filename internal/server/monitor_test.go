package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"coderoom/internal/protocol"
	"coderoom/internal/store"
)

// seedExam creates a running exam, which is the only state the invigilation
// features apply to.
func (h *harness) seedExam() (problemID, examID int64) {
	h.t.Helper()
	var p store.Problem
	status, raw := h.do(http.MethodPost, "/api/teacher/problems", map[string]any{
		"title": "A+B", "time_limit_ms": 2000, "memory_limit_mb": 256,
		"languages": []string{"cpp"},
	}, true)
	h.mustJSON(status, raw, &p)

	var e store.Exam
	status, raw = h.do(http.MethodPost, "/api/teacher/exams", map[string]any{
		"name": "期末上机", "type": "exam", "state": "running",
		"items": []map[string]any{{"problem_id": p.ID, "score": 100}},
	}, true)
	h.mustJSON(status, raw, &e)
	return p.ID, e.ID
}

// A new exam arrives with monitoring on and a new practice session does not.
// During practice a student looking something up is studying, and alerting on
// it would train the teacher to ignore the dashboard.
func TestMonitoringDefaultsDifferByExamType(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	_, practiceID := h.seedPractice()

	get := func(id int64) store.Exam {
		var e store.Exam
		status, raw := h.do(http.MethodGet, "/api/teacher/exams/"+itoa(id), nil, true)
		h.mustJSON(status, raw, &e)
		return e
	}

	exam := get(examID)
	if !exam.Policy.MonitorUSB || !exam.Policy.MonitorProcess ||
		!exam.Policy.MonitorForeground || !exam.Policy.MonitorPaste {
		t.Errorf("an exam should start monitored: %+v", exam.Policy)
	}
	if exam.Policy.MonitorNetwork {
		t.Error("network monitoring is too noisy to be a default")
	}
	if len(exam.Policy.ProcessBlacklist) == 0 {
		t.Error("an exam with process monitoring on needs a blacklist to match against")
	}

	prac := get(practiceID)
	if prac.Policy.MonitorUSB || prac.Policy.MonitorProcess || prac.Policy.MonitorForeground {
		t.Errorf("practice should not be invigilated: %+v", prac.Policy)
	}
	if !prac.Policy.MonitorPaste {
		t.Error("paste tracking is cheap and useful everywhere; it should stay on")
	}
}

// Saving a policy must bump the version, because that is the entire mechanism
// by which fifty machines pick the change up - including the one that was
// still booting when the teacher pressed save.
func TestPolicySaveBumpsVersionAndClientsPullIt(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	login := h.login(examID, "2023", "张三", "")
	if login.Policy.MonitorNetwork {
		t.Fatal("precondition: network monitoring should start off")
	}

	var saved protocol.Policy
	status, raw := h.do(http.MethodPut, "/api/teacher/exams/"+itoa(examID)+"/policy",
		map[string]any{
			"monitor_usb": true, "monitor_network": true, "monitor_paste": true,
			"process_blacklist": []string{"chrome.exe", "CHROME", " ", "msedge"},
			"process_whitelist": []string{"devcpp.exe"},
		}, true)
	h.mustJSON(status, raw, &saved)

	if saved.Version <= login.PolicyVersion {
		t.Fatalf("version did not advance: was %d, now %d", login.PolicyVersion, saved.Version)
	}
	// Duplicates differing only in case or whitespace are one entry: the list
	// is edited as free text and a teacher should not have to be careful.
	if len(saved.ProcessBlacklist) != 2 {
		t.Errorf("blacklist not de-duplicated: %v", saved.ProcessBlacklist)
	}

	// The client is told on its next heartbeat, without anything being pushed.
	var hb protocol.HeartbeatResponse
	status, raw = h.do(http.MethodPost, "/api/client/heartbeat",
		protocol.HeartbeatRequest{PolicyVersion: login.PolicyVersion}, false)
	h.mustJSON(status, raw, &hb)
	if hb.Policy == nil {
		t.Fatal("a client on the old version was not handed the new policy")
	}
	if !hb.Policy.MonitorNetwork || hb.Policy.Version != saved.Version {
		t.Errorf("wrong policy delivered: %+v", hb.Policy)
	}
}

// Regression: a saved policy must survive the round trip even when it turns
// everything off. Deciding "was a policy ever saved?" from a field inside the
// policy made an all-off save indistinguishable from no save at all, and the
// defaults came back instead - so the teacher's change vanished with no error
// anywhere.
func TestAnAllOffPolicySurvivesTheRoundTrip(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()

	status, raw := h.do(http.MethodPut, "/api/teacher/exams/"+itoa(examID)+"/policy",
		map[string]any{
			"monitor_usb": false, "monitor_process": false, "monitor_foreground": false,
			"monitor_paste": false, "monitor_network": false,
			"process_blacklist": []string{}, "process_whitelist": []string{},
		}, true)
	h.mustJSON(status, raw, nil)

	var e store.Exam
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/"+itoa(examID), nil, true)
	h.mustJSON(status, raw, &e)

	if len(monitorSummary(e.Policy)) != 0 {
		t.Fatalf("a deliberately empty policy came back populated: %+v", e.Policy)
	}
	if len(e.Policy.ProcessBlacklist) != 0 {
		t.Errorf("blacklist resurrected: %v", e.Policy.ProcessBlacklist)
	}
	if e.Policy.Version != e.PolicyVersion {
		t.Errorf("policy version %d disagrees with the column %d",
			e.Policy.Version, e.PolicyVersion)
	}
}

// The enforcement flags and the internet whitelist both have to reach the
// client intact: the client is the only side that can turn a whitelist line
// into an address, since a name has to be resolved from inside the classroom
// before the block goes in.
func TestEnforcementFlagsReachTheClient(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	login := h.login(examID, "2023", "张三", "")

	var saved protocol.Policy
	status, raw := h.do(http.MethodPut, "/api/teacher/exams/"+itoa(examID)+"/policy",
		map[string]any{
			"block_usb_storage": true, "block_internet": true,
			"allowed_hosts": []string{"203.0.113.9", " 10.8.0.0/16 ", "", "203.0.113.9"},
		}, true)
	h.mustJSON(status, raw, &saved)

	if !saved.BlockUSBStorage || !saved.BlockInternet {
		t.Errorf("enforcement not saved: %+v", saved)
	}
	// Trimmed and de-duplicated, but left in the teacher's own order: this is
	// a list of exceptions someone decided on, and reshuffling it on save
	// makes it harder to check.
	if got := strings.Join(saved.AllowedHosts, "|"); got != "203.0.113.9|10.8.0.0/16" {
		t.Errorf("allowed_hosts = %q", got)
	}

	var hb protocol.HeartbeatResponse
	status, raw = h.do(http.MethodPost, "/api/client/heartbeat",
		protocol.HeartbeatRequest{PolicyVersion: login.PolicyVersion}, false)
	h.mustJSON(status, raw, &hb)
	if hb.Policy == nil || !hb.Policy.BlockUSBStorage || !hb.Policy.BlockInternet {
		t.Fatalf("client not handed the enforcement policy: %+v", hb.Policy)
	}
	if got := strings.Join(hb.Policy.AllowedHosts, "|"); got != "203.0.113.9|10.8.0.0/16" {
		t.Errorf("client was handed allowed_hosts = %q", got)
	}
}

// The emergency escape has to use the same path as every other policy change,
// so that there is no second mechanism to be the broken one on the day it is
// needed.
func TestEmergencyReleaseUnlocksEveryClient(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	h.login(examID, "2023", "张三", "")

	// A PUT replaces the whole policy, so the monitoring half has to be sent
	// alongside - exactly as the console's form does.
	status, raw := h.do(http.MethodPut, "/api/teacher/exams/"+itoa(examID)+"/policy",
		map[string]any{
			"block_usb_storage": true, "block_internet": true,
			"monitor_usb": true, "monitor_process": true,
			"process_blacklist": []string{"chrome"},
		}, true)
	h.mustJSON(status, raw, nil)

	status, raw = h.do(http.MethodPost,
		"/api/teacher/exams/"+itoa(examID)+"/release-guard", nil, true)
	h.mustJSON(status, raw, nil)

	// A client on any older version is handed a policy with nothing enforced.
	var hb protocol.HeartbeatResponse
	status, raw = h.do(http.MethodPost, "/api/client/heartbeat",
		protocol.HeartbeatRequest{PolicyVersion: 1}, false)
	h.mustJSON(status, raw, &hb)
	if hb.Policy == nil {
		t.Fatal("stale client not handed the released policy")
	}
	if hb.Policy.BlockUSBStorage || hb.Policy.BlockInternet {
		t.Errorf("emergency release left enforcement on: %+v", hb.Policy)
	}
	// Monitoring is untouched: releasing the locks must not also blind the
	// invigilator for the rest of the exam.
	if !hb.Policy.MonitorUSB || !hb.Policy.MonitorProcess {
		t.Errorf("release also turned monitoring off: %+v", hb.Policy)
	}
}

// readSessions fetches the dashboard rows into a slice of its own. See the
// comment at its first call site for why sharing one between reads is a trap.
func readSessions(t *testing.T, h *harness, examID int64) []sessionView {
	t.Helper()
	var out []sessionView
	status, raw := h.do(http.MethodGet,
		"/api/teacher/exams/"+itoa(examID)+"/sessions", nil, true)
	h.mustJSON(status, raw, &out)
	if len(out) == 0 {
		t.Fatalf("没有取到任何会话: %s", raw)
	}
	return out
}

// What the teacher sees must be what the machine reports, not what the policy
// asked for. A client that cannot elevate has to be visibly different from one
// that locked down successfully.
func TestDashboardShowsWhatIsActuallyEnforced(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	h.login(examID, "2023", "张三", "")

	status, raw := h.do(http.MethodPost, "/api/client/heartbeat",
		protocol.HeartbeatRequest{Guard: &protocol.GuardReport{
			Supported: false, Error: "客户端没有管理员权限",
		}}, false)
	h.mustJSON(status, raw, nil)

	// A fresh slice for every read: json.Unmarshal decodes into the elements a
	// non-empty slice already has, so a field that omitempty leaves out of the
	// new response keeps its previous value and the test ends up asserting
	// against data from two requests ago.
	views := readSessions(t, h, examID)
	if len(views) != 1 || views[0].Guard == nil {
		t.Fatalf("guard state not surfaced: %+v", views)
	}
	if views[0].Guard.Supported || views[0].Guard.Error == "" {
		t.Errorf("a machine that cannot enforce does not look different: %+v", views[0].Guard)
	}

	status, raw = h.do(http.MethodPost, "/api/client/heartbeat",
		protocol.HeartbeatRequest{Guard: &protocol.GuardReport{
			Supported: true, Active: true, USB: true, Internet: true,
		}}, false)
	h.mustJSON(status, raw, nil)
	views = readSessions(t, h, examID)
	if g := views[0].Guard; g == nil || !g.Active || !g.USB || !g.Internet {
		t.Errorf("locked machine not shown as locked: %+v", views[0].Guard)
	}
	if g := views[0].Guard; g.Leaking {
		t.Errorf("working lock reported as leaking: %+v", g)
	}

	// And the state this dashboard column exists for: the machine says it is
	// locked, and the student is still online. It has to arrive intact rather
	// than being flattened into "已管控" like any other locked machine.
	status, raw = h.do(http.MethodPost, "/api/client/heartbeat",
		protocol.HeartbeatRequest{Guard: &protocol.GuardReport{
			Supported: true, Active: true, USB: true, Internet: true,
			Leaking: true, LeakReason: "Windows 防火墙已关闭（专用）",
		}}, false)
	h.mustJSON(status, raw, nil)
	views = readSessions(t, h, examID)
	g := views[0].Guard
	if g == nil || !g.Leaking {
		t.Fatalf("封锁无效的机器在看板上与正常上锁的机器没有区别: %+v", g)
	}
	if !strings.Contains(g.LeakReason, "防火墙已关闭") {
		t.Errorf("原因没有传到教师端: %q", g.LeakReason)
	}
	if g.Error != "" {
		t.Errorf("这不是错误，不该出现在 Error 里: %q", g.Error)
	}
}

func TestPolicyIntervalsAreClamped(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()

	var saved protocol.Policy
	status, raw := h.do(http.MethodPut, "/api/teacher/exams/"+itoa(examID)+"/policy",
		map[string]any{"snapshot_interval_sec": 1, "heartbeat_interval_sec": 9999}, true)
	h.mustJSON(status, raw, &saved)

	if saved.SnapshotIntervalSec != 10 {
		t.Errorf("snapshot interval not clamped up: %d", saved.SnapshotIntervalSec)
	}
	if saved.HeartbeatIntervalSec != 120 {
		t.Errorf("heartbeat interval not clamped down: %d", saved.HeartbeatIntervalSec)
	}
}

// The heartbeat carries what the student is looking at, so the dashboard can
// answer "where is he now" without replaying the event log.
func TestHeartbeatRecordsForegroundForTheDashboard(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	h.login(examID, "2023", "张三", "")

	status, raw := h.do(http.MethodPost, "/api/client/heartbeat",
		protocol.HeartbeatRequest{Focused: false, Foreground: "chrome.exe"}, false)
	h.mustJSON(status, raw, nil)

	var views []struct {
		StudentNo  string `json:"student_no"`
		Focused    bool   `json:"focused"`
		Foreground string `json:"foreground"`
		Online     bool   `json:"online"`
	}
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/"+itoa(examID)+"/sessions", nil, true)
	h.mustJSON(status, raw, &views)
	if len(views) != 1 {
		t.Fatalf("got %d sessions, want 1", len(views))
	}
	if views[0].Foreground != "chrome.exe" || views[0].Focused {
		t.Errorf("client state not recorded: %+v", views[0])
	}
	if !views[0].Online {
		t.Error("a session that just beat must read as online")
	}
}

// A machine whose clock is simply set wrong must not produce an event on
// every heartbeat. At six beats a minute that is seven hundred identical rows
// over a two-hour exam, which would push every real alert off the dashboard.
func TestClockSkewIsReportedOnChangeNotOnEveryHeartbeat(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	h.login(examID, "2023", "张三", "")

	beat := func(offsetMS int64) {
		h.t.Helper()
		status, raw := h.do(http.MethodPost, "/api/client/heartbeat",
			protocol.HeartbeatRequest{ClientTime: store.NowMS() - offsetMS}, false)
		h.mustJSON(status, raw, nil)
	}
	skewEvents := func() []store.EventRow {
		h.t.Helper()
		var rows []store.EventRow
		status, raw := h.do(http.MethodGet,
			"/api/teacher/exams/"+itoa(examID)+"/events?limit=500", nil, true)
		h.mustJSON(status, raw, &rows)
		var out []store.EventRow
		for _, r := range rows {
			if r.Type == protocol.EvClockSkew {
				out = append(out, r)
			}
		}
		return out
	}

	for i := 0; i < 5; i++ {
		beat(600_000) // ten minutes slow, steadily
	}
	if n := len(skewEvents()); n != 1 {
		t.Fatalf("a steady wrong clock produced %d events, want 1", n)
	}

	// The clock is moved again mid-exam: that is a new fact, and is reported.
	for i := 0; i < 3; i++ {
		beat(3_600_000)
	}
	if n := len(skewEvents()); n != 2 {
		t.Fatalf("a clock change mid-exam produced %d events in total, want 2", n)
	}

	// Back in step: nothing further.
	beat(0)
	beat(0)
	if n := len(skewEvents()); n != 2 {
		t.Fatalf("a corrected clock added events: %d", n)
	}
}

// --------------------------------------------------------- heartbeat lost

// The one alert a client cannot raise for itself. A student who kills the
// process goes quiet, and quiet is also what a well behaved student looks
// like; watching for absence from this side is what separates the two.
func TestLostHeartbeatIsClaimedExactlyOnce(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	login := h.login(examID, "2023", "张三", "")
	ctx := context.Background()

	// Not yet overdue.
	got, err := h.st.ClaimSilentSessions(ctx, store.NowMS()-heartbeatGraceMS)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("claimed a live session: %+v", got)
	}

	// A killed client: no heartbeat for longer than the grace period. The
	// cutoff is moved instead of the clock, which is the same arithmetic the
	// sweeper does and needs no waiting.
	got, err = h.st.ClaimSilentSessions(ctx, overdue())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d offline sessions, want 1", len(got))
	}

	// A second sweep must not re-report the same episode: the latch is what
	// keeps one dead client from producing an alert every ten seconds.
	got, err = h.st.ClaimSilentSessions(ctx, overdue())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("same episode claimed twice: %+v", got)
	}

	// The client comes back, then dies again: a new episode, reported again.
	status, raw := h.do(http.MethodPost, "/api/client/heartbeat",
		protocol.HeartbeatRequest{}, false)
	h.mustJSON(status, raw, nil)
	got, err = h.st.ClaimSilentSessions(ctx, overdue())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("a second episode was not reported: %d claimed", len(got))
	}
	_ = login
}

func TestLostHeartbeatIgnoresPracticeAndHandedInStudents(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// Practice: closing the client is just leaving.
	_, practiceID := h.seedPractice()
	h.login(practiceID, "2001", "练习生", "")

	// An exam student who has handed in: same thing.
	_, examID := h.seedExam()
	h.login(examID, "2002", "已交卷", "")
	status, raw := h.do(http.MethodPost, "/api/client/handin", nil, false)
	h.mustJSON(status, raw, nil)

	got, err := h.st.ClaimSilentSessions(ctx, overdue())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		for _, s := range got {
			t.Errorf("should not have alerted for %s", s.StudentNo)
		}
	}
}

// overdue is a cutoff far enough in the future that every existing heartbeat
// counts as stale, which is how these tests age a session without sleeping.
func overdue() int64 { return store.NowMS() + 60_000 }

// --------------------------------------------------------------- dashboard

func TestEventTallyPerStudent(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	h.login(examID, "2023", "张三", "")

	status, raw := h.do(http.MethodPost, "/api/client/events", protocol.EventsRequest{
		Events: []protocol.Event{
			{Type: protocol.EvUSBInserted, Severity: protocol.SevAlert},
			{Type: protocol.EvPasteLarge, Severity: protocol.SevWarn},
			{Type: protocol.EvPaste, Severity: protocol.SevInfo},
		},
	}, false)
	h.mustJSON(status, raw, nil)

	var views []sessionView
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/"+itoa(examID)+"/sessions", nil, true)
	h.mustJSON(status, raw, &views)
	if len(views) != 1 {
		t.Fatalf("got %d sessions", len(views))
	}
	// client_started is logged at login and is info, so it must not inflate
	// the counts a teacher scans the room by.
	if views[0].Events.Alert != 1 || views[0].Events.Warn != 1 {
		t.Errorf("tally wrong: %+v", views[0].Events)
	}
}

func TestEventsCanBeNarrowedToOneStudent(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()

	h.login(examID, "2001", "甲", "")
	status, raw := h.do(http.MethodPost, "/api/client/events", protocol.EventsRequest{
		Events: []protocol.Event{{Type: protocol.EvUSBInserted, Severity: protocol.SevAlert}},
	}, false)
	h.mustJSON(status, raw, nil)

	h.login(examID, "2002", "乙", "")
	status, raw = h.do(http.MethodPost, "/api/client/events", protocol.EventsRequest{
		Events: []protocol.Event{{Type: protocol.EvExternalNet, Severity: protocol.SevWarn}},
	}, false)
	h.mustJSON(status, raw, nil)

	var rows []store.EventRow
	status, raw = h.do(http.MethodGet,
		"/api/teacher/exams/"+itoa(examID)+"/events?student=2002", nil, true)
	h.mustJSON(status, raw, &rows)
	if len(rows) == 0 {
		t.Fatal("no events for the student asked about")
	}
	for _, r := range rows {
		if r.StudentNo != "2002" {
			t.Fatalf("timeline leaked another student: %+v", r)
		}
	}

	status, raw = h.do(http.MethodGet,
		"/api/teacher/exams/"+itoa(examID)+"/events?severity=alert", nil, true)
	h.mustJSON(status, raw, &rows)
	for _, r := range rows {
		if r.Severity != protocol.SevAlert {
			t.Fatalf("severity filter ignored: %+v", r)
		}
	}
}

// The stream's cursor is the single source of truth for what the dashboard has
// seen, so a reconnect resumes exactly where it stopped - nothing buffered
// server-side, nothing missed.
func TestStreamResumesFromCursor(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	h.login(examID, "2023", "张三", "")

	status, raw := h.do(http.MethodPost, "/api/client/events", protocol.EventsRequest{
		Events: []protocol.Event{{Type: protocol.EvUSBInserted, Severity: protocol.SevAlert}},
	}, false)
	h.mustJSON(status, raw, nil)

	var before []store.EventRow
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/"+itoa(examID)+"/events", nil, true)
	h.mustJSON(status, raw, &before)
	if len(before) == 0 {
		t.Fatal("no events recorded")
	}
	cursor := before[0].ID // newest first

	// Something happens while the teacher's tab is disconnected.
	status, raw = h.do(http.MethodPost, "/api/client/events", protocol.EventsRequest{
		Events: []protocol.Event{{Type: protocol.EvProcBlacklisted, Severity: protocol.SevAlert,
			Payload: map[string]any{"process": "chrome.exe"}}},
	}, false)
	h.mustJSON(status, raw, nil)

	frames := readStream(t, h, examID, cursor, "events")
	var rows []store.EventRow
	if err := json.Unmarshal([]byte(frames), &rows); err != nil {
		t.Fatalf("stream frame is not an event list: %s", frames)
	}
	if len(rows) != 1 || rows[0].Type != protocol.EvProcBlacklisted {
		t.Fatalf("stream did not resume from the cursor: %+v", rows)
	}
	if rows[0].Payload["process"] != "chrome.exe" {
		t.Errorf("payload lost in the stream: %+v", rows[0].Payload)
	}
}

func TestStreamSendsSessionState(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	h.login(examID, "2023", "张三", "")

	frames := readStream(t, h, examID, 0, "sessions")
	var views []sessionView
	if err := json.Unmarshal([]byte(frames), &views); err != nil {
		t.Fatalf("sessions frame malformed: %s", frames)
	}
	if len(views) != 1 || views[0].StudentNo != "2023" {
		t.Fatalf("unexpected sessions frame: %+v", views)
	}
}

func TestStreamRequiresAdminToken(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()

	// EventSource cannot set a header, so the stream has to accept the token
	// in the query string - and must still reject a wrong one.
	res, err := http.Get(h.ts.URL + "/api/teacher/exams/" + itoa(examID) + "/stream?t=nope")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("stream accepted a bad token: HTTP %d", res.StatusCode)
	}
}

// readStream opens the SSE endpoint and returns the data of the first frame
// with the given event name.
func readStream(t *testing.T, h *harness, examID, cursor int64, want string) string {
	t.Helper()
	url := h.ts.URL + "/api/teacher/exams/" + itoa(examID) +
		"/stream?since=" + itoa(cursor) + "&t=test-admin-token"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("stream: HTTP %d", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("wrong content type %q", ct)
	}

	sc := bufio.NewScanner(res.Body)
	var name string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			if name == want {
				return strings.TrimPrefix(line, "data: ")
			}
		}
	}
	t.Fatalf("stream closed without a %q frame", want)
	return ""
}

// ------------------------------------------------------- rerunning a session

// A teacher who ends a session and publishes it again means "run it again".
// The first run's end_at used to stay behind, so every client that joined was
// told the deadline had already passed - and the server refused their
// submissions with 已超过交卷时间 before anyone had typed anything.
func TestRepublishingAnEndedExamClearsThePreviousRunsClock(t *testing.T) {
	h := newHarness(t)
	var p store.Problem
	status, raw := h.do(http.MethodPost, "/api/teacher/problems", map[string]any{
		"title": "A+B", "languages": []string{"cpp"},
	}, true)
	h.mustJSON(status, raw, &p)

	var e store.Exam
	status, raw = h.do(http.MethodPost, "/api/teacher/exams", map[string]any{
		"name": "可重复使用的练习", "type": "practice", "duration_min": 60,
		"show_results": true, "allow_rejudge": true, "state": "draft",
		"items": []map[string]any{{"problem_id": p.ID, "score": 100}},
	}, true)
	h.mustJSON(status, raw, &e)

	setState := func(state string) {
		h.t.Helper()
		status, raw := h.do(http.MethodPost, "/api/teacher/exams/"+itoa(e.ID)+"/state",
			map[string]any{"state": state}, true)
		h.mustJSON(status, raw, nil)
	}
	paper := func() protocol.PaperResponse {
		h.t.Helper()
		var out protocol.PaperResponse
		status, raw := h.do(http.MethodGet, "/api/client/paper", nil, false)
		h.mustJSON(status, raw, &out)
		return out
	}

	// First run, all the way through.
	setState("published")
	setState("running")
	setState("ended")

	// Run it again.
	setState("published")
	h.login(e.ID, "2301", "张三", "")
	if d := paper().Deadline; d != nil {
		t.Fatalf("a republished session still carries a deadline: %d", *d)
	}

	setState("running")
	after := paper()
	if after.Locked {
		t.Fatalf("paper still locked on the second run: %s", after.Reason)
	}
	now := store.NowMS()
	if after.Deadline == nil {
		t.Fatal("no countdown on the second run")
	}
	if *after.Deadline <= now {
		t.Errorf("countdown starts already expired: deadline %d, now %d", *after.Deadline, now)
	}

	// The real symptom: submissions were refused outright.
	var sub protocol.SubmitResponse
	status, raw = h.do(http.MethodPost, "/api/client/submit", protocol.SubmitRequest{
		ProblemID: p.ID, Language: "cpp", Code: "int main(){}",
		Hash: store.HashCode("int main(){}"), ClientTime: store.NowMS(),
	}, false)
	if status != http.StatusOK {
		t.Fatalf("submission refused on the second run: HTTP %d %s", status, raw)
	}
	h.mustJSON(status, raw, &sub)
}

// Going from draft to published is a forward step, not a rerun, so a start
// time scheduled on a draft must survive it.
func TestPublishingADraftKeepsAScheduledStart(t *testing.T) {
	h := newHarness(t)
	var p store.Problem
	status, raw := h.do(http.MethodPost, "/api/teacher/problems", map[string]any{
		"title": "A+B", "languages": []string{"cpp"},
	}, true)
	h.mustJSON(status, raw, &p)

	scheduled := store.NowMS() + 3_600_000
	var e store.Exam
	status, raw = h.do(http.MethodPost, "/api/teacher/exams", map[string]any{
		"name": "预约开考", "type": "exam", "state": "draft", "start_at": scheduled,
		"items": []map[string]any{{"problem_id": p.ID, "score": 100}},
	}, true)
	h.mustJSON(status, raw, &e)

	status, raw = h.do(http.MethodPost, "/api/teacher/exams/"+itoa(e.ID)+"/state",
		map[string]any{"state": "published"}, true)
	h.mustJSON(status, raw, nil)

	var got store.Exam
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/"+itoa(e.ID), nil, true)
	h.mustJSON(status, raw, &got)
	if got.StartAt == nil || *got.StartAt != scheduled {
		t.Errorf("scheduled start lost on publish: %v, want %d", got.StartAt, scheduled)
	}
}

// The room setting has to survive the policy round trip and reach the client,
// since it decides which recovery layer each machine installs.
func TestRoomRestoresSettingReachesTheClient(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	login := h.login(examID, "2023", "张三", "")
	if login.Policy.RebootRestoresSystem {
		t.Fatal("precondition: the cautious default is off")
	}

	var saved protocol.Policy
	status, raw := h.do(http.MethodPut, "/api/teacher/exams/"+itoa(examID)+"/policy",
		map[string]any{
			"block_usb_storage": true, "reboot_restores_system": true,
		}, true)
	h.mustJSON(status, raw, &saved)
	if !saved.RebootRestoresSystem {
		t.Fatalf("setting not saved: %+v", saved)
	}

	var hb protocol.HeartbeatResponse
	status, raw = h.do(http.MethodPost, "/api/client/heartbeat",
		protocol.HeartbeatRequest{PolicyVersion: login.PolicyVersion}, false)
	h.mustJSON(status, raw, &hb)
	if hb.Policy == nil || !hb.Policy.RebootRestoresSystem {
		t.Errorf("client not told about the room: %+v", hb.Policy)
	}
}

// An exam whose time is up has to say so. Before the sweep existed the
// deadline was consulted only when a submission was written, so a finished
// exam went on calling itself 「进行中」 on the teacher's page while quietly
// refusing every 提交 - and the teacher's only clue was a student complaining.
func TestExpiredExamEndsItself(t *testing.T) {
	h := newHarness(t)
	problemID, _ := h.seedExam()

	// A 30-minute exam that started 40 minutes ago.
	past := store.NowMS() - 40*60_000
	var e store.Exam
	status, raw := h.do(http.MethodPost, "/api/teacher/exams", map[string]any{
		"name": "已经到点的考试", "type": "exam", "state": "running",
		"start_at": past, "duration_min": 30,
		"items": []map[string]any{{"problem_id": problemID, "score": 100}},
	}, true)
	h.mustJSON(status, raw, &e)

	ended, err := h.st.EndExpiredExams(context.Background(), store.NowMS())
	if err != nil {
		t.Fatal(err)
	}
	if len(ended) != 1 || ended[0].ID != e.ID {
		t.Fatalf("到点的考试没有被结束: %+v", ended)
	}

	var got store.Exam
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/"+itoa(e.ID), nil, true)
	h.mustJSON(status, raw, &got)
	if got.State != protocol.ExamStateEnded {
		t.Errorf("教师端读到的状态仍是 %q", got.State)
	}
	// The finishing time recorded must be the deadline itself, not the moment
	// the sweep got round to noticing - otherwise every tick of lag silently
	// extends the exam in the record.
	if got.EndAt == nil {
		t.Fatal("结束时间没有记下来")
	}
	if want := past + 30*60_000; *got.EndAt != want {
		t.Errorf("end_at = %d，应为交卷时刻 %d（相差 %d ms）", *got.EndAt, want, *got.EndAt-want)
	}

	// Idempotent: a second sweep has nothing to do.
	again, err := h.st.EndExpiredExams(context.Background(), store.NowMS())
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Errorf("重复结束了已经结束的考试: %+v", again)
	}
}

// Practice sessions and exams with no deadline run until the teacher says
// otherwise. Ending those on a timer would close a lunchtime practice room
// nobody asked to close.
//
// 时长=0 is the case that matters most here, and the one the first version of
// this sweep got wrong: 「0 表示不限」 in the editor, but written as
// COALESCE(end_at, start_at + duration_min*60000) it means "ends the moment it
// starts" - and since 开考 stamps start_at, every untimed exam would have shut
// itself down within one tick of the teacher starting it.
func TestExamsWithoutADeadlineAreLeftAlone(t *testing.T) {
	h := newHarness(t)
	problemID, examID := h.seedExam() // running, no start_at, no duration
	_, practiceID := h.seedPractice()

	// Started just now, 不限时 - exactly what 开考 produces for an exam whose
	// 时长 was left at 0.
	var untimed store.Exam
	status, raw := h.do(http.MethodPost, "/api/teacher/exams", map[string]any{
		"name": "不限时的考试", "type": "exam", "state": "running",
		"start_at": store.NowMS(), "duration_min": 0,
		"items": []map[string]any{{"problem_id": problemID, "score": 100}},
	}, true)
	h.mustJSON(status, raw, &untimed)

	ended, err := h.st.EndExpiredExams(context.Background(),
		store.NowMS()+365*24*3600_000)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range ended {
		if x.ID == examID || x.ID == practiceID || x.ID == untimed.ID {
			t.Errorf("没有设定时长的「%s」被自动结束了", x.Name)
		}
	}

	// And the state the teacher reads back has to agree.
	var got store.Exam
	status, raw = h.do(http.MethodGet, "/api/teacher/exams/"+itoa(untimed.ID), nil, true)
	h.mustJSON(status, raw, &got)
	if got.State != protocol.ExamStateRunning {
		t.Errorf("不限时的考试状态变成了 %q", got.State)
	}
}

// The symptom that started this: an exam ends, and 最后心跳 on the dashboard
// goes on ticking because the clients of students still sitting there keep
// beating every ten seconds. A page that keeps moving says it is still
// watching something, and this one is not.
func TestHeartbeatStopsCountingWhenTheExamIsOver(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	h.login(examID, "2023", "张三", "")

	beat := func(fg string, guard *protocol.GuardReport) {
		status, raw := h.do(http.MethodPost, "/api/client/heartbeat",
			protocol.HeartbeatRequest{Focused: true, Foreground: fg, Guard: guard}, false)
		h.mustJSON(status, raw, nil)
	}

	beat("devenv.exe", &protocol.GuardReport{Supported: true, Active: true, USB: true})
	during := readSessions(t, h, examID)[0]
	if during.LastHeartbeatAt == 0 {
		t.Fatal("考试进行中的心跳没有记下来")
	}

	// End it, then let the client beat again the way a real one would.
	status, raw := h.do(http.MethodPost, "/api/teacher/exams/"+itoa(examID)+"/state",
		map[string]any{"state": protocol.ExamStateEnded}, true)
	h.mustJSON(status, raw, nil)

	time.Sleep(5 * time.Millisecond) // so a recorded beat would have a later stamp
	beat("chrome.exe", &protocol.GuardReport{Supported: true, Active: false})

	after := readSessions(t, h, examID)[0]
	if after.LastHeartbeatAt != during.LastHeartbeatAt {
		t.Errorf("考试结束后心跳仍在更新：%d -> %d", during.LastHeartbeatAt, after.LastHeartbeatAt)
	}
	if after.Foreground != "devenv.exe" {
		t.Errorf("考试结束后仍在记录前台窗口：%q", after.Foreground)
	}
	// The one thing that must keep updating: whether the machine has given
	// the student their USB and network back. An exam being over is exactly
	// when a teacher would be looking at that column.
	if after.Guard == nil || after.Guard.Active {
		t.Errorf("机器解除管控的事实没有被记录下来：%+v", after.Guard)
	}

	// An event arriving late - a client that was offline during the exam and
	// flushed its queue afterwards - still has to be accepted and recorded,
	// and still must not revive the session.
	status, raw = h.do(http.MethodPost, "/api/client/events", protocol.EventsRequest{
		Events: []protocol.Event{{Type: protocol.EvUSBInserted, Severity: protocol.SevWarn,
			ClientTime: during.LastHeartbeatAt}},
	}, false)
	h.mustJSON(status, raw, nil)

	late := readSessions(t, h, examID)[0]
	if late.LastHeartbeatAt != during.LastHeartbeatAt {
		t.Errorf("补报事件把会话重新算作在线：%d -> %d",
			during.LastHeartbeatAt, late.LastHeartbeatAt)
	}
	if late.Events.Warn == 0 {
		t.Error("补报的事件没有被记录")
	}
}

// Before 开考 the teacher watches the same page to see who has logged in, so a
// published exam has to keep counting heartbeats.
func TestHeartbeatStillCountsBeforeTheExamStarts(t *testing.T) {
	h := newHarness(t)
	_, examID := h.seedExam()
	status, raw := h.do(http.MethodPost, "/api/teacher/exams/"+itoa(examID)+"/state",
		map[string]any{"state": protocol.ExamStatePublished}, true)
	h.mustJSON(status, raw, nil)
	h.login(examID, "2023", "张三", "")

	status, raw = h.do(http.MethodPost, "/api/client/heartbeat",
		protocol.HeartbeatRequest{Focused: true, Foreground: "coderoom-client.exe"}, false)
	h.mustJSON(status, raw, nil)

	s := readSessions(t, h, examID)[0]
	if s.LastHeartbeatAt == 0 || !s.Online {
		t.Errorf("考前登录的学生被当成了失联: %+v", s)
	}
}

// 结束时自动提交：由考试自己的设定决定，并且走到哪条结束路径都一样。
func TestAutoSubmitOnEnd(t *testing.T) {
	// 「写了代码但忘了点提交」正是 writeSnapshotOnly 造出来的那种局面。
	seedWritten := func(t *testing.T, h *harness, examID, problemID int64, no string) int64 {
		t.Helper()
		return h.writeSnapshotOnly(t, examID, problemID, no, "学生"+no,
			"int main(){return 0;} // "+no)
	}

	t.Run("开启时结束考试会补交并判题", func(t *testing.T) {
		h := newHarness(t)
		problemID, _ := h.seedExam()
		var e store.Exam
		status, raw := h.do(http.MethodPost, "/api/teacher/exams", map[string]any{
			"name": "自动交卷的考试", "type": "exam", "state": "running",
			"auto_submit_on_end": true,
			"items":              []map[string]any{{"problem_id": problemID, "score": 100}},
		}, true)
		h.mustJSON(status, raw, &e)
		if !e.AutoSubmitOnEnd {
			t.Fatal("设定没有存下来")
		}
		seedWritten(t, h, e.ID, problemID, "2301")

		status, raw = h.do(http.MethodPost, "/api/teacher/exams/"+itoa(e.ID)+"/state",
			map[string]any{"state": protocol.ExamStateEnded}, true)
		h.mustJSON(status, raw, nil)

		subs, err := h.st.ListSubmissions(context.Background(), e.ID, protocol.KindFinal, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(subs) != 1 {
			t.Fatalf("应当补交 1 份终稿，实际 %d 份", len(subs))
		}
		got := subs[0]
		if got.PromotedFrom == nil {
			t.Error("补交的提交没有记录来源快照")
		}
		// 必须能和学生自己点提交的区分开，也要能和教师逐人补交的区分开。
		if got.PromotedBy != store.PromotedByAuto {
			t.Errorf("promoted_by = %q，应为 %q", got.PromotedBy, store.PromotedByAuto)
		}
		if got.CodeBytes == 0 {
			t.Error("补交的代码是空的")
		}

		// 再结束一次不应重复补交。
		status, raw = h.do(http.MethodPost, "/api/teacher/exams/"+itoa(e.ID)+"/state",
			map[string]any{"state": protocol.ExamStateEnded}, true)
		h.mustJSON(status, raw, nil)
		subs, _ = h.st.ListSubmissions(context.Background(), e.ID, protocol.KindFinal, 100)
		if len(subs) != 1 {
			t.Errorf("重复结束导致重复补交：%d 份", len(subs))
		}
	})

	t.Run("关闭时什么都不交", func(t *testing.T) {
		h := newHarness(t)
		problemID, examID := h.seedExam() // 默认不开启
		seedWritten(t, h, examID, problemID, "2302")

		status, raw := h.do(http.MethodPost, "/api/teacher/exams/"+itoa(examID)+"/state",
			map[string]any{"state": protocol.ExamStateEnded}, true)
		h.mustJSON(status, raw, nil)

		subs, err := h.st.ListSubmissions(context.Background(), examID, protocol.KindFinal, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(subs) != 0 {
			t.Errorf("没开启自动交卷却交了 %d 份", len(subs))
		}
	})

	t.Run("到点自动结束时同样会补交", func(t *testing.T) {
		h := newHarness(t)
		problemID, _ := h.seedExam()
		// 交卷时刻还没到，学生才留得下快照；随后把时钟往前拨来触发巡检 ——
		// EndExpiredExams 收 nowMS 正是为了让测试不必真的等。
		var e store.Exam
		status, raw := h.do(http.MethodPost, "/api/teacher/exams", map[string]any{
			"name": "到点结束", "type": "exam", "state": "running",
			"start_at": store.NowMS(), "duration_min": 30, "auto_submit_on_end": true,
			"items": []map[string]any{{"problem_id": problemID, "score": 100}},
		}, true)
		h.mustJSON(status, raw, &e)
		seedWritten(t, h, e.ID, problemID, "2303")

		// 和巡检循环做的事情一样：先结束，再跑结束钩子。
		ended, err := h.st.EndExpiredExams(context.Background(), store.NowMS()+31*60_000)
		if err != nil {
			t.Fatal(err)
		}
		if len(ended) != 1 {
			t.Fatalf("考试没有被判定为到点: %+v", ended)
		}
		h.srv.onExamEnded(context.Background(), ended[0])

		subs, _ := h.st.ListSubmissions(context.Background(), e.ID, protocol.KindFinal, 100)
		if len(subs) != 1 || subs[0].PromotedBy != store.PromotedByAuto {
			t.Errorf("到点结束没有触发自动补交: %+v", subs)
		}
	})
}

// 「分数的来路永远写在分数旁边」是 README 立下的原则，而在很长一段时间里成绩
// 单并不写——补交的标注只出现在导出的代码包里。开了「结束时自动提交」之后，
// 一整个班的分数都可能来自补交，这条原则就必须在成绩页和 CSV 上成立。
func TestScoresSayWhereAPromotedMarkCameFrom(t *testing.T) {
	h := newHarness(t)
	h.startWorkers()
	problemID, _ := h.seedExam()
	var e store.Exam
	status, raw := h.do(http.MethodPost, "/api/teacher/exams", map[string]any{
		"name": "补交标注", "type": "exam", "state": "running",
		"auto_submit_on_end": true,
		"items":              []map[string]any{{"problem_id": problemID, "score": 100}},
	}, true)
	h.mustJSON(status, raw, &e)
	h.writeSnapshotOnly(t, e.ID, problemID, "2301", "张三", "int main(){return 0;}")

	status, raw = h.do(http.MethodPost, "/api/teacher/exams/"+itoa(e.ID)+"/state",
		map[string]any{"state": protocol.ExamStateEnded}, true)
	h.mustJSON(status, raw, nil)

	// The judge has to have produced a result before a score exists at all.
	var scores scoresResponse
	for i := 0; i < 100; i++ {
		status, raw = h.do(http.MethodGet, "/api/teacher/exams/"+itoa(e.ID)+"/scores", nil, true)
		scores = scoresResponse{}
		h.mustJSON(status, raw, &scores)
		if len(scores.Rows) == 1 && len(scores.Rows[0].Cells) == 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(scores.Rows) != 1 || len(scores.Rows[0].Cells) != 1 {
		t.Fatalf("没有等到成绩: %+v", scores.Rows)
	}
	for _, cell := range scores.Rows[0].Cells {
		if cell.PromotedBy != store.PromotedByAuto {
			t.Errorf("成绩单没有写明这一分是自动补交来的: %+v", cell)
		}
	}

	// And the CSV, which is what actually gets handed around.
	status, raw = h.do(http.MethodGet,
		"/api/teacher/exams/"+itoa(e.ID)+"/scores.csv", nil, true)
	if status != http.StatusOK {
		t.Fatalf("导出 CSV 失败: %d", status)
	}
	csv := string(raw)
	if !strings.Contains(csv, "补交说明") {
		t.Errorf("CSV 没有「补交说明」这一列:\n%s", csv)
	}
	if !strings.Contains(csv, "自动补交") {
		t.Errorf("CSV 没有写明哪一题是自动补交的:\n%s", csv)
	}
}
