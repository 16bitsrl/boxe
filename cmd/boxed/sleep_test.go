package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func runningVM(t *testing.T, h *Hypervisor, name string) VM {
	t.Helper()
	v := VM{Name: name, Index: 2, CPUs: 1, Mem: "1G"}
	if err := h.Create(v, h.BaseSnapshot, ""); err != nil {
		t.Fatal(err)
	}
	return v
}

// Sleeping saves the VM's memory to disk and ends its hypervisor.
func TestSleepSavesTheVM(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	if err := h.Sleep(v); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ch-remote --api-socket " + sock("test") + " pause",
		"ch-remote --api-socket " + sock("test") + " snapshot file://" + h.sleepDir("test"),
		"ch-remote --api-socket " + sock("test") + " shutdown-vmm"} {
		if !f.ran(want) {
			t.Errorf("did not run %q", want)
		}
	}
	if s := h.State("test"); s != "sleeping" {
		t.Errorf("state %q, want sleeping", s)
	}
	// After a host reboot it stays asleep, until someone needs it.
	f.cmds = nil
	if err := h.Start(v); err != nil || f.ran("systemd-run") {
		t.Errorf("Start booted a sleeping VM (%v)", err)
	}
}

// A snapshot that fails leaves the VM running as before.
func TestSleepFailureResumes(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	f.fail["ch-remote --api-socket "+sock("test")+" snapshot"] = true
	if err := h.Sleep(v); err == nil {
		t.Fatal("no error")
	}
	if !f.ran("ch-remote --api-socket " + sock("test") + " resume") {
		t.Error("the VM was left paused")
	}
	if s := h.State("test"); s != "running" {
		t.Errorf("state %q, want running", s)
	}
}

// Waking restores the VM where it was, with the disk's current device: a
// zvol may get another /dev/zdN after a host reboot.
func TestWakeRestores(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	if err := h.Sleep(v); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(h.sleepDir("test"), "config.json")
	f.cmds = nil
	if err := h.Wake(v); err != nil {
		t.Fatal(err)
	}
	var run string
	for _, c := range f.cmds {
		if strings.HasPrefix(c, "systemd-run") {
			run = c
		}
	}
	for _, want := range []string{"--restore source_url=file://" + h.sleepDir("test") + ",memory_restore_mode=copy,resume=false",
		"-p User=", "-p NoNewPrivileges=yes"} {
		if !strings.Contains(run, want) && !(want == "-p User=" && h.VMUser == "") {
			t.Errorf("systemd-run lacks %q:\n%s", want, run)
		}
	}
	// Not restarted from the same memory after a crash: the disk has moved on.
	if strings.Contains(run, "Restart=on-failure") {
		t.Errorf("a restored VM restarts from its old memory:\n%s", run)
	}
	if exists(cfg) {
		t.Error("the snapshot is still there: it could be restored again over a newer disk")
	}
	if s := h.State("test"); s != "running" {
		t.Errorf("state %q", s)
	}
}

// Waking reads the saved memory back first: a VM with a lot of it, on a slow
// disk, gets longer.
func TestWakeTimeoutGrowsWithRAM(t *testing.T) {
	small, big := wakeTimeout(VM{Mem: "1G"}), wakeTimeout(VM{Mem: "32G"})
	if small < 30*time.Second || small > time.Minute {
		t.Errorf("1G: %s", small)
	}
	if big < 2*time.Minute || big > 5*time.Minute {
		t.Errorf("32G: %s", big)
	}
}

func TestWakeRewritesPaths(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	h.Sleep(v)
	f.fail["systemd-run"] = true // keep the snapshot to look at it
	if err := h.Wake(v); err == nil {
		t.Fatal("no error")
	}
	b, err := os.ReadFile(filepath.Join(h.sleepDir("test"), "config.json"))
	if err != nil {
		t.Fatal("a failed wake lost the snapshot:", err)
	}
	var c struct {
		Disks []struct{ Path string }
		Net   []struct{ Tap, MAC string }
		Vsock struct{ Socket string }
		CPUs  struct {
			Boot int `json:"boot_vcpus"`
		}
	}
	json.Unmarshal(b, &c)
	disk, _ := filepath.EvalSymlinks(h.dev("test"))
	if c.Disks[0].Path != disk || c.Disks[1].Path != h.config("test") || c.Net[0].Tap != "tap2" ||
		c.Net[0].MAC != v.MAC() || c.Vsock.Socket != vsockPath("test") {
		t.Errorf("paths not rewritten: %+v", c)
	}
	if c.CPUs.Boot != 2 {
		t.Error("other settings lost")
	}
	if s := h.State("test"); s != "sleeping" {
		t.Errorf("state %q after a failed wake, want sleeping", s)
	}
}

// Powering off a sleeping VM forgets its memory: restart boots it afresh.
func TestStopForgetsSleep(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	h.Sleep(v)
	if err := h.Stop(v); err != nil {
		t.Fatal(err)
	}
	f.cmds = nil
	h.Start(v)
	if !f.ran("systemd-run") || h.State("test") != "running" {
		t.Error("restart did not boot the VM")
	}
}

func TestSleepAndWakeCommands(t *testing.T) {
	c := newCLI(t, "alice", "bob")
	c.must("alice", "new test")
	if _, _, ok := c.run("bob", "sleep test"); ok {
		t.Error("bob put alice's VM to sleep")
	}
	c.must("alice", "sleep test")
	var list []vmJSON
	c.json("alice", "ls --json", &list)
	if list[0].State != "sleeping" {
		t.Errorf("state %q", list[0].State)
	}
	if out := c.must("alice", "wake test"); !strings.Contains(out, "test is awake") {
		t.Errorf("wake: %q", out)
	}
	c.json("alice", "ls --json", &list)
	if list[0].State != "running" {
		t.Errorf("state after wake %q", list[0].State)
	}
}

// ssh <vm>.boxe wakes the VM: users never need to know it slept.
func TestJumpWakesTheVM(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test")
	c.must("alice", "sleep test")
	conn, err := c.conn["alice"].Dial("tcp", "test.boxe:22")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if s := c.box.hv.State("test"); s != "running" {
		t.Errorf("state %q after a jump", s)
	}
}

// A VM sleeps after a while without SSH or web connections and without
// using the CPU; unless its owner keeps it awake.
func TestIdleVMsSleep(t *testing.T) {
	c := newCLI(t, "alice")
	b, f := c.box, c.host
	b.sleepAfter = 30 * time.Minute
	c.must("alice", "new idle")
	c.must("alice", "new busy")
	c.must("alice", "new connected")
	c.must("alice", "new awake")
	c.must("alice", "keep-awake awake on")
	conn, err := c.conn["alice"].Dial("tcp", "connected.boxe:22")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	now := time.Now()
	for i := range 40 {
		at := now.Add(time.Duration(i) * time.Minute)
		f.mu.Lock()
		f.cpu[unit("busy")] += int64(30 * time.Second) // half a CPU
		f.cpu[unit("idle")] += int64(time.Second / 2)  // under 1%
		f.mu.Unlock()
		b.sleepIdle(at)
	}
	want := map[string]string{"idle": "sleeping", "busy": "running", "connected": "running", "awake": "running"}
	for name, state := range want {
		if s := b.hv.State(name); s != state {
			t.Errorf("%s: %s, want %s", name, s, state)
		}
	}
	var list []vmJSON
	c.json("alice", "ls --json", &list)
	for _, v := range list {
		if v.KeepAwake != (v.Name == "awake") {
			t.Errorf("%s: keep_awake %v", v.Name, v.KeepAwake)
		}
	}
}

