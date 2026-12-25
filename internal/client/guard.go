package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"coderoom/internal/protocol"
)

// Enforcement (M4): actually disabling USB storage and internet access on the
// student's machine, rather than only reporting on them.
//
// This is the most dangerous code in the project, and the danger is not that a
// student gets away with something - it is that a machine is left with no USB
// and no network after the exam, in a room where the teacher has no way to put
// it back. Fifty bricked machines is an incident; one undetected phone lookup
// is not. Every decision below follows from that asymmetry:
//
//   - Every failure path fails OPEN. Crash, kill, power cut, unreachable
//     server, expired exam: all of them end with the machine restored, never
//     with it left locked.
//   - Nothing is changed before the journal that reverses it is on disk and
//     flushed, and before the mechanism that will replay that journal without
//     this process exists.
//   - Startup restores unconditionally, then re-applies if the exam is still
//     running. Deciding whether a leftover lock is "still legitimate" would
//     need the network, which is exactly what may be missing.
//
// Five independent paths undo a lock, so that no single failure strands a
// machine:
//
//  1. normal release - exam ends, student logs out, policy changes, client
//     exits, or the deadline passes. That last one is the only unlock that
//     needs no server at all: the deadline came from the server originally,
//     so a server that dies mid-exam cannot leave a machine locked.
//  2. watchdog - a child process that restores when its parent dies
//  3. scheduled tasks as SYSTEM - one at boot for the power-cut case, one
//     every minute for a process-tree kill that took the watchdog with it
//  4. teacher override - the server's emergency release command
//  5. the documented manual escape: coderoom-client.exe -restore

// journalVersion guards against a future format being read by an old binary
// that would then "restore" the wrong things.
const journalVersion = 1

// The scheduled tasks that put a machine back without this process. Two of
// them, because Windows will not accept one trigger that covers both cases:
// schtasks rejects /RI on an ONSTART schedule, so the boot trigger and the
// every-minute trigger have to be separate tasks.
//
//   - recoveryTaskName fires at startup, which is the power-cut case. It is
//     skipped where the lab restores its machines on reboot, since there it
//     cannot work: the restore wipes the task along with the lock it would
//     have undone.
//   - recoveryTickName fires every minute, which is the case where the
//     client's whole process tree was killed and took the watchdog with it.
//     That has nothing to do with rebooting, so it is always installed.
//
// Both run the same command, and it does nothing while the client that
// applied the lock is still alive. Names are fixed so any build can find and
// remove them.
const (
	recoveryTaskName = "CodeRoomRecovery"
	recoveryTickName = "CodeRoomRecoveryTick"
)

// usbSnapshot is the USBSTOR service's start type before CodeRoom touched it.
// 3 is the Windows default (manual start); 4 is disabled.
type usbSnapshot struct {
	Start uint32 `json:"start"`
}

// firewallSnapshot is the list of firewall rules CodeRoom adds, recorded in
// the journal *before* the first of them exists so that a crash half way
// through still leaves a complete list to delete.
//
// Rules rather than the profile's default outbound action, deliberately.
// Flipping the default to block means every restore has to put back a
// multi-valued setting faithfully (inbound action, notification suppression,
// per-profile), and getting that wrong silently weakens a machine's firewall
// for good. Deleting two rules by name cannot go half right, needs no parsing
// of localised netsh output, and leaves the machine's own configuration
// untouched the whole time.
type firewallSnapshot struct {
	Rules []string `json:"rules"`
}

