//go:build windows

package client

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"coderoom/internal/protocol"
)

// Enforcement against the real registry and the real firewall.
//
// These tests change the machine they run on, so they are off unless
// CODEROOM_ENFORCE_TEST=1 is set. A casual `go test ./...` must never disable
// somebody's USB ports - the whole milestone is about machines not being left
// in a state nobody asked for, and that has to start here.
//
//	CODEROOM_ENFORCE_TEST=1 go test ./internal/client/ -run TestReal -v
//
// Every test registers a cleanup that puts the machine back using the values
// read at the start, through the enforcer primitives directly rather than
// through the Guard - the Guard is what is under test and must not also be
// the only thing that can undo the test.

func requireEnforceable(t *testing.T) *winEnforcer {
	t.Helper()
	if os.Getenv("CODEROOM_ENFORCE_TEST") != "1" {
		t.Skip("会真实修改本机设置；需要 CODEROOM_ENFORCE_TEST=1 才运行")
	}
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("需要管理员权限")
	}
	enf := &winEnforcer{}
	if ok, reason := enf.available(); !ok {
		t.Skipf("本机无法执行管控: %s", reason)
	}
	return enf
}

// labServer stands in for the judge server: a listener on this machine's own
// LAN address, which is what makes these tests faithful.
//
// The address matters twice over. It is what the classroom subnet is derived
// from - the route to it picks the interface - and it is the one address the
// block must never cover, because a machine that cannot reach the server
// cannot be told to unlock. A test that passed an address nothing answers on
// would exercise the roll-back path on every run and prove nothing about the
// block.
func labServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	_, port, _ := net.SplitHostPort(ln.Addr().String())
	c, err := net.Dial("udp4", "114.114.114.114:53") // route lookup only
	if err != nil {
		t.Skipf("本机没有可用的 IPv4 出口，无法确定局域网地址: %v", err)
	}
	host := c.LocalAddr().(*net.UDPAddr).IP.String()
	_ = c.Close()
	return net.JoinHostPort(host, port)
}

// realInfo is someInfo with a judge server that actually answers.
func realInfo(t *testing.T) applyInfo {
	t.Helper()
	info := someInfo()
	info.ServerAddr = labServer(t)
	return info
}

// guardRail restores the machine from values read before anything happened,// guardRail restores the machine from values read before anything happened,
// whatever the test does or how it fails.
func guardRail(t *testing.T, enf *winEnforcer) usbSnapshot {
	t.Helper()
	original, err := enf.snapshotUSB()
	if err != nil {
		t.Fatalf("读取 USBSTOR 原值失败: %v", err)
	}
	t.Logf("本机原始 USBSTOR Start = %d", original.Start)

	t.Cleanup(func() {
		if err := enf.restoreUSB(original); err != nil {
			t.Errorf("清理失败：USBSTOR 未能还原为 %d: %v", original.Start, err)
		}
		_ = deleteFirewallRule(fwRuleV4)
		_ = deleteFirewallRule(fwRuleV6)
		_, _ = schtasksOutput("/Delete", "/TN", recoveryTaskName, "/F")
		_, _ = schtasksOutput("/Delete", "/TN", recoveryTickName, "/F")
		_ = os.Remove(guardJournalPath(t.TempDir()))
		if pd := os.Getenv("ProgramData"); pd != "" {
			_ = os.Remove(filepath.Join(pd, "CodeRoom", "guard.json"))
		}
		if got, err := enf.snapshotUSB(); err == nil && got.Start != original.Start {
			t.Errorf("清理后 USBSTOR 仍为 %d，应为 %d", got.Start, original.Start)
		}
	})
	return original
}

func usbStartNow(t *testing.T) uint32 {
	t.Helper()
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, usbstorKey, registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("打开 USBSTOR: %v", err)
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue(usbstorValue)
	if err != nil {
		t.Fatalf("读取 Start: %v", err)
	}
	return uint32(v)
}

func firewallRuleExists(name string) bool {
	return exec.Command("netsh", "advfirewall", "firewall", "show", "rule", "name="+name).Run() == nil
}

func taskExists(name string) bool {
	return exec.Command("schtasks", "/Query", "/TN", name).Run() == nil
}

// bothTasksExist: the boot trigger and the every-minute trigger are separate
// tasks, and a machine is only properly covered when both are present.
func bothTasksExist() bool {
	return taskExists(recoveryTaskName) && taskExists(recoveryTickName)
}