// Without -sleep-after, VMs never sleep by themselves.
func TestNoSleepByDefault(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new idle")
	for i := range 120 {
		c.box.sleepIdle(time.Now().Add(time.Duration(i) * time.Minute))
	}
	if s := c.box.hv.State("idle"); s != "running" {
		t.Errorf("state %q", s)
	}
}

// The RAM quota counts the VMs that are awake: sleeping ones use none.
// Waking one up makes room by putting the member's other idle VMs to sleep,
// the longest unused first; VMs in use or kept awake are left alone.
func TestQuotaCountsAwakeVMs(t *testing.T) {
	c := newCLI(t, "alice", "bob")
	c.box.limits = Limits{UserMem: 4096}
	c.must("alice", "new a1 --mem 2G")
	c.must("alice", "new b1 --mem 2G")
	if _, _, ok := c.run("alice", "new c1 --mem 1G"); ok {
		t.Fatal("created a VM over the quota")
	}
	c.must("bob", "new d1 --mem 4G") // bob has his own quota
	c.must("alice", "sleep a1")
	c.must("alice", "new c1 --mem 1G")
	state := func(name string) string { return c.box.hv.State(name) }

	// a needs 2G: b is in use, so c goes to sleep.
	c.box.busy("b1", 1)
	c.must("alice", "wake a1")
	if state("a1") != "running" || state("b1") != "running" || state("c1") != "sleeping" {
		t.Fatalf("a1 %s, b1 %s, c1 %s", state("a1"), state("b1"), state("c1"))
	}
	// Nothing left to put to sleep: b is in use, a is kept awake.
	c.must("alice", "keep-awake a1 on")
	for _, cmd := range []string{"wake c1", "restart c1"} {
		out, errOut, ok := c.run("alice", cmd)
		if ok || !strings.Contains(out+errOut, "sleep") {
			t.Errorf("%s: %q %q, want a refusal that says to put a VM to sleep", cmd, out, errOut)
		}
	}
	if state("c1") != "sleeping" {
		t.Errorf("c1 %s", state("c1"))
	}
	// Once b is free, the oldest idle VM makes room.
	c.box.busy("b1", -1)
	c.must("alice", "wake c1")
	if state("b1") != "sleeping" || state("c1") != "running" || state("d1") != "running" {
		t.Errorf("b1 %s, c1 %s, d1 %s", state("b1"), state("c1"), state("d1"))
	}
}

// The awake VMs of all members share the host's RAM: when it is full, a new
// or waking VM puts to sleep someone's VM that nobody has used for a while,
// never one in use, recently used or kept awake. Otherwise the host runs
// out of memory and its OOM killer cuts the power of the biggest VM.
func TestHostRAMIsShared(t *testing.T) {
	c := newCLI(t, "alice", "bob")
	b := c.box
	b.limits = Limits{HostMem: 4096}
	state := func(name string) string { return b.hv.State(name) }
	unused := func(name string, d time.Duration) {
		b.actMu.Lock()
		b.activityOf(name, time.Now()).last = time.Now().Add(-d)
		b.actMu.Unlock()
	}
	c.must("alice", "new a1 --mem 2G")
	c.must("bob", "new b1 --mem 2G")
	// Both were just used: no room.
	if out, errOut, ok := c.run("alice", "new c1 --mem 1G"); ok || !strings.Contains(out+errOut, "RAM") {
		t.Fatalf("new on a full host: %q %q", out, errOut)
	}
	// bob's VM has been unused for an hour: it makes room.
	unused("b1", time.Hour)
	c.must("alice", "new c1 --mem 1G")
	if state("b1") != "sleeping" || state("a1") != "running" || state("c1") != "running" {
		t.Fatalf("a1 %s, b1 %s, c1 %s", state("a1"), state("b1"), state("c1"))
	}
	// bob wakes it: alice's VMs are in use, kept awake or just used.
	c.must("alice", "keep-awake a1 on")
	unused("a1", time.Hour)
	b.busy("c1", 1)
	if out, errOut, ok := c.run("bob", "wake b1"); ok || !strings.Contains(out+errOut, "RAM") {
		t.Fatalf("wake on a full host: %q %q", out, errOut)
	}
	b.busy("c1", -1)
	unused("c1", 2*time.Minute)
	if _, _, ok := c.run("bob", "wake b1"); ok {
		t.Fatal("put to sleep a VM used 2 minutes ago")
	}
	unused("c1", time.Hour)
	c.must("bob", "wake b1")
	if state("b1") != "running" || state("a1") != "running" || state("c1") != "sleeping" {
		t.Errorf("a1 %s, b1 %s, c1 %s", state("a1"), state("b1"), state("c1"))
	}
}

// A copy never puts its source to sleep to make room: a fork pauses it.
func TestCopyKeepsItsSourceAwake(t *testing.T) {
	c := newCLI(t, "alice")
	b := c.box
	b.limits = Limits{HostMem: 3072}
	c.must("alice", "new a1 --mem 2G")
	b.actMu.Lock()
	b.activityOf("a1", time.Now()).last = time.Now().Add(-time.Hour)
	b.actMu.Unlock()
	if _, _, ok := c.run("alice", "cp a1 a2"); ok {
		t.Fatal("copied over the host's RAM")
	}
	if s := b.hv.State("a1"); s != "running" {
		t.Errorf("source %s", s)
	}
}

// The idle loop picks a VM, then waits for the lock; meanwhile a wake can
// put that VM to sleep to make room, or someone can use it and leave.
func TestIdleSleepRechecksUnderTheLock(t *testing.T) {
	c := newCLI(t, "alice")
	b := c.box
	b.sleepAfter = 30 * time.Minute
	c.must("alice", "new gone")
	c.must("alice", "new used")
	vms, _ := b.store.List("alice")
	// gone: already asleep, its activity forgotten.
	c.must("alice", "sleep gone")
	b.actMu.Lock()
	delete(b.act, "gone")
	b.actMu.Unlock()
	// used: someone connected and left after the loop looked at it.
	b.busy("used", 1)
	b.busy("used", -1)

	for _, v := range vms {
		b.sleepIfIdle(v, time.Now().Add(time.Minute))
	}
	if s := b.hv.State("used"); s != "running" {
		t.Errorf("used: %s, want running", s)
	}
}

