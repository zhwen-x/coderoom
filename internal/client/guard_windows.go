//go:build windows

package client

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// The privileged half of enforcement on Windows. Three things are changed and
// each is reversible by a single, exact operation:
//
//   - USB storage: one registry DWORD, restored to the value read before.
//   - Internet: two firewall rules with fixed names, deleted by name.
//   - Boot recovery: one scheduled task with a fixed name, deleted by name.
//
// Nothing here parses localised command output to decide what to do. That
// lesson came from M2, where a firewall check that read netsh's human-readable
// text would have behaved differently on a Chinese-language machine than on an
// English one.

const (
	usbstorKey       = `SYSTEM\CurrentControlSet\Services\USBSTOR`
	usbstorValue     = "Start"
	usbStartManual   = 3 // Windows default: driver loads when a device appears
	usbStartDisabled = 4

	fwRuleV4 = "CodeRoom-BlockInternet-v4"
	fwRuleV6 = "CodeRoom-BlockInternet-v6"
)

// publicIPv6Range is global unicast. Unique-local (fc00::/7) and link-local
// (fe80::/10) sit outside it and stay reachable, matching the IPv4 rule.
//
// A lab with IPv6 internet and only the IPv4 rule in place would look locked
// while a browser quietly preferred IPv6 - a silent hole, which is the worst
// kind.
const publicIPv6Range = "2000::/3"

func newEnforcer() enforcer { return &winEnforcer{} }

type winEnforcer struct{}

// available reports whether this process can actually change anything.
//
// Being honest here matters more than it looks. A client that cannot elevate
// but reports success would leave a teacher believing a room is locked down
// when it is not - and they would find out only afterwards, from the results.
func (w *winEnforcer) available() (bool, string) {
	if !isElevated() {
		// The exe's manifest asks for the highest rights this account has, so
		// reaching here means the account has none to give: the student is a
		// standard user. Telling them to right-click and 「以管理员身份运行」
		// would be useless advice - that asks for a password they do not have
		// - so the advice is aimed at whoever built the lab image instead.
		return false, "客户端没有管理员权限，无法执行禁用 U 盘 / 断网等管控操作。" +
			"本程序启动时已经申请过管理员权限，说明当前登录的账户本身不是管理员：" +
			"请用管理员账户登录，或在机房镜像里把学生端配置为以管理员身份启动。"
	}
	// Prove it rather than assume it: an elevated token still fails if group
	// policy has locked the key, and finding that out at apply time means
	// finding it out after the journal has been written.
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, usbstorKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return false, fmt.Sprintf("无法写入 U 盘策略注册表项（%v），"+
			"可能被组策略或安全软件锁定。", err)
	}
	k.Close()
	return true, ""
}

func isElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// --------------------------------------------------------------- USB storage

func (w *winEnforcer) snapshotUSB() (usbSnapshot, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, usbstorKey, registry.QUERY_VALUE)
	if err != nil {
		return usbSnapshot{}, fmt.Errorf("打开 %s: %w", usbstorKey, err)
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue(usbstorValue)
	if err != nil {
		return usbSnapshot{}, fmt.Errorf("读取 %s\\%s: %w", usbstorKey, usbstorValue, err)
	}
	return usbSnapshot{Start: uint32(v)}, nil
}

// disableUSBStorage stops the USB mass-storage driver from loading for newly
// attached devices.
//
// It does not eject a stick that is already plugged in: the driver is already
// loaded for it and stays loaded until it is removed. That gap is real and is
// documented for teachers rather than papered over - the M3 monitor still
// reports a drive that was already there, so the teacher sees it either way.
func (w *winEnforcer) disableUSBStorage() error {
	return setUSBStart(usbStartDisabled)
}

func (w *winEnforcer) restoreUSB(s usbSnapshot) error {
	// Restore exactly what was read, not a hard-coded 3: a machine whose
	// administrator had already disabled USB storage must stay that way.
	start := s.Start
	if start == 0 {
		// Never observed in practice (0 is "boot start", meaningless for
		// USBSTOR), but a zero here almost certainly means a journal written
		// before the value was read. Manual is the Windows default and the
		// safe side to err on: a working USB port, not a dead one.
		start = usbStartManual
	}
	return setUSBStart(start)
}