// journal is the record that lets a process with no other context put a
// machine back exactly as it was. It is written before the first change and
// deleted after the last reversal.
type journal struct {
	Version   int    `json:"version"`
	AppliedAt int64  `json:"applied_at"`
	ExamID    int64  `json:"exam_id"`
	ExamName  string `json:"exam_name"`
	StudentNo string `json:"student_no"`
	// OwnerPID is the client process that applied this lock. The recovery
	// task checks it before acting, so the task can repeat during an exam
	// without unlocking a machine whose client is alive and well.
	OwnerPID int `json:"owner_pid"`

	// Original values, captured immediately before the corresponding change.
	// A nil field means that control was never touched and must not be
	// "restored" to a guess.
	USB      *usbSnapshot      `json:"usb,omitempty"`
	Firewall *firewallSnapshot `json:"firewall,omitempty"`
	Task     string            `json:"recovery_task,omitempty"`
	// BootTask records whether the startup trigger was installed, so that
	// turning the room setting on or off mid-exam is seen as a change rather
	// than being silently ignored.
	BootTask bool `json:"boot_task"`
}

func (j *journal) empty() bool {
	return j == nil || (j.USB == nil && j.Firewall == nil && j.Task == "")
}

// enforcer is the privileged half. Everything above it is portable and tested
// with a fake; everything below it edits the registry and the firewall.
type enforcer interface {
	// available reports whether this build and this process can enforce at
	// all, with a reason fit to show a teacher when it cannot. A client that
	// cannot enforce must say so loudly rather than appear to be locking a
	// machine it has no power over.
	available() (bool, string)

	snapshotUSB() (usbSnapshot, error)
	disableUSBStorage() error
	restoreUSB(usbSnapshot) error

	snapshotFirewall() (firewallSnapshot, error)
	// blockInternet blocks exactly the ranges it is given. What to block is
	// decided in the portable half (see netscope.go), because it is
	// arithmetic over the machine's own routing table and a mistake in it is
	// the one that could stop a student submitting - that belongs where it
	// can be tested without a firewall.
	blockInternet(ranges ipv4Ranges) error
	restoreFirewall(firewallSnapshot) error

	// installRecovery registers something that will restore this machine even
	// if no CodeRoom process ever runs on it again. ownerPID is the client
	// that holds the lock, so the recovery can tell "still mid-exam" from
	// "the client is gone". bootTask asks for the startup trigger as well as
	// the every-minute one.
	installRecovery(taskName string, ownerPID int, bootTask bool) error
	removeRecovery(taskName string) error

	// The three below answer one question: is a block that was applied
	// without error actually stopping anything? Adding a firewall rule
	// succeeds whether or not the firewall is switched on, and a rule that
	// covers every public address still covers nothing a student uses if
	// their browser talks to a proxy on the local network. Both cases report
	// exactly like a locked machine, which is the worst failure this file can
	// have: a teacher who has been told "已管控" stops watching.

	// publicReachable reports whether some address on the public internet
	// answers right now. Used twice - before the block and after - because a
	// machine with no internet to begin with proves nothing either way.
	publicReachable() bool
	// firewallDisabledProfiles names the firewall profiles that are switched
	// off on this machine, which is the usual reason a rule is accepted and
	// then never enforced. Empty on a machine whose firewall is on.
	firewallDisabledProfiles() []string
	// proxyInUse returns the configured proxy address when this machine
	// reaches the internet through one on the local network, which the block
	// deliberately permits. Empty when there is no such proxy.
	proxyInUse() string
	// serverReachable reports whether the judge server still answers. Asked
	// after the block goes in, because narrowing the permitted range to the
	// classroom is the one change here that could cut a machine off from the
	// only thing that can unlock it.
	serverReachable(addr string) bool
}

// guardDeps is what the guard needs from its surroundings.
type guardDeps struct {
	enf      enforcer
	jrnlPath string
	emit     func(protocol.Event)
	logf     func(string, ...any)
	now      func() time.Time
	// scopeOf works out what the internet block must leave reachable. A
	// dependency rather than a direct call because the real one reads this
	// machine's routing table, which a test about apply ordering has no
	// business depending on; the arithmetic it feeds is tested on its own.
	scopeOf func(serverAddr string, allowed []string) (netScope, error)
}