// The VM is restored paused and its snapshot deleted before it runs on: once
// it runs, its disk moves on from that memory, which must never come back.
// Even if boxed loses sight of it right after.
func TestWakeNeverRestoresTheSameMemoryTwice(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	if err := h.Sleep(v); err != nil {
		t.Fatal(err)
	}
	f.fail["ch-remote --api-socket "+sock("test")+" resume"] = true
	if err := h.Wake(v); err == nil {
		t.Fatal("no error")
	}
	if h.Sleeping("test") {
		t.Error("the snapshot outlived a restore that may have run")
	}
	if s := h.State("test"); s == "running" {
		t.Errorf("state %q: a VM restored but not resumed was left behind", s)
	}
}

// A boxed that stopped between restore and resume leaves the VM paused, its
// snapshot unused: the next wake starts over.
func TestWakeAfterAnInterruptedWake(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	if err := h.Sleep(v); err != nil {
		t.Fatal(err)
	}
	f.running[unit("test")], f.paused[unit("test")] = true, true
	if err := h.Wake(v); err != nil {
		t.Fatal(err)
	}
	if h.Sleeping("test") || h.State("test") != "running" || f.paused[unit("test")] {
		t.Errorf("state %q, sleeping %v, paused %v", h.State("test"), h.Sleeping("test"), f.paused[unit("test")])
	}
}

// cronAt is a schedule answer with a crontab line that runs at t (UTC).
func cronAt(t time.Time) string {
	t = t.UTC()
	return fmt.Sprintf("localtime /usr/share/zoneinfo/Etc/UTC\n--- crontab boxedev\n%d %d %d %d * /home/boxedev/backup.sh\n",
		t.Minute(), t.Hour(), t.Day(), int(t.Month()))
}

// A VM goes to sleep with the time of the next job scheduled in it (cron,
// systemd timers), and ls says when it wakes up for it.
func TestSleepRecordsTheNextJob(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test")
	job := time.Now().Add(2 * time.Hour).Truncate(time.Minute)
	c.host.schedule["test"] = cronAt(job)
	wakes := job.Add(-wakeLead)
	if out := c.must("alice", "sleep test"); !strings.Contains(out, wakes.Local().Format("15:04")) {
		t.Errorf("sleep does not say when it wakes up: %q", out)
	}
	var list []vmJSON
	c.json("alice", "ls --json", &list)
	if list[0].State != "sleeping" || list[0].WakesAt != wakes.UTC().Format(time.RFC3339) {
		t.Errorf("state %q, wakes_at %q, want %s", list[0].State, list[0].WakesAt, wakes.UTC().Format(time.RFC3339))
	}
	if out := c.must("alice", "ls"); !strings.Contains(out, "sleeping (wakes "+wakes.Local().Format("15:04")+")") {
		t.Errorf("ls:\n%s", out)
	}
	c.must("alice", "wake test")
	list = nil
	c.json("alice", "ls --json", &list)
	if list[0].WakesAt != "" {
		t.Errorf("awake, wakes_at %q", list[0].WakesAt)
	}
}

// VMs from an older image, whose boxe-agent does not know schedule (or
// without one), sleep as before: nothing wakes them up.
func TestOlderImagesJustSleep(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new old")
	c.must("alice", "new older")
	c.host.agentErr["schedule"] = "unknown command"
	c.must("alice", "sleep old")
	c.host.noAgent = true
	c.must("alice", "sleep older")
	var list []vmJSON
	c.json("alice", "ls --json", &list)
	for _, v := range list {
		if v.State != "sleeping" || v.WakesAt != "" {
			t.Errorf("%s: state %q, wakes_at %q", v.Name, v.State, v.WakesAt)
		}
	}
}

// A sleeping VM wakes up shortly before its job, so that the job runs on
// time inside it, and goes back to sleep soon after the job is done.
func TestVMWakesForItsJobs(t *testing.T) {
	c := newCLI(t, "alice")
	b, f := c.box, c.host
	b.sleepAfter = 30 * time.Minute
	c.must("alice", "new test")
	job := time.Now().Add(20 * time.Minute).Truncate(time.Minute)
	f.schedule["test"] = cronAt(job)
	c.must("alice", "sleep test")

	b.wakeJobs(job.Add(-2 * wakeLead))
	if s := b.hv.State("test"); s != "sleeping" {
		t.Fatalf("%s too early", s)
	}
	b.wakeJobs(job.Add(-wakeLead))
	if s := b.hv.State("test"); s != "running" {
		t.Fatalf("%s at the job's time", s)
	}
	// The job runs for a while, then the VM is idle again.
	b.sleepIdle(job.Add(-30 * time.Second))
	f.mu.Lock()
	f.cpu[unit("test")] += int64(20 * time.Second)
	f.mu.Unlock()
	b.sleepIdle(job.Add(30 * time.Second))
	b.sleepIdle(job.Add(90 * time.Second))
	if s := b.hv.State("test"); s != "running" {
		t.Fatalf("%s while its job may still run", s)
	}
	b.sleepIdle(job.Add(150 * time.Second))
	if s := b.hv.State("test"); s != "sleeping" {
		t.Fatalf("%s after its job, want sleeping well before -sleep-after", s)
	}
	// Until the same time next year.
	v, _ := b.store.Get("test")
	if want := job.UTC().AddDate(1, 0, 0); !v.NextJob.Equal(want) {
		t.Errorf("next job %s, want %s", v.NextJob, want)
	}
}

// Someone who connects to a VM woken up for a job makes it a VM in use, which
// sleeps after -sleep-after as usual.
func TestUseAfterAJobKeepsTheVMAwake(t *testing.T) {
	c := newCLI(t, "alice")
	b := c.box
	b.sleepAfter = 30 * time.Minute
	c.must("alice", "new test")
	job := time.Now().Add(20 * time.Minute).Truncate(time.Minute)
	c.host.schedule["test"] = cronAt(job)
	c.must("alice", "sleep test")
	b.wakeJobs(job.Add(-wakeLead))
	b.busy("test", 1)
	b.busy("test", -1)
	for i := range 10 {
		b.sleepIdle(job.Add(time.Duration(i) * time.Minute))
	}
	if s := b.hv.State("test"); s != "running" {
		t.Errorf("%s, want running", s)
	}
}

// An idle VM whose next job is due soon stays awake for it: going to sleep
// for a few minutes is not worth it.
func TestIdleVMStaysAwakeForAJobSoon(t *testing.T) {
	c := newCLI(t, "alice")
	b := c.box
	b.sleepAfter = 30 * time.Minute
	c.must("alice", "new test")
	now := time.Now()
	job := now.Add(38 * time.Minute).Truncate(time.Minute)
	c.host.schedule["test"] = cronAt(job)
	for i := range 45 {
		at := now.Add(time.Duration(i) * time.Minute)
		b.sleepIdle(at)
		if s := b.hv.State("test"); at.Before(job) && s != "running" {
			t.Fatalf("%s at %s, with a job at %s", s, at, job)
		}
	}
	if s := b.hv.State("test"); s != "sleeping" {
		t.Errorf("%s after the job", s)
	}
}