func setUSBStart(v uint32) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, usbstorKey, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("打开 %s: %w", usbstorKey, err)
	}
	defer k.Close()
	if err := k.SetDWordValue(usbstorValue, v); err != nil {
		return fmt.Errorf("设置 %s\\%s=%d: %w", usbstorKey, usbstorValue, v, err)
	}
	return nil
}

// ----------------------------------------------------------------- firewall

func (w *winEnforcer) snapshotFirewall() (firewallSnapshot, error) {
	return firewallSnapshot{Rules: []string{fwRuleV4, fwRuleV6}}, nil
}

// blockInternet writes the two rules. What to block was decided above this
// layer; this function adds exactly what it is handed, so that the decision
// stays testable on a machine with no firewall.
func (w *winEnforcer) blockInternet(ranges ipv4Ranges) error {
	if len(ranges) == 0 {
		return fmt.Errorf("没有可封的地址范围")
	}

	// Delete first: a leftover rule from a previous run would otherwise make
	// `add` fail or produce a duplicate that restore only half removes.
	_ = deleteFirewallRule(fwRuleV4)
	_ = deleteFirewallRule(fwRuleV6)

	if err := addBlockRule(fwRuleV4, strings.Join(ranges, ",")); err != nil {
		return err
	}
	if err := addBlockRule(fwRuleV6, publicIPv6Range); err != nil {
		_ = deleteFirewallRule(fwRuleV4)
		return err
	}
	return nil
}