// Guard owns the lifecycle of an applied policy.
type Guard struct {
	d  guardDeps
	mu sync.Mutex

	applied     *journal // non-nil while this process holds a lock
	lastErr     string
	lastEmitted string // suppresses repeating a standing condition
	// leak is what the post-apply check found, empty when the block was
	// proven to bite. Not journalled: it describes the machine, not something
	// that has to be undone.
	leak string
	// netUndone says the internet block was applied and then taken back off
	// because it cut this machine off from the judge server. The journal still
	// lists the rules - they were added, and deleting an absent rule is a
	// no-op - so that the every-heartbeat Apply sees the policy as satisfied
	// and does not loop through block-and-undo all exam long.
	netUndone bool
}

func newGuard(d guardDeps) *Guard {
	if d.now == nil {
		d.now = time.Now
	}
	if d.scopeOf == nil {
		d.scopeOf = scopeFor
	}
	if d.logf == nil {
		d.logf = func(string, ...any) {}
	}
	if d.emit == nil {
		d.emit = func(protocol.Event) {}
	}
	return &Guard{d: d}
}

// GuardStatus is the student- and teacher-visible state of enforcement.
type GuardStatus struct {
	Supported bool   `json:"supported"`
	Reason    string `json:"reason"`
	Active    bool   `json:"active"`
	USB       bool   `json:"usb_blocked"`
	Internet  bool   `json:"internet_blocked"`
	LastError string `json:"last_error"`
	// Leaking and LeakReason describe an internet block that went in cleanly
	// and does not work. Kept apart from LastError: nothing the client was
	// asked to do failed, so calling it an error would send a teacher looking
	// in the wrong place.
	Leaking    bool   `json:"leaking"`
	LeakReason string `json:"leak_reason"`
}

func (g *Guard) Status() GuardStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	ok, reason := g.d.enf.available()
	st := GuardStatus{Supported: ok, Reason: reason, LastError: g.lastErr}
	if g.applied != nil {
		st.Active = true
		st.USB = g.applied.USB != nil
		st.Internet = g.applied.Firewall != nil && !g.netUndone
		st.Leaking = g.leak != ""
		st.LeakReason = g.leak
	}
	return st
}

// proxyBypassesBlock reports whether a ProxyServer value points somewhere the
// internet block does not reach.
//
// Loopback is the case worth getting right, and it is not a bypass. A proxy
// running on this machine - Clash, v2ray, a corporate agent - has to reach its
// own upstream from this machine, and that traffic is blocked like any other,
// so the student gets a proxy error instead of a web page. Counting it would
// put a red warning on every developer's machine and teach a teacher to
// ignore the colour.
//
// A proxy on another LAN address is the real bypass: it is reachable because
// the block permits the local network on purpose, and it does its fetching
// from a machine nobody locked.
//
// The value may be a bare "host:port" or a per-scheme list such as
// "http=10.0.0.1:8080;https=10.0.0.1:8080", so every entry is examined and one
// bypass is enough - that is all a student needs.
func proxyBypassesBlock(server string) bool {
	for _, part := range strings.Split(server, ";") {
		if i := strings.Index(part, "="); i >= 0 {
			part = part[i+1:]
		}
		host := strings.TrimSpace(part)
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if host == "" || strings.EqualFold(host, "localhost") {
			continue
		}
		ip := net.ParseIP(host)
		if ip == nil {
			// A name. It cannot be resolved once the block is in force - DNS
			// is one of the things the block takes away - and a proxy named
			// by hostname in a lab image is on the LAN more often than not,
			// so it is reported and the wording leaves room for doubt.
			return true
		}
		if ip.IsLoopback() {
			continue
		}
		if ip.IsPrivate() || ip.IsLinkLocalUnicast() {
			return true
		}
	}
	return false
}

// ------------------------------------------------------------------ journal