// Waking up for a job respects the owner's RAM quota, like any wake: if the
// VM does not fit, that run is skipped and it wakes up for the next one.
func TestJobWakeRespectsTheQuota(t *testing.T) {
	c := newCLI(t, "alice")
	b := c.box
	b.limits = Limits{UserMem: 4096}
	c.must("alice", "new a1 --mem 2G")
	c.must("alice", "new b1 --mem 2G")
	c.host.schedule["a1"] = "localtime /usr/share/zoneinfo/Etc/UTC\n--- crontab boxedev\n*/10 * * * * x\n"
	c.must("alice", "sleep a1")
	c.must("alice", "new c1 --mem 2G")
	b.busy("b1", 1)
	b.busy("c1", 1)
	v, _ := b.store.Get("a1")
	due := v.NextJob
	if due.IsZero() {
		t.Fatal("no job")
	}
	b.wakeJobs(due.Add(-wakeLead))
	if s := b.hv.State("a1"); s != "sleeping" {
		t.Fatalf("a1 %s over the quota", s)
	}
	v, _ = b.store.Get("a1")
	if want := due.Add(10 * time.Minute); !v.NextJob.Equal(want) {
		t.Errorf("next job %s, want %s", v.NextJob, want)
	}
	b.busy("b1", -1)
	b.wakeJobs(v.NextJob.Add(-wakeLead))
	if a, b1 := b.hv.State("a1"), b.hv.State("b1"); a != "running" || b1 != "sleeping" {
		t.Errorf("a1 %s, b1 %s", a, b1)
	}
}

// A VM that could not wake up for a job tries again a little later, rather
// than waiting for a next run its schedule may not have (a systemd timer
// only says when it runs next).
func TestJobWakeRetries(t *testing.T) {
	c := newCLI(t, "alice")
	b := c.box
	b.limits = Limits{UserMem: 4096}
	c.must("alice", "new a1 --mem 2G")
	c.must("alice", "new b1 --mem 2G")
	c.host.schedule["a1"] = cronAt(time.Now().Add(time.Hour))
	c.must("alice", "sleep a1")
	c.must("alice", "new c1 --mem 2G")
	b.busy("b1", 1)
	b.busy("c1", 1)
	v, _ := b.store.Get("a1")
	now := v.NextJob.Add(-wakeLead)
	b.wakeJobs(now)
	v, _ = b.store.Get("a1")
	if want := now.Add(jobRetry); !v.NextJob.Equal(want) {
		t.Fatalf("next try %s, want %s", v.NextJob, want)
	}
	b.busy("b1", -1)
	b.wakeJobs(v.NextJob.Add(-wakeLead))
	if s := b.hv.State("a1"); s != "running" {
		t.Errorf("a1 %s on the second try", s)
	}
}

// A VM whose boxe-agent is slow to say what is scheduled does not hold up
// the others: boxed asks it without the lock on the VMs.
func TestSlowAgentDoesNotHoldTheLock(t *testing.T) {
	c := newCLI(t, "alice")
	b := c.box
	b.sleepAfter = time.Minute
	c.must("alice", "new test")
	b.sleepIdle(time.Now()) // the first reading
	c.host.stall = make(chan struct{})
	done := make(chan struct{})
	go func() {
		b.sleepIdle(time.Now().Add(time.Hour))
		close(done)
	}()
	for !c.host.ranAgent("test schedule") {
		time.Sleep(10 * time.Millisecond)
	}
	if !b.mu.TryLock() {
		t.Error("the lock is held while boxe-agent answers")
	} else {
		b.mu.Unlock()
	}
	close(c.host.stall)
	<-done
	if s := b.hv.State("test"); s != "sleeping" {
		t.Errorf("test %s", s)
	}
}

// ranAgent says whether boxe-agent got cmd, as "<vm> <command>".
func (f *fakeHost) ranAgent(cmd string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.agent, cmd)
}

// hostFile is a file of the host's that a hypervisor taken over points a
// link at, from the directory where it saves its VM: what boxed writes
// there as root must not reach it.
func hostFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "host-file")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func unchanged(t *testing.T, p, want string) {
	t.Helper()
	if b, err := os.ReadFile(p); err != nil || string(b) != want {
		t.Errorf("boxed wrote to the host file through the hypervisor's link: %q, %v", b, err)
	}
}

// The hypervisor writes the sleep directory: boxed, as root, does not
// follow a link it left there when it marks the snapshot complete.
func TestSleepDoesNotFollowTheHypervisorsLinks(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	target := hostFile(t, "root:x:0:0")
	f.onSave = func(dir string) { os.Symlink(target, filepath.Join(dir, sleepDone)) }
	h.Sleep(v)
	unchanged(t, target, "root:x:0:0")
}

// Nor when it points the snapshot at the VM's devices on waking.
func TestWakeDoesNotFollowTheHypervisorsLinks(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	config := `{"disks":[{"path":"a"},{"path":"b"}],"net":[{"tap":"t"}]}`
	target := hostFile(t, config)
	f.onSave = func(dir string) {
		p := filepath.Join(dir, "config.json")
		os.Remove(p)
		os.Symlink(target, p)
	}
	if err := h.Sleep(v); err != nil {
		t.Fatal(err)
	}
	if err := h.Wake(v); err == nil {
		t.Error("woke up from a snapshot whose configuration is a link")
	}
	unchanged(t, target, config)
}

// A snapshot not as Cloud Hypervisor writes it is refused, without
// bringing boxed down: it holds the lock of every VM meanwhile.
func TestWakeRefusesAStrangeSnapshot(t *testing.T) {
	for _, config := range []string{`{"disks":[1,2],"net":[3]}`, `{"disks":[{},{}],"net":[{}],"vsock":7}`, `[]`} {
		h, f := newFakeHypervisor(t)
		v := runningVM(t, h, "test")
		f.onSave = func(dir string) { os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0o600) }
		if err := h.Sleep(v); err != nil {
			t.Fatal(err)
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s: panic: %v", config, r)
				}
			}()
			if err := h.Wake(v); err == nil && config != `{"disks":[{},{}],"net":[{}],"vsock":7}` {
				t.Errorf("%s: woke up", config)
			}
		}()
	}
}

func (f *fakeHost) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.cmds {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeHost) isPaused(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paused[unit(name)]
}

func chCmd(name, cmd string) string { return "ch-remote --api-socket " + sock(name) + " " + cmd }