func (w *winEnforcer) restoreFirewall(s firewallSnapshot) error {
	rules := s.Rules
	if len(rules) == 0 {
		// An older or truncated journal: fall back to the names this build
		// knows, so a machine is never left blocked for want of a list.
		rules = []string{fwRuleV4, fwRuleV6}
	}
	var firstErr error
	for _, name := range rules {
		if err := deleteFirewallRule(name); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func addBlockRule(name, remoteIP string) error {
	return netsh("advfirewall", "firewall", "add", "rule",
		"name="+name, "dir=out", "action=block", "enable=yes",
		"profile=any", "remoteip="+remoteIP,
		"description=CodeRoom 考试期间临时禁止访问外网，考试结束自动删除")
}

// deleteFirewallRule removes a rule by exact name. Deleting a rule that is not
// there is reported by netsh as an error; that is a success for our purposes,
// since the goal is "this rule does not exist".
func deleteFirewallRule(name string) error {
	out, err := netshOutput("advfirewall", "firewall", "delete", "rule", "name="+name)
	if err == nil {
		return nil
	}
	if ruleAbsent(name) {
		return nil
	}
	return fmt.Errorf("删除防火墙规则 %s 失败: %w (%s)", name, err, strings.TrimSpace(out))
}

// ruleAbsent asks the firewall whether a rule exists, by exit status rather
// than by reading netsh's localised text.
func ruleAbsent(name string) bool {
	_, err := netshOutput("advfirewall", "firewall", "show", "rule", "name="+name)
	return err != nil
}

func netsh(args ...string) error {
	out, err := netshOutput(args...)
	if err != nil {
		return fmt.Errorf("netsh %s: %w (%s)",
			strings.Join(args, " "), err, strings.TrimSpace(out))
	}
	return nil
}

func netshOutput(args ...string) (string, error) {
	cmd := exec.Command("netsh", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// -------------------------------------------------- is the block real?

// publicProbeTargets are the addresses used to find out whether this machine
// can still reach the internet.
//
// Three different operators in three different /8s, all of them inside the
// ranges publicIPv4Ranges blocks, all answering TCP so the probe needs no DNS
// - name resolution is itself one of the things the block takes away, and a
// probe that depended on it would report every blocked machine as unreachable
// for the wrong reason. Chosen by measurement on a real lab network rather
// than by reputation: 8.8.8.8 and DNSPod were either slow or filtered there.
var publicProbeTargets = []string{
	"114.114.114.114:53",
	"223.5.5.5:53",
	"1.2.4.8:53",
}

// publicProbeTimeout is short on purpose. This runs inside Apply, twice, and
// every working target answered in well under 150ms on the test machine; a
// generous timeout would only make a blocked machine wait longer to find out
// what it already knows.
const publicProbeTimeout = 1500 * time.Millisecond

// publicReachable dials the probe targets in parallel and reports whether any
// of them answered.
func (w *winEnforcer) publicReachable() bool {
	type result struct{ ok bool }
	ch := make(chan result, len(publicProbeTargets))
	for _, addr := range publicProbeTargets {
		go func(addr string) {
			c, err := net.DialTimeout("tcp4", addr, publicProbeTimeout)
			if err == nil {
				_ = c.Close()
			}
			ch <- result{ok: err == nil}
		}(addr)
	}
	for range publicProbeTargets {
		if (<-ch).ok {
			return true
		}
	}
	return false
}

// serverProbeTimeout is generous next to publicProbeTimeout: this answer
// decides whether to take the block back off, and a slow switch on a busy lab
// network must not be read as "the server is gone".
const serverProbeTimeout = 3 * time.Second

// serverReachable reports whether the judge server answers on its own port.
//
// A direct TCP dial rather than the client's HTTP path: this runs while the
// block is in force and has to measure the thing the firewall can break -
// whether packets reach that address at all - without HTTP keep-alives or a
// cached connection making it look fine.
func (w *winEnforcer) serverReachable(addr string) bool {
	c, err := net.DialTimeout("tcp4", addr, serverProbeTimeout)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// Firewall profile switches, read from the registry rather than from netsh:
// the value is a DWORD with the same meaning in every language, while
// "netsh advfirewall show allprofiles state" prints localised text that would
// have to be matched per language - the mistake this file's header warns
// about.
const firewallPolicyKey = `SYSTEM\CurrentControlSet\Services\SharedAccess\Parameters\FirewallPolicy`

var firewallProfiles = []struct{ key, name string }{
	{"DomainProfile", "域"},
	{"StandardProfile", "专用"}, // what the UI calls 专用网络
	{"PublicProfile", "公用"},
}

// firewallDisabledProfiles lists the profiles whose firewall is switched off.
//
// A missing value counts as on, which is the Windows default. Erring that way
// matters: this feeds a warning shown to a teacher, and inventing one on a
// machine that is in fact protected would teach them to ignore the real ones.
func (w *winEnforcer) firewallDisabledProfiles() []string {
	var off []string
	for _, p := range firewallProfiles {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE,
			firewallPolicyKey+`\`+p.key, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		v, _, err := k.GetIntegerValue("EnableFirewall")
		k.Close()
		if err == nil && v == 0 {
			off = append(off, p.name)
		}
	}
	return off
}

// proxyInUse reports the proxy this machine browses through, when that proxy
// sits somewhere the block cannot reach.
//
// WinINET's per-user setting is the one that matters: it is what Edge, Chrome
// and anything else using the system proxy follow, and it is what a lab image
// configures when the school routes web traffic through a proxy server. A
// proxy on a public address needs no warning - the block already stops it.
func (w *winEnforcer) proxyInUse() string {
	k, err := registry.OpenKey(registry.CURRENT_USER,
		`Software\Microsoft\Windows\CurrentVersion\Internet Settings`,
		registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	if on, _, err := k.GetIntegerValue("ProxyEnable"); err != nil || on == 0 {
		return ""
	}
	server, _, err := k.GetStringValue("ProxyServer")
	if err != nil || strings.TrimSpace(server) == "" {
		return ""
	}
	if !proxyBypassesBlock(server) {
		return ""
	}
	return strings.TrimSpace(server)
}

// ------------------------------------------------------------ boot recovery

// installRecovery registers the scheduled tasks that restore this machine even
// if no CodeRoom process ever runs on it again.
//
// The startup task covers the case nothing else can: the power goes out
// mid-exam. The journal survives on disk, but something has to read it, and
// the client may not be launched for days. A SYSTEM task at boot needs no
// student, no login and no network.
//
// bootTask is false in labs whose machines revert to a clean image on restart.
// There the startup task is not a weaker safety net, it is a non-functional
// one - the restore removes the task registration too - and the reboot itself
// is what undoes the lock.
func (w *winEnforcer) installRecovery(taskName string, ownerPID int, bootTask bool) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("定位本程序路径: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	// schtasks takes the command as one argument; the inner quotes are what
	// survive a path with spaces, which "Program Files" guarantees.
	action := fmt.Sprintf(`"%s" -restore-if-gone %d`, exe, ownerPID)

	// At startup: the power-cut case.
	if bootTask {
		if err := schtasks("/Create", "/TN", taskName, "/TR", action,
			"/SC", "ONSTART", "/RU", "SYSTEM", "/RL", "HIGHEST", "/F"); err != nil {
			return err
		}
	} else {
		// A stale task from a run under the previous setting would otherwise
		// outlive the change.
		_ = deleteTask(taskName)
	}
	// Every minute: the case where the client's process tree was killed and
	// took the watchdog with it. Repeating is safe because the command does
	// nothing while the client that applied the lock is still alive. This one
	// is always installed - a process-tree kill has nothing to do with
	// whether the room restores on reboot.
	if err := schtasks("/Create", "/TN", recoveryTickName, "/TR", action,
		"/SC", "MINUTE", "/MO", "1", "/RU", "SYSTEM", "/RL", "HIGHEST", "/F"); err != nil {
		if bootTask {
			_, _ = schtasksOutput("/Delete", "/TN", taskName, "/F")
		}
		return err
	}
	return nil
}

func (w *winEnforcer) removeRecovery(taskName string) error {
	var firstErr error
	// Both are removed whatever the journal recorded, so an older journal that
	// names only one cannot leave the other behind running every minute.
	for _, name := range []string{taskName, recoveryTickName} {
		if err := deleteTask(name); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func deleteTask(name string) error {
	out, err := schtasksOutput("/Delete", "/TN", name, "/F")
	if err == nil {
		return nil
	}
	if _, qErr := schtasksOutput("/Query", "/TN", name); qErr != nil {
		return nil // already gone, which is the state we wanted
	}
	return fmt.Errorf("删除计划任务 %s 失败: %w (%s)", name, err, strings.TrimSpace(out))
}

func schtasks(args ...string) error {
	out, err := schtasksOutput(args...)
	if err != nil {
		return fmt.Errorf("schtasks %s: %w (%s)",
			strings.Join(args, " "), err, strings.TrimSpace(out))
	}
	return nil
}

func schtasksOutput(args ...string) (string, error) {
	cmd := exec.Command("schtasks", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// -------------------------------------------------------------------- paths

// guardJournalPath puts the recovery record somewhere a student cannot delete.
//
// Not in the portable data directory: that sits next to the executable, in the
// student's own hands, and deleting it would strand the machine with no record
// of what to undo. ProgramData needs administrator rights to write - which the
// process has, since nothing is enforced without them.
func guardJournalPath(dataDir string) string {
	if pd := os.Getenv("ProgramData"); pd != "" {
		return filepath.Join(pd, "CodeRoom", "guard.json")
	}
	return filepath.Join(dataDir, "guard.json")
}

// processAlive reports whether a PID is still running. A process that has
// exited but whose handle is still open counts as gone.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == 259 // STILL_ACTIVE
}

// rebootedSince reports whether the machine has booted since the given moment.
// After a restart the recorded owner PID means nothing - it may belong to an
// unrelated process - so this is checked before the PID is trusted.
func rebootedSince(ms int64) bool {
	bootedAt := time.Now().Add(-windows.DurationSinceBoot())
	return bootedAt.UnixMilli() > ms
}

// ----------------------------------------------------------------- watchdog

// waitForProcessExit blocks until the given process ends. The handle wait is
// exact: no polling interval during which a killed client leaves the machine
// locked.
func waitForProcessExit(ctx context.Context, pid int) {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return // already gone, or not ours to wait on: treat as exited
	}
	defer windows.CloseHandle(h)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = windows.WaitForSingleObject(h, windows.INFINITE)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// spawnWatchdog starts this executable again as a watchdog for the current
// process.
func spawnWatchdog(dataDir string) (*os.Process, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, "-watchdog", fmt.Sprint(os.Getpid()), "-data", dataDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow: true,
		// Its own process group, so a Ctrl+C aimed at the client does not also
		// kill the thing whose job is to clean up after the client.
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Process, nil
}