func newRealGuard(t *testing.T, enf *winEnforcer) (*Guard, string, *[]protocol.Event) {
	t.Helper()
	// The journal goes to a temp path rather than ProgramData so a test never
	// competes with a real client running on the same machine.
	path := filepath.Join(t.TempDir(), "guard.json")
	events := &[]protocol.Event{}
	g := newGuard(guardDeps{
		enf:      enf,
		jrnlPath: path,
		emit:     func(ev protocol.Event) { *events = append(*events, ev) },
		logf:     t.Logf,
	})
	return g, path, events
}

// The whole milestone in one test: lock the machine for real, confirm every
// control actually took effect, then confirm the machine is exactly as it was.
func TestRealApplyAndRelease(t *testing.T) {
	enf := requireEnforceable(t)
	original := guardRail(t, enf)
	g, path, _ := newRealGuard(t, enf)

	// Taken before anything changes, so the assertion after the apply knows
	// whether this machine had an internet connection to lose.
	reachableBefore := enf.publicReachable()
	t.Logf("封锁前能否连通公网: %v", reachableBefore)

	if err := g.Apply(bothBlocked(), realInfo(t)); err != nil {
		t.Fatalf("应用管控失败: %v", err)
	}

	if got := usbStartNow(t); got != usbStartDisabled {
		t.Errorf("USBSTOR Start = %d，应为 %d（U 盘并未真的被禁用）", got, usbStartDisabled)
	}
	for _, name := range []string{fwRuleV4, fwRuleV6} {
		if !firewallRuleExists(name) {
			t.Errorf("防火墙规则 %s 不存在（外网并未真的被封锁）", name)
		}
	}
	// "规则存在" and "外网被拦住" are not the same claim, and for a long time
	// this test only made the first one. A rule with the direction reversed,
	// an empty address range, or one sitting in a firewall that security
	// software has switched off all satisfy the check above and stop nothing.
	// Measuring it is the only way to know.
	if reachableBefore {
		if enf.publicReachable() {
			t.Errorf("规则加上了，公网地址却仍然连得通 —— 封锁没有真正生效。"+
				"防火墙关闭的配置文件: %v；代理: %q",
				enf.firewallDisabledProfiles(), enf.proxyInUse())
		}
	} else {
		t.Log("本机在封锁前就连不上公网，无法据此判断封锁是否生效")
	}
	if !bothTasksExist() {
		t.Errorf("恢复任务不完整：开机=%v 每分钟=%v",
			taskExists(recoveryTaskName), taskExists(recoveryTickName))
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("恢复账本未落盘: %v", err)
	}

	if err := g.Release("测试结束"); err != nil {
		t.Fatalf("解除管控失败: %v", err)
	}

	if got := usbStartNow(t); got != original.Start {
		t.Errorf("USBSTOR Start = %d，应还原为 %d", got, original.Start)
	}
	for _, name := range []string{fwRuleV4, fwRuleV6} {
		if firewallRuleExists(name) {
			t.Errorf("防火墙规则 %s 残留", name)
		}
	}
	if taskExists(recoveryTaskName) || taskExists(recoveryTickName) {
		t.Errorf("恢复任务残留：开机=%v 每分钟=%v",
			taskExists(recoveryTaskName), taskExists(recoveryTickName))
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("恢复账本残留")
	}
	if reachableBefore && !enf.publicReachable() {
		t.Error("解除后仍然连不上公网 —— 这台机器被留在了断网状态")
	}
}

// What the three checks see on this machine, printed rather than asserted:
// their job is to explain a room, and the useful output is the explanation.
// Run it on a lab machine where 「已管控」 is reported and students are still
// online, and it says which of the two causes is in play.
func TestRealDiagnoseWhyABlockMightNotBite(t *testing.T) {
	enf := requireEnforceable(t)
	t.Logf("公网可达: %v", enf.publicReachable())
	t.Logf("防火墙被关闭的配置文件: %v", enf.firewallDisabledProfiles())
	t.Logf("会绕过封锁的代理设置: %q", enf.proxyInUse())
}

// The crash case against real state: a journal and a locked machine, no
// process that remembers applying it. Startup has to put it back.
func TestRealSelfCheckRecoversALockedMachine(t *testing.T) {
	enf := requireEnforceable(t)
	original := guardRail(t, enf)
	g, path, _ := newRealGuard(t, enf)

	if err := g.Apply(bothBlocked(), realInfo(t)); err != nil {
		t.Fatalf("应用管控失败: %v", err)
	}
	if usbStartNow(t) != usbStartDisabled {
		t.Fatal("前置条件：U 盘应已被禁用")
	}

	// A new Guard over the same journal is what the next launch sees.
	fresh := newGuard(guardDeps{enf: enf, jrnlPath: path, logf: t.Logf})
	fresh.SelfCheck()

	if got := usbStartNow(t); got != original.Start {
		t.Errorf("自检后 USBSTOR Start = %d，应还原为 %d", got, original.Start)
	}
	if firewallRuleExists(fwRuleV4) || firewallRuleExists(fwRuleV6) {
		t.Error("自检后防火墙规则仍在")
	}
	if taskExists(recoveryTaskName) || taskExists(recoveryTickName) {
		t.Error("自检后恢复任务仍在")
	}
}