// A snapshot that takes longer than boxed waits goes on in the hypervisor:
// its client is killed, the VM is saved all the same. The VM runs on, and
// what was saved is not a snapshot to wake up from later.
func TestSleepTimeoutLeavesTheVMRunning(t *testing.T) {
	for _, cmd := range []string{"pause", "snapshot"} {
		t.Run(cmd, func(t *testing.T) {
			h, f := newFakeHypervisor(t)
			v := runningVM(t, h, "test")
			f.timeout[chCmd("test", cmd)] = 1
			if err := h.Sleep(v); err == nil {
				t.Fatal("no error")
			}
			if f.isPaused("test") {
				t.Error("the VM was left paused")
			}
			if entries, _ := os.ReadDir(h.sleepDir("test")); len(entries) != 0 || h.Sleeping("test") {
				t.Errorf("a snapshot was left behind for a VM that runs on: %v", entries)
			}
		})
	}
}

// A VM a failed attempt left paused goes to sleep from where it is: asking
// the hypervisor to pause it again only fails.
func TestSleepOfAPausedVM(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	f.paused[unit("test")] = true
	if err := h.Sleep(v); err != nil {
		t.Fatal(err)
	}
	if f.ran(chCmd("test", "pause")) {
		t.Error("paused a VM that was paused already")
	}
	if s := h.State("test"); s != "sleeping" {
		t.Errorf("state %q, want sleeping", s)
	}
}

// The host's disk stalls while an idle VM goes to sleep: the snapshot times
// out and the hypervisor, still busy writing it, does not take the resume.
// Once it answers again the VM runs on, instead of staying paused while
// boxed asks it to pause again every minute (boxe1, 2026-11-28).
func TestVMLeftPausedByAFailedSleepRunsAgain(t *testing.T) {
	c := newCLI(t, "alice")
	b, f := c.box, c.host
	b.sleepAfter = 30 * time.Minute
	c.must("alice", "new stalled")
	f.timeout[chCmd("stalled", "snapshot")] = 1
	f.fail[chCmd("stalled", "resume")] = true
	now := time.Now()
	tick := 0
	for ; tick < 35 && !f.isPaused("stalled"); tick++ {
		b.sleepIdle(now.Add(time.Duration(tick) * time.Minute))
	}
	if !f.isPaused("stalled") {
		t.Fatal("the VM never went to sleep")
	}
	var list []vmJSON
	c.json("alice", "ls --json", &list)
	if list[0].State != "paused" {
		t.Errorf("ls shows a VM that does not run as %q, want paused", list[0].State)
	}
	if p := strings.Join(b.problems(), "; "); !strings.Contains(p, "1 VM paused") {
		t.Errorf("health does not tell: %q", p)
	}
	f.mu.Lock()
	delete(f.fail, chCmd("stalled", "resume")) // the disk answers again
	f.mu.Unlock()
	b.sleepIdle(now.Add(time.Duration(tick) * time.Minute))
	if f.isPaused("stalled") {
		t.Fatal("the VM is still paused")
	}
	c.json("alice", "ls --json", &list)
	if list[0].State != "running" {
		t.Errorf("state %q, want running", list[0].State)
	}
	if n := f.count(chCmd("stalled", "pause")); n != 1 {
		t.Errorf("asked the hypervisor to pause %d times, want 1", n)
	}
}

// A VM that cannot be put to sleep is tried again later and later, a few
// times: not every minute for days. Someone using it starts it over.
func TestFailingSleepBacksOff(t *testing.T) {
	c := newCLI(t, "alice")
	b, f := c.box, c.host
	b.sleepAfter = 30 * time.Minute
	c.must("alice", "new stubborn")
	f.fail[chCmd("stubborn", "snapshot")] = true
	now := time.Now()
	at := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	for i := range 2 * 24 * 60 {
		b.sleepIdle(at(i))
	}
	if n := f.count(chCmd("stubborn", "snapshot")); n != maxSleepFails {
		t.Errorf("%d attempts in two days, want %d", n, maxSleepFails)
	}
	if f.isPaused("stubborn") || b.hv.State("stubborn") != "running" {
		t.Error("the VM does not run")
	}
	// Used again, and the snapshot works: it sleeps when idle, as usual.
	f.mu.Lock()
	delete(f.fail, chCmd("stubborn", "snapshot"))
	f.mu.Unlock()
	b.busy("stubborn", 1)
	b.busy("stubborn", -1)
	for i := range 40 {
		b.sleepIdle(time.Now().Add(time.Duration(i) * time.Minute))
	}
	if s := b.hv.State("stubborn"); s != "sleeping" {
		t.Errorf("state %q, want sleeping", s)
	}
}

// A hypervisor that stops answering shows: in ls and in the host's health.
func TestUnresponsiveVMShows(t *testing.T) {
	c := newCLI(t, "alice")
	b, f := c.box, c.host
	c.must("alice", "new hung")
	f.fail[chCmd("hung", "info")] = true
	now := time.Now()
	var list []vmJSON
	b.sleepIdle(now)
	if c.json("alice", "ls --json", &list); list[0].State != "running" {
		t.Errorf("state %q after one answer missed, want running", list[0].State)
	}
	for i := 1; i < 5; i++ {
		b.sleepIdle(now.Add(time.Duration(i) * time.Minute))
	}
	if c.json("alice", "ls --json", &list); list[0].State != "unresponsive" {
		t.Errorf("state %q, want unresponsive", list[0].State)
	}
	if p := strings.Join(b.problems(), "; "); !strings.Contains(p, "1 VM unresponsive") {
		t.Errorf("health does not tell: %q", p)
	}
	delete(f.fail, chCmd("hung", "info"))
	b.sleepIdle(now.Add(5 * time.Minute))
	if c.json("alice", "ls --json", &list); list[0].State != "running" {
		t.Errorf("state %q once it answers again, want running", list[0].State)
	}
}

