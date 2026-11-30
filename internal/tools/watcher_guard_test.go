package tools

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestProcPGIDSpaceyComm(t *testing.T) {
	// comm may contain spaces/parens; a naive Fields(f[4]) read then lands
	// on PPID. Copy /bin/sh to a name with a space and verify procPGID
	// still returns the real pgid.
	dir := t.TempDir()
	bin := dir + "/my proc (x)"
	b, err := os.ReadFile("/bin/sh")
	if err != nil {
		t.Skip("no /bin/sh:", err)
	}
	if err := os.WriteFile(bin, b, 0o755); err != nil {
		t.Skip("copy failed:", err)
	}
	cmd := exec.Command(bin, "-c", "sleep 30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Skip("start failed:", err)
	}
	defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }()
	// confirm the kernel really gave it the spacey comm
	for i := 0; i < 20; i++ {
		if c, err := os.ReadFile("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/comm"); err == nil {
			if len(c) > 0 && string(c[0]) == "m" {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	c, _ := os.ReadFile("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/comm")
	t.Logf("comm=%q", string(c))
	if pg := procPGID(cmd.Process.Pid); pg != cmd.Process.Pid {
		t.Fatalf("procPGID=%d, want %d (setsid leader)", pg, cmd.Process.Pid)
	}
}

func TestProcIsWatcherAnchoring(t *testing.T) {
	sid := "(Session ID: 7)"
	// A bystander whose separate args each carry one string must NOT pass.
	// Two commands keep dash from tail-exec'ing away the argv.
	cmd := exec.Command("/bin/sh", "-c", fmt.Sprintf("sleep 30 # %s filler %s\n:", watcherSentinel, sid))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }()
	// The `sh -c` arg contains both strings but starts with "sleep", not the
	// sentinel, so it must be rejected. Wait for exec so cmdline is real.
	for i := 0; i < 40; i++ {
		if cb, _ := os.ReadFile("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/cmdline"); len(cb) > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if procIsWatcher(cmd.Process.Pid, watcherSentinel, sid) {
		t.Fatal("bystander with both strings in one arg passed the guard")
	}
	// The real watcher shape: first script line is the sentinel. The
	// trailing `:` keeps dash from tail-exec'ing `sleep` away on shells
	// where that optimization applies (the real watcher's last command is
	// inside a while loop, so it is immune).
	w := exec.Command("sh", "-c", fmt.Sprintf("%s (Session ID: 7)\nsleep 30\n:\n", watcherSentinel))
	w.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-w.Process.Pid, syscall.SIGKILL) }()
	// /proc/<pid>/cmdline is populated only after the child execs.
	ok := false
	for i := 0; i < 40 && !ok; i++ {
		ok = procIsWatcher(w.Process.Pid, watcherSentinel, sid)
		if !ok {
			time.Sleep(25 * time.Millisecond)
		}
	}
	if !ok {
		t.Fatal("real watcher shape rejected by the guard")
	}
	// Wrong session id must not match.
	if procIsWatcher(w.Process.Pid, watcherSentinel, "(Session ID: 8)") {
		t.Fatal("matched a different session id")
	}
}