func (g *Guard) readJournal() (*journal, error) {
	raw, err := os.ReadFile(g.d.jrnlPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var j journal
	if err := json.Unmarshal(raw, &j); err != nil {
		// A corrupt journal is the worst case: something was changed and the
		// record of what is unreadable. Say so rather than deleting it, so a
		// teacher reading the log knows to check the machine by hand.
		return nil, fmt.Errorf("恢复记录已损坏 (%s): %w", g.d.jrnlPath, err)
	}
	if j.Version != journalVersion {
		return nil, fmt.Errorf("恢复记录版本 %d 无法识别（本程序支持 %d）",
			j.Version, journalVersion)
	}
	return &j, nil
}

// writeJournal persists the record and flushes it, because the whole point is
// surviving a power cut. A write that is still in the page cache when the
// lights go out is the same as no journal at all.
func (g *Guard) writeJournal(j *journal) error {
	if err := os.MkdirAll(filepath.Dir(g.d.jrnlPath), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	tmp := g.d.jrnlPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, g.d.jrnlPath)
}

// ------------------------------------------------------------------- apply

// applyInfo identifies the session a lock belongs to, for the journal and for
// the teacher's event log.
type applyInfo struct {
	ExamID    int64
	ExamName  string
	StudentNo string
	// ServerAddr is the judge server as this client reaches it ("host:port").
	// Needed by the block, not by the journal: the classroom subnet is
	// derived from whichever interface carries traffic to this address, and
	// the address itself is carved out of the block.
	ServerAddr string
}

// Apply puts the policy's enforcement into effect. It is safe to call on every
// heartbeat: if the same controls are already held by this process it does
// nothing.
func (g *Guard) Apply(p protocol.Policy, info applyInfo) error {
	wantUSB, wantNet := p.BlockUSBStorage, p.BlockInternet
	if !wantUSB && !wantNet {
		return g.Release("策略不再要求管控")
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	bootTask := !p.RebootRestoresSystem
	if g.holds(wantUSB, wantNet, bootTask) {
		return nil
	}
	ok, reason := g.d.enf.available()
	if !ok {
		g.lastErr = reason
		g.emitOnce(protocol.EvGuardUnavailable, protocol.SevAlert, map[string]any{
			"reason": reason, "want_usb": wantUSB, "want_internet": wantNet,
		})
		return errors.New(reason)
	}

	// Anything already held is released first, so that a policy change never
	// leaves a half-applied machine whose journal describes a different shape.
	if g.applied != nil {
		if err := g.releaseLocked("策略变更，先恢复再重新应用"); err != nil {
			return err
		}
	}

	// Baseline for the check at the end of this function, taken with the
	// machine unblocked - which is why it comes after the release above. A
	// machine with no internet in the first place can prove nothing about
	// whether the block works, and must not be reported as leaking.
	reachableBefore := wantNet && g.d.enf.publicReachable()

	j := &journal{
		Version:   journalVersion,
		AppliedAt: g.d.now().UnixMilli(),
		ExamID:    info.ExamID,
		ExamName:  info.ExamName,
		StudentNo: info.StudentNo,
		OwnerPID:  os.Getpid(),
		Task:      recoveryTaskName,
		BootTask:  bootTask,
	}

	// Capture everything that is about to change, before changing any of it.
	if wantUSB {
		snap, err := g.d.enf.snapshotUSB()
		if err != nil {
			return g.failed("读取 U 盘策略当前状态失败", err)
		}
		j.USB = &snap
	}
	if wantNet {
		snap, err := g.d.enf.snapshotFirewall()
		if err != nil {
			return g.failed("读取防火墙当前状态失败", err)
		}
		j.Firewall = &snap
	}

	// The journal and the boot-time recovery both have to exist before the
	// first change. Reversed, a power cut in between would leave a locked
	// machine with nothing on it that knows how to unlock.
	if err := g.writeJournal(j); err != nil {
		return g.failed("写入恢复记录失败", err)
	}
	// Where the room restores itself on reboot the startup trigger is dropped:
	// it would be wiped by the same restore that undoes the lock, so all it
	// could do is clutter the image. Everything else is unchanged - the
	// every-minute task, the watchdog and all the normal release paths.
	if err := g.d.enf.installRecovery(recoveryTaskName, j.OwnerPID, bootTask); err != nil {
		_ = os.Remove(g.d.jrnlPath)
		return g.failed("安装开机恢复任务失败", err)
	}

	// Only now is anything actually changed. A failure here rolls back what
	// has been done so far rather than leaving the machine in between.
	if wantUSB {
		if err := g.d.enf.disableUSBStorage(); err != nil {
			g.applied = j
			_ = g.releaseLocked("应用失败，回滚")
			return g.failed("禁用 U 盘存储失败", err)
		}
	}
	var scope netScope
	var scopeErr error
	if wantNet {
		ranges := fallbackRanges()
		scope, scopeErr = g.d.scopeOf(info.ServerAddr, p.AllowedHosts)
		if scopeErr == nil {
			ranges = scope.blockedRanges()
		} else {
			g.d.logf("无法判断本教室网段（%v），改用「放通所有私有网段」的旧范围", scopeErr)
		}
		if len(ranges) == 0 {
			// Only reachable if the whitelist swallowed the entire address
			// space. Writing the rule anyway would add one that blocks
			// nothing while reporting success, which is the exact failure
			// this file exists to avoid.
			return g.failed("计算封锁范围", errors.New("白名单把整个地址空间都放通了，没有可封的范围"))
		}
		g.d.logf("外网封锁范围：放通 %s（服务端 %s）+ 白名单 %d 项，共封 %d 段",
			orUnknown(scope.LocalSubnet()), info.ServerAddr, len(scope.Allowed), len(ranges))
		if err := g.d.enf.blockInternet(ranges); err != nil {
			g.applied = j
			_ = g.releaseLocked("应用失败，回滚")
			return g.failed("禁用外网访问失败", err)
		}
	}

	g.applied = j
	g.lastErr = ""
	g.d.logf("已应用考场管控：U盘=%v 外网=%v（恢复记录 %s）", wantUSB, wantNet, g.d.jrnlPath)
	g.d.emit(protocol.Event{
		Type:       protocol.EvGuardApplied,
		Severity:   protocol.SevInfo,
		ClientTime: g.d.now().UnixMilli(),
		Payload: map[string]any{
			"usb_blocked": wantUSB, "internet_blocked": wantNet,
		},
	})
	// Last, and deliberately after the lock is recorded as held: a block that
	// does not bite is still a block that has to be undone, and finding out
	// it was useless must never be a reason to leave the machine changed.
	if wantNet {
		g.verifyNetBlock(reachableBefore, info.ServerAddr, scope, scopeErr)
	}
	return nil
}

func orUnknown(s string) string {
	if s == "" {
		return "（网段未知）"
	}
	return s
}

// verifyNetBlock asks whether a block that reported success actually stops
// anything, and records what it found when the answer is no.
//
// This exists because every step of blocking the internet can succeed on a
// machine where blocking the internet does not work. netsh accepts a rule
// whether or not the firewall is switched on, and a rule covering every
// public address covers nothing a student does if their browser talks to a
// proxy on the local network - which this design permits on purpose, so the
// judge server and the classroom software keep working. Both machines report
// themselves as locked, which is worse than reporting nothing: a teacher who
// has been told 「已管控」 stops watching that student.
//
// It does not fail the apply. The lock is real, the USB half may well be
// working, and tearing it down would help nobody. What it does is give the
// condition a name, on the dashboard and in the event log, while the exam can
// still be changed.
func (g *Guard) verifyNetBlock(reachableBefore bool, serverAddr string,
	scope netScope, scopeErr error) {
	g.leak = ""
	g.netUndone = false
	var found []string

	// First, and the only check that acts rather than reports: has the block
	// cut this machine off from the judge server?
	//
	// Narrowing the permitted range from "every private network" to "this
	// classroom" is what makes this possible at all, and it is the one
	// outcome that must never be left standing. A machine that cannot reach
	// the server cannot be told to unlock, cannot submit, and cannot even
	// report that anything is wrong - the alert below would sit in the local
	// queue until someone noticed. So the internet half comes back off, which
	// is also what restores the channel that carries this warning.
	//
	// The server's own address is carved out of the block by construction, so
	// reaching here means something in that construction was wrong - which is
	// exactly when a safety net earns its place.
	if serverAddr != "" && g.applied != nil && g.applied.Firewall != nil &&
		!g.d.enf.serverReachable(serverAddr) {
		if err := g.d.enf.restoreFirewall(*g.applied.Firewall); err != nil {
			g.d.logf("撤回外网封锁失败：%v", err)
		} else {
			g.netUndone = true
		}
		g.leak = fmt.Sprintf("封锁外网后连不上判题服务端 %s（放通网段 %s），"+
			"已自动撤回外网封锁以免学生交不了卷；U 盘管控不受影响。"+
			"请检查服务端是否与学生机同网段，或把服务端地址加进白名单",
			serverAddr, orUnknown(scope.LocalSubnet()))
		g.d.logf("警告：%s", g.leak)
		g.d.emit(protocol.Event{
			Type:       protocol.EvGuardIneffective,
			Severity:   protocol.SevAlert,
			ClientTime: g.d.now().UnixMilli(),
			Payload: map[string]any{
				"reason": g.leak, "undone": true, "server": serverAddr,
			},
		})
		return
	}

	// A wider block than the teacher asked for is worth saying out loud: it
	// means the hole this feature closed - a proxy on some other private
	// network - is open again on this machine.
	if scopeErr != nil {
		found = append(found, fmt.Sprintf(
			"无法判断本教室网段（%v），已改用旧范围「放通所有私有网段」，"+
				"手机热点或其他私网上的代理仍可能绕过封锁", scopeErr))
	}
	for _, bad := range scope.Skipped {
		found = append(found, fmt.Sprintf("白名单条目 %s 无法使用，已忽略", bad))
	}

	// A proxy is reached through an address the block permits by design, so
	// probing public addresses can never reveal it. It has to be looked up.
	if addr := g.d.enf.proxyInUse(); addr != "" {
		found = append(found, fmt.Sprintf(
			"本机设置了代理 %s，它不在封锁范围内（局域网是按设计放通的），"+
				"学生很可能照样能上网", addr))
	}

	// And the other half, measured rather than looked up: if a public address
	// still answers after the rules went in, they are not being enforced.
	if reachableBefore && g.d.enf.publicReachable() {
		if off := g.d.enf.firewallDisabledProfiles(); len(off) > 0 {
			found = append(found, fmt.Sprintf(
				"Windows 防火墙已关闭（%s），规则加得进去但不会生效"+
					"（常见于安全软件接管了防火墙）", strings.Join(off, "、")))
		} else {
			found = append(found, "防火墙规则已添加，但本机仍然连得上公网地址，"+
				"请检查是否有安全软件接管或覆盖了防火墙")
		}
	}

	if len(found) == 0 {
		return
	}
	g.leak = strings.Join(found, "；")
	g.d.logf("警告：外网封锁可能无效 —— %s", g.leak)
	g.d.emit(protocol.Event{
		Type:       protocol.EvGuardIneffective,
		Severity:   protocol.SevAlert,
		ClientTime: g.d.now().UnixMilli(),
		Payload:    map[string]any{"reason": g.leak},
	})
}

func (g *Guard) holds(usb, net, bootTask bool) bool {
	if g.applied == nil {
		return false
	}
	return (g.applied.USB != nil) == usb &&
		(g.applied.Firewall != nil) == net &&
		g.applied.BootTask == bootTask
}

func (g *Guard) failed(what string, err error) error {
	g.lastErr = what + ": " + err.Error()
	g.d.logf("考场管控失败：%s", g.lastErr)
	g.d.emit(protocol.Event{
		Type:       protocol.EvGuardFailed,
		Severity:   protocol.SevAlert,
		ClientTime: g.d.now().UnixMilli(),
		Payload:    map[string]any{"stage": what, "error": err.Error()},
	})
	return fmt.Errorf("%s: %w", what, err)
}

// emitOnce avoids repeating a standing condition (such as "not running as
// administrator") on every heartbeat.
func (g *Guard) emitOnce(typ, sev string, payload map[string]any) {
	if g.lastEmitted == typ {
		return
	}
	g.lastEmitted = typ
	g.d.emit(protocol.Event{
		Type: typ, Severity: sev,
		ClientTime: g.d.now().UnixMilli(), Payload: payload,
	})
}

// ----------------------------------------------------------------- release

// Release undoes whatever is recorded in the journal. It is idempotent and
// safe to call when nothing is applied, which is what lets every exit path
// call it without first working out whether it needs to.
func (g *Guard) Release(reason string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.releaseLocked(reason)
}

func (g *Guard) releaseLocked(reason string) error {
	j := g.applied
	if j == nil {
		// Nothing held by this process - but something may still be recorded
		// on disk from a run that died. That is SelfCheck's job, and doing it
		// here too costs one stat call and closes the window where a caller
		// releases before ever having applied.
		disk, err := g.readJournal()
		if err != nil {
			g.lastErr = err.Error()
			return err
		}
		if disk.empty() {
			return nil
		}
		j = disk
	}

	var firstErr error
	fail := func(what string, err error) {
		if err == nil {
			return
		}
		g.d.logf("恢复 %s 失败：%v", what, err)
		if firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", what, err)
		}
	}

	// Reversed order, and every step is attempted even if an earlier one
	// failed: a machine with its network back but its USB still disabled is
	// better than one that stopped at the first error.
	if j.Firewall != nil {
		fail("防火墙", g.d.enf.restoreFirewall(*j.Firewall))
	}
	if j.USB != nil {
		fail("U 盘策略", g.d.enf.restoreUSB(*j.USB))
	}
	if j.Task != "" {
		fail("开机恢复任务", g.d.enf.removeRecovery(j.Task))
	}

	if firstErr != nil {
		// The journal stays on disk so the next attempt - watchdog, next
		// launch, or the boot task - tries again.
		g.lastErr = firstErr.Error()
		g.d.emit(protocol.Event{
			Type:       protocol.EvGuardFailed,
			Severity:   protocol.SevAlert,
			ClientTime: g.d.now().UnixMilli(),
			Payload:    map[string]any{"stage": "恢复", "error": firstErr.Error()},
		})
		return firstErr
	}

	if err := os.Remove(g.d.jrnlPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		fail("删除恢复记录", err)
		return firstErr
	}
	g.applied = nil
	g.lastErr = ""
	g.lastEmitted = ""
	g.leak = ""
	g.d.logf("已解除考场管控：%s", reason)
	g.d.emit(protocol.Event{
		Type:       protocol.EvGuardReleased,
		Severity:   protocol.SevInfo,
		ClientTime: g.d.now().UnixMilli(),
		Payload:    map[string]any{"reason": reason},
	})
	return nil
}

// --------------------------------------------------------------- self-check

// SelfCheck runs before anything else at startup and undoes any lock left
// behind by a previous run.
//
// It restores unconditionally rather than trying to decide whether the lock is
// still legitimate. Making that judgement needs the server, and the server is
// exactly what may be unreachable - a machine must never stay locked because
// it could not ask permission to unlock. If the exam really is still running,
// the client re-applies within one heartbeat of logging back in.
func (g *Guard) SelfCheck() {
	g.mu.Lock()
	defer g.mu.Unlock()

	j, err := g.readJournal()
	if err != nil {
		g.lastErr = err.Error()
		g.d.logf("自检：%v —— 请手动检查本机 U 盘与网络设置", err)
		return
	}
	if j.empty() {
		return
	}

	left := time.Duration(g.d.now().UnixMilli()-j.AppliedAt) * time.Millisecond
	g.d.logf("自检：发现上次运行遗留的管控（考试「%s」，%s 前应用），正在恢复",
		j.ExamName, left.Round(time.Second))

	g.applied = j
	if err := g.releaseLocked("启动自检发现遗留管控"); err != nil {
		g.d.logf("自检恢复失败：%v", err)
		return
	}
	// Worth telling the teacher: a machine that needed this was left locked
	// after a crash or a power cut, and somebody should know it happened.
	g.d.emit(protocol.Event{
		Type:       protocol.EvGuardRecovered,
		Severity:   protocol.SevWarn,
		ClientTime: g.d.now().UnixMilli(),
		Payload: map[string]any{
			"exam_id": j.ExamID, "exam_name": j.ExamName,
			"applied_at": j.AppliedAt, "locked_for_ms": left.Milliseconds(),
		},
	})
}

// RestoreOnly is the entry point for `-restore` and for the boot-time
// recovery task: put the machine back, report what happened, and exit. It
// deliberately needs no server, no login and no configuration.
func RestoreOnly(dataDir string, logf func(string, ...any)) error {
	g := newGuard(guardDeps{
		enf:      newEnforcer(),
		jrnlPath: guardJournalPath(dataDir),
		logf:     logf,
	})
	j, err := g.readJournal()
	if err != nil {
		return err
	}
	if j.empty() {
		logf("本机没有待恢复的考场管控。")
		return nil
	}
	logf("发现考试「%s」遗留的管控，正在恢复…", j.ExamName)
	g.applied = j
	if err := g.Release("手动恢复"); err != nil {
		return err
	}
	logf("已恢复：U 盘与网络设置均已还原。")
	return nil
}

// RestoreIfOwnerGone is what the recovery task runs. It restores only when the
// client that applied the lock is no longer there, so the task can repeat
// every minute during an exam without unlocking a working machine.
//
// This is the layer that covers the one hole the child watchdog has: killing
// the client's whole process tree takes the watchdog with it, and without this
// the machine would stay locked until somebody rebooted it. A lock that
// outlives its owner is the failure this milestone exists to prevent, so it
// cannot depend on a process the same keystroke can kill.
func RestoreIfOwnerGone(dataDir string, ownerPID int, logf func(string, ...any)) error {
	g := newGuard(guardDeps{
		enf:      newEnforcer(),
		jrnlPath: guardJournalPath(dataDir),
		logf:     logf,
	})
	j, err := g.readJournal()
	if err != nil {
		return err
	}
	if j.empty() {
		return nil
	}
	pid := ownerPID
	if pid == 0 {
		pid = j.OwnerPID
	}

	// A reboot settles it without asking about the PID at all, and has to be
	// checked first: after a restart that number may belong to something
	// entirely unrelated, and believing it would leave the machine locked.
	if rebootedSince(j.AppliedAt) {
		logf("本机已重启，考试「%s」的管控无人认领，正在恢复", j.ExamName)
	} else if pid > 0 && processAlive(pid) {
		return nil // the client is still running this exam: leave it alone
	} else {
		logf("应用管控的客户端（pid %d）已不存在，正在恢复", pid)
	}

	g.applied = j
	return g.Release("管控进程已消失")
}

// ---------------------------------------------------------------- watchdog

// WatchParent is the second recovery layer: a child process that does nothing
// but wait for its parent to die and then put the machine back.
//
// It exists because the student can kill the client - any process running as
// them - and the boot-time task would otherwise leave the machine locked until
// the next restart. Killing the client is itself reported to the teacher as a
// lost heartbeat, so failing open here costs nothing that is not already seen.
func WatchParent(ctx context.Context, parentPID int, dataDir string, logf func(string, ...any)) {
	logf("看门狗已启动，监视主进程 %d", parentPID)
	waitForProcessExit(ctx, parentPID)
	if ctx.Err() != nil {
		return
	}
	logf("主进程 %d 已退出，执行恢复", parentPID)
	if err := RestoreOnly(dataDir, logf); err != nil {
		logf("看门狗恢复失败：%v —— 开机恢复任务会在下次启动时再试", err)
	}
}