// A VM whose kernel crashed keeps its hypervisor answering, and may use a
// whole CPU forever: it shows as unresponsive too, and is not put to sleep,
// which would save the crash.
func TestCrashedGuestShows(t *testing.T) {
	c := newCLI(t, "alice")
	b, f := c.box, c.host
	b.sleepAfter = 30 * time.Minute
	c.must("alice", "new crashed")
	v, _ := b.store.Get("crashed")
	hang := func(agent, ssh bool) {
		f.mu.Lock()
		f.hung["crashed"], f.hung[v.IP()+":22"] = agent, ssh
		f.mu.Unlock()
	}
	now := time.Now()
	check := func(times int) string {
		for range times {
			now = now.Add(time.Minute)
			b.sleepIdle(now)
		}
		var list []vmJSON
		c.json("alice", "ls --json", &list)
		return list[0].State
	}
	// One of the two is enough: an older image has no agent, and a user may
	// have stopped sshd.
	hang(true, false)
	if s := check(5); s != "running" {
		t.Errorf("state %q with sshd answering, want running", s)
	}
	hang(false, true)
	if s := check(5); s != "running" {
		t.Errorf("state %q with boxe-agent answering, want running", s)
	}
	hang(true, true)
	if s := check(noAnswerChecks - 1); s != "running" {
		t.Errorf("state %q after %d checks missed, want running", s, noAnswerChecks-1)
	}
	if s := check(1); s != "unresponsive" {
		t.Errorf("state %q, want unresponsive", s)
	}
	if s := check(60); s != "unresponsive" {
		t.Errorf("state %q after an hour, want unresponsive", s)
	}
	// Cloud Hypervisor v55 keeps something open for every vsock connection
	// a hung VM never answers: few of them.
	tries := 0
	f.mu.Lock()
	for _, a := range f.agent {
		if a == "crashed silent" {
			tries++
		}
	}
	f.mu.Unlock()
	if tries > 12 { // 5 with sshd answering, 3 before it shows, 2 an hour
		t.Errorf("%d connections to the agent of a hung VM", tries)
	}
	// Only boxe-agent comes back: asked now and then, it is noticed.
	hang(false, true)
	if s := check(agentRetry); s != "running" {
		t.Errorf("state %q with boxe-agent back, want running", s)
	}
	hang(true, true)
	check(noAnswerChecks)
	if p := strings.Join(b.problems(), "; "); !strings.Contains(p, "1 VM unresponsive") {
		t.Errorf("health does not tell: %q", p)
	}
	hang(false, false)
	if s := check(1); s != "running" {
		t.Errorf("state %q once it answers again, want running", s)
	}
	// A restart starts counting afresh (by the real clock, which is behind).
	b.sleepAfter = 0
	hang(true, true)
	check(noAnswerChecks)
	hang(false, false)
	c.must("alice", "restart crashed")
	hang(true, true)
	if s := check(1); s != "running" {
		t.Errorf("state %q right after a restart, want running", s)
	}
}