// RestoreOnly is the documented manual escape and the command the boot task
// runs. It has to work from nothing but the journal on disk.
func TestRealRestoreOnlyFromJournalAlone(t *testing.T) {
	enf := requireEnforceable(t)
	original := guardRail(t, enf)

	// Apply through a guard whose journal lives where RestoreOnly will look.
	dataDir := t.TempDir()
	g := newGuard(guardDeps{enf: enf, jrnlPath: guardJournalPath(dataDir), logf: t.Logf})
	if err := g.Apply(bothBlocked(), realInfo(t)); err != nil {
		t.Fatalf("应用管控失败: %v", err)
	}
	if usbStartNow(t) != usbStartDisabled {
		t.Fatal("前置条件：U 盘应已被禁用")
	}

	if err := RestoreOnly(dataDir, t.Logf); err != nil {
		t.Fatalf("-restore 失败: %v", err)
	}
	if got := usbStartNow(t); got != original.Start {
		t.Errorf("-restore 后 USBSTOR Start = %d，应还原为 %d", got, original.Start)
	}
	if taskExists(recoveryTaskName) || taskExists(recoveryTickName) {
		t.Error("-restore 后恢复任务仍在")
	}

	// And running it again with nothing left is a quiet no-op, because that is
	// what a teacher will do when unsure whether a machine needs it.
	if err := RestoreOnly(dataDir, t.Logf); err != nil {
		t.Errorf("对已恢复的机器再次运行 -restore 报错: %v", err)
	}
}

// The boot task has to carry a command line that actually runs. A task that
// exists but whose action is wrong looks like protection and provides none.
func TestRealRecoveryTaskPointsAtThisExecutable(t *testing.T) {
	enf := requireEnforceable(t)
	guardRail(t, enf)

	if err := enf.installRecovery(recoveryTaskName, os.Getpid(), true); err != nil {
		t.Fatalf("安装开机恢复任务失败: %v", err)
	}
	out, err := exec.Command("schtasks", "/Query", "/TN", recoveryTaskName, "/FO", "LIST", "/V").Output()
	if err != nil {
		t.Fatalf("查询任务失败: %v", err)
	}
	text := string(out)
	exe, _ := os.Executable()
	if !containsFold(text, filepath.Base(exe)) {
		t.Errorf("任务命令行里没有本程序 %s:\n%s", filepath.Base(exe), text)
	}
	if !containsFold(text, "-restore-if-gone") {
		t.Errorf("任务没有带 -restore-if-gone 参数:\n%s", text)
	}
	// The repetition is what covers a process-tree kill, which takes the
	// child watchdog with it. Without it the machine stays locked until the
	// next boot.
	if !containsFold(text, "1 分钟") && !containsFold(text, "Minute") &&
		!containsFold(text, "0:01:00") {
		t.Logf("任务重复间隔未在输出中识别出来，请人工确认：\n%s", text)
	}
	if err := enf.removeRecovery(recoveryTaskName); err != nil {
		t.Errorf("删除任务失败: %v", err)
	}
	if taskExists(recoveryTaskName) || taskExists(recoveryTickName) {
		t.Error("任务删除后仍存在")
	}
}