// A boxed that stopped after the snapshot was whole and before the
// hypervisor ended leaves a VM that is saved and paused: the next boxed
// ends its hypervisor, and it sleeps.
func TestSleepLeftHalfwayIsFinished(t *testing.T) {
	c := newCLI(t, "alice")
	b, f := c.box, c.host
	c.must("alice", "new halfway")
	h := b.hv
	if _, err := h.chRemote("halfway", "pause"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.chRemote("halfway", "snapshot", "file://"+h.sleepDir("halfway")); err != nil {
		t.Fatal(err)
	}
	if err := markSaved(h.sleepDir("halfway")); err != nil {
		t.Fatal(err)
	}
	b.sleepIdle(time.Now())
	if s := h.State("halfway"); s != "sleeping" {
		t.Errorf("state %q, want sleeping", s)
	}
	if f.ran(chCmd("halfway", "resume")) {
		t.Error("a saved VM ran on: its snapshot is no longer its memory")
	}
}

// What cannot be deleted from the sleep directory does not keep a paused
// VM from running on.
func TestUnpauseDespiteLeftovers(t *testing.T) {
	h, f := newFakeHypervisor(t)
	runningVM(t, h, "test")
	if _, err := h.chRemote("test", "pause"); err != nil {
		t.Fatal(err)
	}
	stuck := filepath.Join(h.sleepDir("test"), "stuck")
	if err := os.MkdirAll(filepath.Join(stuck, "file"), 0o700); err != nil {
		t.Fatal(err)
	}
	os.Chmod(stuck, 0o500)
	t.Cleanup(func() { os.Chmod(stuck, 0o700) })
	if err := h.forgetSleep("test"); err == nil {
		t.Skip("everything can be deleted here (root?)")
	}
	h.Unpause("test")
	if f.isPaused("test") {
		t.Error("the VM is still paused")
	}
}

// A connection through boxed -front, or a wake, is use too: sleeping gets
// its tries back.
func TestUseThroughTheFrontEndsTheBackoff(t *testing.T) {
	c := newCLI(t, "alice")
	b := c.box
	c.must("alice", "new stubborn")
	now := time.Now()
	v, _ := b.store.Get("stubborn")
	for range maxSleepFails {
		b.sleepFailed(v, now, fmt.Errorf("disk full"))
	}
	b.busy("stubborn", 0)
	b.actMu.Lock()
	may := b.act["stubborn"].mayRetrySleep(time.Now())
	b.actMu.Unlock()
	if !may {
		t.Error("still backing off after it was used")
	}
}

// A VM kept awake is a server: after the host rebooted with it asleep,
// boxed wakes it up as it starts. The others sleep on.
func TestBoxedWakesTheVMsKeptAwake(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new server")
	c.must("alice", "new other")
	c.must("alice", "keep-awake server on")
	c.must("alice", "sleep server")
	c.must("alice", "sleep other")
	c.box.wakeKeptAwake()
	if s := c.box.hv.State("server"); s != "running" {
		t.Errorf("the VM kept awake is %s", s)
	}
	if s := c.box.hv.State("other"); s != "sleeping" {
		t.Errorf("the other VM is %s", s)
	}
}

// hang makes name, with its hypervisor at work, take connections and never
// answer, as a VM whose kernel crashed.
func (c *cli) hang(name string) VM {
	v, err := c.box.store.Get(name)
	if err != nil {
		panic(err)
	}
	c.host.mu.Lock()
	c.host.hung[name], c.host.hung[v.IP()+":22"] = true, true
	c.host.mu.Unlock()
	return v
}

// A VM that hangs is never saved, from the first answer it misses: it would
// wake up hung. Not when idle, nor to make room, nor by hand.
func TestHungVMIsNotPutToSleep(t *testing.T) {
	saved := func(c *cli) bool { return c.host.ran(chCmd("hung", "pause")) || c.box.hv.Sleeping("hung") }
	t.Run("idle", func(t *testing.T) {
		c := newCLI(t, "alice")
		c.box.sleepAfter = 30 * time.Minute
		c.must("alice", "new hung")
		now := time.Now()
		for i := range 40 {
			if i == 29 {
				c.hang("hung")
			}
			c.box.sleepIdle(now.Add(time.Duration(i) * time.Minute))
		}
		if saved(c) {
			t.Error("saved a hung VM")
		}
	})
	for name, limits := range map[string]Limits{"quota": {UserMem: 2048}, "host": {HostMem: 2048}} {
		for _, checks := range []int{0, 1, noAnswerChecks} {
			t.Run(fmt.Sprintf("%s after %d checks", name, checks), func(t *testing.T) {
				c := newCLI(t, "alice")
				c.must("alice", "new hung --mem 2G")
				c.must("alice", "new other --mem 2G")
				c.must("alice", "sleep other")
				c.hang("hung")
				for i := range checks {
					c.box.sleepIdle(time.Now().Add(time.Duration(i) * time.Minute))
				}
				c.box.actMu.Lock()
				c.box.activityOf("hung", time.Now()).last = time.Now().Add(-time.Hour)
				c.box.actMu.Unlock()
				c.box.limits = limits
				if _, _, ok := c.run("alice", "wake other"); ok || saved(c) {
					t.Errorf("woke other %v, saved the hung VM %v", ok, saved(c))
				}
			})
		}
	}
	t.Run("by hand", func(t *testing.T) {
		c := newCLI(t, "alice")
		c.must("alice", "new hung")
		c.hang("hung")
		out, errOut, ok := c.run("alice", "sleep hung")
		if ok || saved(c) || !strings.Contains(out+errOut, "restart hung") {
			t.Errorf("sleep %v, saved %v, %q: want a refusal that says to restart it", ok, saved(c), out+errOut)
		}
	})
}

// While a VM takes long to wake up (a lot of memory, a slow disk), the
// others are reached as usual, on the web and over SSH.
func TestSlowWakeHoldsUpOnlyItself(t *testing.T) {
	c := newCLI(t, "alice")
	b, f := c.box, c.host
	c.must("alice", "new slow")
	c.must("alice", "new other")
	c.must("alice", "sleep slow")
	slow, _ := b.store.Get("slow")
	other, _ := b.store.Get("other")
	restoring, finish := make(chan struct{}), make(chan struct{})
	b.hv.Exec = func(d time.Duration, name string, args ...string) ([]byte, error) {
		if name == "systemd-run" {
			close(restoring)
			<-finish
		}
		return f.exec(d, name, args...)
	}
	woken := make(chan error, 2)
	go func() { woken <- b.wakeVM(slow) }()
	<-restoring
	go func() { woken <- b.wakeVM(slow) }() // waits for the first
	reached := make(chan error, 3)
	go func() { reached <- b.wakeVM(other) }()
	go func() {
		_, conn, _, err := b.jump("alice", "other.boxe", 22)
		if err == nil {
			conn.Close()
		}
		reached <- err
	}()
	go func() { _, _, err := b.reach("alice", "other"); reached <- err }()
	for range 3 {
		select {
		case err := <-reached:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("another VM waits for the slow one")
		}
	}
	select {
	case <-woken:
		t.Error("the slow VM was reached before it was awake")
	default:
	}
	close(finish)
	for range 2 {
		if err := <-woken; err != nil {
			t.Error(err)
		}
	}
}

// A VM reached while another one is looking for room is in use: it stays
// awake, although it was unused when the other one started looking.
func TestRoomIsNotMadeWithAVMJustReached(t *testing.T) {
	c := newCLI(t, "alice")
	b, f := c.box, c.host
	c.must("alice", "new used --mem 2G")
	c.must("alice", "new other --mem 2G")
	c.must("alice", "sleep other")
	used, _ := b.store.Get("used")
	b.limits = Limits{UserMem: 2048}
	dial := b.hv.Dial
	reached := false
	b.hv.Dial = func(network, addr string, d time.Duration) (net.Conn, error) {
		if network == "unix" && !reached { // what is scheduled in used: it was picked
			reached = true
			b.busy("used", 1) // as the web does
			if err := b.wakeVM(used); err != nil {
				t.Error(err)
			}
		}
		return dial(network, addr, d)
	}
	if _, _, ok := c.run("alice", "wake other"); ok || !reached {
		t.Errorf("woke other %v, reached used %v", ok, reached)
	}
	if f.ran(chCmd("used", "pause")) {
		t.Error("put to sleep a VM someone just reached")
	}
}

// A VM someone is still connecting to is in use already, although the
// connection is not open yet.
func TestRoomIsNotMadeWithAVMBeingReached(t *testing.T) {
	c := newCLI(t, "alice")
	b, f := c.box, c.host
	c.must("alice", "new used --mem 2G")
	c.must("alice", "new other --mem 2G")
	c.must("alice", "sleep other")
	used, _ := b.store.Get("used")
	b.limits = Limits{UserMem: 2048}
	dial := b.hv.Dial
	dialing, goOn := make(chan struct{}), make(chan struct{})
	b.hv.Dial = func(network, addr string, d time.Duration) (net.Conn, error) {
		if addr == used.IP()+":3000" {
			close(dialing)
			<-goOn
		}
		return dial(network, addr, d)
	}
	jumped := make(chan error, 1)
	go func() {
		_, conn, _, err := b.jump("alice", "used.boxe", 3000)
		if err == nil {
			conn.Close()
		}
		jumped <- err
	}()
	<-dialing
	if _, _, ok := c.run("alice", "wake other"); ok || f.ran(chCmd("used", "pause")) {
		t.Errorf("woke other %v, saved used %v", ok, f.ran(chCmd("used", "pause")))
	}
	close(goOn)
	if err := <-jumped; err != nil {
		t.Error(err)
	}
	// Unused again: it makes room.
	b.busy("used", -1)
	c.must("alice", "wake other")
}

// Connections that outlive a sleep stay counted: closing them later does not
// make the VM look used forever, or unused while someone else is there.
func TestConnectionsOutliveASleep(t *testing.T) {
	c := newCLI(t, "alice")
	b := c.box
	c.must("alice", "new test")
	b.busy("test", 1)
	c.must("alice", "sleep test")
	b.sleepIdle(time.Now())
	c.must("alice", "wake test")
	b.busy("test", -1)
	b.actMu.Lock()
	defer b.actMu.Unlock()
	if a := b.act["test"]; !a.unused() {
		t.Errorf("%d connections, want none", a.conns)
	}
}

// Only a VM that runs is a reason to delete its snapshot: a hypervisor in
// any other state has nothing else to go on with.
func TestWakeKeepsTheSnapshotOfAnUnknownState(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	if err := h.Sleep(v); err != nil {
		t.Fatal(err)
	}
	f.running[unit("test")] = true
	h.Exec = func(d time.Duration, name string, args ...string) ([]byte, error) {
		if name == "ch-remote" && args[2] == "info" {
			return []byte(`{"state":"Created"}`), nil
		}
		return f.exec(d, name, args...)
	}
	if err := h.Wake(v); err == nil {
		t.Error("no error")
	}
	if !h.Sleeping("test") {
		t.Error("deleted the only copy of the VM's memory")
	}
}

// A snapshot shorter than the VM's memory (a copy cut short) is not
// restored: the hypervisor would take what is missing as zeroes.
func TestTruncatedSnapshotIsNotRestored(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	if err := h.Sleep(v); err != nil {
		t.Fatal(err)
	}
	mem := filepath.Join(h.sleepDir("test"), "memory-ranges")
	if err := os.Truncate(mem, 1<<30-4096); err != nil {
		t.Fatal(err)
	}
	f.cmds = nil
	if err := h.Wake(v); err == nil {
		t.Error("restored a truncated snapshot")
	}
	if f.ran("systemd-run") || !h.Sleeping("test") || !exists(mem) {
		t.Error("the snapshot was used or deleted")
	}
	// Nor through a link to something else of the right size.
	os.Rename(mem, mem+".real")
	os.Truncate(mem+".real", 1<<30)
	os.Symlink(mem+".real", mem)
	if err := h.Wake(v); err == nil {
		t.Error("followed a link in the sleep directory")
	}
}

// A hypervisor that dies right after the VM was saved does not boot it: the
// disk would move on, and the next wake would restore older memory over it.
// If it did all the same, the running VM is the one that counts.
func TestSavedVMIsNotBooted(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	if want := "-p ExecCondition=/usr/bin/test ! -e " + filepath.Join(h.sleepDir("test"), sleepDone); !strings.Contains(strings.Join(f.cmds, "\n"), want) {
		t.Errorf("the unit lacks %q", want)
	}
	if err := h.Sleep(v); err != nil {
		t.Fatal(err)
	}
	f.running[unit("test")] = true
	delete(f.paused, unit("test"))
	f.cmds = nil
	if err := h.Wake(v); err != nil {
		t.Fatal(err)
	}
	if f.ran("systemctl stop") || f.ran("systemd-run") {
		t.Error("replaced a running VM with its older memory")
	}
	if h.Sleeping("test") {
		t.Error("the stale snapshot is still there")
	}
}

// Whether a VM is unresponsive is about its current run: a check that
// started before a restart says nothing of the VM after it.
func TestCheckDoesNotOutliveARestart(t *testing.T) {
	c := newCLI(t, "alice")
	b := c.box
	c.must("alice", "new test")
	c.hang("test")
	now := time.Now()
	for i := range noAnswerChecks - 1 {
		b.sleepIdle(now.Add(time.Duration(i) * time.Minute))
	}
	dial := b.hv.Dial
	b.hv.Dial = func(network, addr string, d time.Duration) (net.Conn, error) {
		if network == "tcp" {
			b.booted("test")
		}
		return dial(network, addr, d)
	}
	b.sleepIdle(now.Add(5 * time.Minute))
	b.actMu.Lock()
	defer b.actMu.Unlock()
	if a := b.act["test"]; a.health != "" || a.noAnswer != 0 {
		t.Errorf("health %q, %d missed after a restart", a.health, a.noAnswer)
	}
}

// A VM that takes the name of a deleted one starts afresh.
func TestNewVMDoesNotInheritHealth(t *testing.T) {
	c := newCLI(t, "alice")
	b := c.box
	c.must("alice", "new test")
	v := c.hang("test")
	for i := range noAnswerChecks {
		b.sleepIdle(time.Now().Add(time.Duration(i) * time.Minute))
	}
	c.must("alice", "rm test")
	c.host.mu.Lock()
	delete(c.host.hung, "test")
	delete(c.host.hung, v.IP()+":22")
	c.host.mu.Unlock()
	c.must("alice", "new test")
	if s := b.vmState("test"); s != "running" {
		t.Errorf("a new VM is %q", s)
	}
}

// Waking waits as long as the VM's RAM takes, and no single question to the
// hypervisor outlasts that.
func TestWakeWaitsForTheRAM(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	if err := h.Sleep(v); err != nil {
		t.Fatal(err)
	}
	defer func(d time.Duration) { wakeMin = d }(wakeMin)
	wakeMin = 0
	v.Mem = "256M" // 1.28 s
	start := time.Now()
	h.Exec = func(d time.Duration, name string, args ...string) ([]byte, error) {
		if name == "ch-remote" && args[2] == "info" {
			if d > wakeTimeout(v) {
				t.Errorf("info may take %s, the whole wake %s", d, wakeTimeout(v))
			}
			if time.Since(start) < 300*time.Millisecond {
				return nil, errors.New("busy")
			}
		}
		return f.exec(d, name, args...)
	}
	if err := h.Wake(v); err != nil {
		t.Error(err)
	}
}

// Two questions to the front at the same time: the older answer, if it
// comes last, does not undo the newer one.
func TestOldFrontAnswerDoesNotCount(t *testing.T) {
	c := newCLI(t, "alice")
	b := c.box
	c.must("alice", "new test")
	dir, err := os.MkdirTemp("", "bx") // Unix socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	asked, answer := make(chan struct{}), make(chan struct{})
	var n atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			close(asked)
			<-answer
			io.WriteString(rw, `{}`) // from before someone connected
			return
		}
		io.WriteString(rw, `{"test":1}`)
	})}
	go srv.Serve(ln)
	defer srv.Close()
	b.front = &frontClient{sock: ln.Addr().String()}
	var wg sync.WaitGroup
	wg.Go(func() { b.syncFront(time.Now()) })
	<-asked
	wg.Go(func() { b.syncFront(time.Now()) })
	time.Sleep(200 * time.Millisecond)
	close(answer)
	wg.Wait()
	b.actMu.Lock()
	defer b.actMu.Unlock()
	if b.act["test"].unused() {
		t.Error("the open connection is not counted")
	}
}

// A VM used and left while another one looks for room in the host's RAM was
// just used: it stays awake.
func TestHostRoomSparesAVMJustUsed(t *testing.T) {
	c := newCLI(t, "alice")
	b, f := c.box, c.host
	c.must("alice", "new used --mem 2G")
	c.must("alice", "new other --mem 2G")
	c.must("alice", "sleep other")
	b.limits = Limits{HostMem: 2048}
	b.actMu.Lock()
	b.activityOf("used", time.Now()).last = time.Now().Add(-time.Hour)
	b.actMu.Unlock()
	dial := b.hv.Dial
	b.hv.Dial = func(network, addr string, d time.Duration) (net.Conn, error) {
		if network == "unix" { // what is scheduled in used: it was picked
			b.busy("used", 1)
			b.busy("used", -1)
		}
		return dial(network, addr, d)
	}
	if _, _, ok := c.run("alice", "wake other"); ok || f.ran(chCmd("used", "pause")) {
		t.Errorf("woke other %v, saved used %v", ok, f.ran(chCmd("used", "pause")))
	}
}

// Who connects to the source of a fork while it is paused waits for it to
// run again.
func TestForkSourceIsReachedOnceItRuns(t *testing.T) {
	c := newCLI(t, "alice")
	b, f := c.box, c.host
	c.must("alice", "new src")
	dial := b.hv.Dial
	b.hv.Dial = func(network, addr string, d time.Duration) (net.Conn, error) {
		if strings.HasSuffix(addr, ":3000") && f.isPaused("src") {
			return nil, errors.New("i/o timeout")
		}
		return dial(network, addr, d)
	}
	jumped := make(chan error, 1)
	b.hv.Exec = func(d time.Duration, name string, args ...string) ([]byte, error) {
		if name == "ch-remote" && args[2] == "snapshot" {
			go func() {
				_, conn, _, err := b.jump("alice", "src.boxe", 3000)
				if err == nil {
					conn.Close()
				}
				jumped <- err
			}()
			time.Sleep(200 * time.Millisecond)
		}
		return f.exec(d, name, args...)
	}
	c.must("alice", "fork src copy")
	if err := <-jumped; err != nil {
		t.Error(err)
	}
}