func containsFold(haystack, needle string) bool {
	h, n := []rune(haystack), []rune(needle)
	if len(n) == 0 {
		return true
	}
	lower := func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return r
	}
	for i := 0; i+len(n) <= len(h); i++ {
		ok := true
		for j := range n {
			if lower(h[i+j]) != lower(n[j]) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// In a lab that restores its machines on reboot the startup task must not be
// created at all - it cannot survive the restore, and a task captured into a
// machine image is exactly the kind of leftover this milestone is about.
func TestRealBootTaskSkippedWhereTheRoomRestoresItself(t *testing.T) {
	enf := requireEnforceable(t)
	original := guardRail(t, enf)
	g, _, _ := newRealGuard(t, enf)

	p := bothBlocked()
	p.RebootRestoresSystem = true
	if err := g.Apply(p, realInfo(t)); err != nil {
		t.Fatalf("应用管控失败: %v", err)
	}

	if taskExists(recoveryTaskName) {
		t.Error("会还原的机房里仍然安装了开机任务")
	}
	if !taskExists(recoveryTickName) {
		t.Error("每分钟恢复任务缺失——进程树被杀时无人兜底")
	}
	if usbStartNow(t) != usbStartDisabled {
		t.Error("管控本身没生效")
	}

	if err := g.Release("测试结束"); err != nil {
		t.Fatalf("解除失败: %v", err)
	}
	if got := usbStartNow(t); got != original.Start {
		t.Errorf("USBSTOR Start = %d，应还原为 %d", got, original.Start)
	}
	if taskExists(recoveryTickName) {
		t.Error("每分钟恢复任务残留")
	}
}

// The narrowed block, measured on the real firewall: the rule has to carry the
// computed ranges, the public internet has to actually stop, and the classroom
// - the server above all - has to stay reachable.
//
// "The rule exists" and "the rule says what we computed" are different claims,
// and reading remoteip back is the only way to make the second one. A range
// list that netsh silently reinterpreted would otherwise look like a success.
func TestRealNarrowBlockKeepsTheClassroom(t *testing.T) {
	enf := requireEnforceable(t)
	guardRail(t, enf)
	g, _, _ := newRealGuard(t, enf)
	info := realInfo(t)

	scope, err := scopeFor(info.ServerAddr, nil)
	if err != nil {
		t.Fatalf("无法确定本机网段: %v", err)
	}
	want := scope.blockedRanges()
	t.Logf("本教室网段 %s，服务端 %s，封 %d 段",
		scope.LocalSubnet(), info.ServerAddr, len(want))

	reachableBefore := enf.publicReachable()
	t.Logf("封锁前能否连通公网: %v", reachableBefore)

	if err := g.Apply(bothBlocked(), info); err != nil {
		t.Fatalf("应用管控失败: %v", err)
	}

	if got := ruleRemoteIP(t, fwRuleV4); got != strings.Join(want, ",") {
		t.Errorf("规则里的 remoteip =\n  %s\n应为\n  %s", got, strings.Join(want, ","))
	}
	if !enf.serverReachable(info.ServerAddr) {
		t.Errorf("封锁后连不上判题服务端 %s —— 学生将无法交卷", info.ServerAddr)
	}
	if st := g.Status(); !st.Internet {
		t.Errorf("外网封锁被撤回了，原因: %s", st.LeakReason)
	}
	if reachableBefore && enf.publicReachable() {
		t.Errorf("规则加上了，公网地址却仍然连得通。防火墙关闭的配置文件: %v；代理: %q",
			enf.firewallDisabledProfiles(), enf.proxyInUse())
	}

	if err := g.Release("测试结束"); err != nil {
		t.Fatalf("解除管控失败: %v", err)
	}
	if firewallRuleExists(fwRuleV4) || firewallRuleExists(fwRuleV6) {
		t.Error("防火墙规则残留")
	}
	if reachableBefore && !enf.publicReachable() {
		t.Error("解除后仍然连不上公网 —— 这台机器被留在了断网状态")
	}
}

// A whitelisted address has to appear as a gap in the blocked ranges, on the
// real rule and not only in the arithmetic.
func TestRealWhitelistCarvesAGapInTheRule(t *testing.T) {
	enf := requireEnforceable(t)
	guardRail(t, enf)
	g, _, _ := newRealGuard(t, enf)
	info := realInfo(t)

	p := bothBlocked()
	p.AllowedHosts = []string{"203.0.113.0/24"}
	if err := g.Apply(p, info); err != nil {
		t.Fatalf("应用管控失败: %v", err)
	}
	t.Cleanup(func() { _ = g.Release("测试结束") })

	got := ruleRemoteIP(t, fwRuleV4)
	if !strings.Contains(got, "203.0.112.255") || !strings.Contains(got, "203.0.114.0") {
		t.Errorf("白名单没有在规则里留出缺口: %s", got)
	}
	if strings.Contains(got, "203.0.113.") {
		t.Errorf("白名单网段本身出现在封锁范围里: %s", got)
	}
}

// ruleRemoteIP reads one rule's address list back from the firewall.
//
// netsh prints localised labels, which this file's own rules warn against
// parsing - so the value is found by position rather than by the word in front
// of it: the only line carrying commas and dashes in an address list is the
// address list.
func ruleRemoteIP(t *testing.T, name string) string {
	t.Helper()
	out, err := netshOutput("advfirewall", "firewall", "show", "rule",
		"name="+name, "verbose")
	if err != nil {
		t.Fatalf("读取规则 %s 失败: %v (%s)", name, err, out)
	}
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		v := strings.TrimSpace(parts[1])
		if strings.Count(v, "-") >= 1 && net.ParseIP(strings.SplitN(v, "-", 2)[0]) != nil {
			return v
		}
	}
	t.Fatalf("规则 %s 里没有找到地址范围:\n%s", name, out)
	return ""
}
