package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A VM that nobody uses goes to sleep: Cloud Hypervisor saves its memory to
// SleepDir and exits, so it takes no RAM or CPU. It wakes up where it was
// when someone needs it: `ssh <vm>.boxe`, a web request, `ssh boxe wake`.
// Waking reads the memory the VM was using back from disk: a fraction of a
// second, or about a second per GB.

func (h *Hypervisor) sleepDir(name string) string { return filepath.Join(h.SleepDir, name) }

// sleepDone marks a complete snapshot: a half-written one is never restored.
const sleepDone = "complete"

func (h *Hypervisor) Sleeping(name string) bool {
	return h.SleepDir != "" && exists(filepath.Join(h.sleepDir(name), sleepDone))
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func (h *Hypervisor) chRemote(name string, args ...string) ([]byte, error) {
	return h.exec(time.Minute, "ch-remote", append([]string{"--api-socket", sock(name)}, args...)...)
}

// vmmState is what name's hypervisor says its VM is: "Running", "Paused".
// An error if it does not answer: it does one thing at a time, so it is
// busy (saving the VM, on a disk that stalls) or stuck.
func (h *Hypervisor) vmmState(name string) (string, error) {
	return h.vmmStateWithin(name, 10*time.Second)
}

func (h *Hypervisor) vmmStateWithin(name string, timeout time.Duration) (string, error) {
	out, err := h.exec(timeout, "ch-remote", "--api-socket", sock(name), "info")
	if err != nil {
		return "", err
	}
	var info struct{ State string }
	if err := json.Unmarshal(out, &info); err != nil || info.State == "" {
		return "", fmt.Errorf("%s: unexpected answer from its hypervisor: %.100q", name, out)
	}
	return info.State, nil
}

// Sleep saves v's memory and ends its hypervisor. On failure v keeps
// running, or the error wraps errLeftPaused.
func (h *Hypervisor) Sleep(v VM) error {
	if h.SleepDir == "" {
		return errors.New("sleeping is off on this host")
	}
	if !h.Running(v.Name) {
		return fmt.Errorf("%s is not running", v.Name)
	}
	// Where it is now, not where the last command should have left it: a
	// command that timed out may have run all the same.
	state, err := h.vmmState(v.Name)
	if err != nil {
		return err
	}
	if state != "Paused" {
		// A VM that hangs would wake up hung. sshd first: boxe-agent's
		// connection may still be closing in the memory that is saved.
		if !h.guestAnswers(v, false) && h.agent(v.Name, "ping", 5*time.Second) != nil {
			return errGuestSilent
		}
		// Not needed to wake up (memory and disk are saved together), but a
		// copy of a sleeping VM's disk then has everything written so far.
		h.flush(v)
	}
	if err := h.forgetSleep(v.Name); err != nil {
		return err
	}
	if state != "Paused" {
		if _, err := h.chRemote(v.Name, "pause"); err != nil {
			return h.unpauseAfter(v.Name, err)
		}
	}
	if _, err := h.chRemote(v.Name, "snapshot", "file://"+h.sleepDir(v.Name)); err != nil {
		return h.unpauseAfter(v.Name, err)
	}
	if err := markSaved(h.sleepDir(v.Name)); err != nil {
		return h.unpauseAfter(v.Name, err)
	}
	h.endVMM(v.Name)
	return nil
}

// endVMM ends the hypervisor of a VM that is saved. If it does not end,
// the VM shows as running and checkVMM tries again.
func (h *Hypervisor) endVMM(name string) {
	// The hypervisor exits by itself, which the unit takes as a clean end.
	if _, err := h.chRemote(name, "shutdown-vmm"); err != nil {
		h.run("systemctl", "stop", unit(name))
	}
	for i := 0; h.Running(name); i++ {
		if i == 100 {
			h.run("systemctl", "stop", unit(name))
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.run("systemctl", "reset-failed", unit(name))
}

// errLeftPaused: the VM could not be saved, and does not run either. Its
// hypervisor is still at it or stuck; Unpause tries again.
var errLeftPaused = errors.New("left paused")

// unpauseAfter lets name run on after cause kept it from being saved, and
// returns cause.
func (h *Hypervisor) unpauseAfter(name string, cause error) error {
	if err := h.Unpause(name); err != nil {
		return fmt.Errorf("%w (%w: %v)", cause, errLeftPaused, err)
	}
	return cause
}

// Unpause lets name run on if a sleep or a fork that failed left it paused.
// Killing ch-remote does not stop what it asked for: a hypervisor that
// answers has finished it, so what is in the sleep directory is whole or
// abandoned, and nothing writes there anymore. Without a marker it is not
// a snapshot: the VM runs on from its own memory, and that is deleted.
// Not for a VM that sleeps, restored and not resumed yet: that is Wake's.
func (h *Hypervisor) Unpause(name string) error {
	state, err := h.vmmState(name)
	if err != nil {
		return err
	}
	if h.Sleeping(name) {
		return nil
	}
	// As much as can be deleted: what stays is no snapshot, and must not
	// keep the VM from running on.
	h.forgetSleep(name)
	if state != "Paused" {
		return nil
	}
	if _, err := h.chRemote(name, "resume"); err != nil {
		return err
	}
	if state, err = h.vmmState(name); err == nil && state == "Paused" {
		err = fmt.Errorf("%s is still paused after a resume", name)
	}
	return err
}

// wakeMin is how long restoring any VM may take.
var wakeMin = 30 * time.Second

// wakeTimeout is how long restoring v may take: its saved memory is at most
// its RAM, read at 200 MB/s or more.
func wakeTimeout(v VM) time.Duration {
	mib, _ := memMiB(v.Mem)
	return wakeMin + time.Duration(mib)*5*time.Millisecond
}

// Wake restores a sleeping VM. It is restored paused, and its snapshot is
// deleted before it runs on: from then on the disk moves on from that
// memory, which must never come back. If the restore fails, the VM stays
// asleep; if resuming fails, it is off and boots afresh on restart.
func (h *Hypervisor) Wake(v VM) error {
	if !h.Sleeping(v.Name) {
		return nil
	}
	if h.Running(v.Name) {
		state, err := h.vmmState(v.Name)
		if err != nil {
			return fmt.Errorf("%s is saved, and has a hypervisor that does not answer: %v", v.Name, err)
		}
		switch state {
		case "Running":
			// It booted after it was saved: its disk has moved on from that
			// memory.
			log.Printf("%s runs, and had an older snapshot: deleted", v.Name)
			return h.forgetSleep(v.Name)
		case "Paused":
		default:
			return fmt.Errorf("%s is saved, and its hypervisor says it is %s", v.Name, state)
		}
		// Paused by a boxed that stopped halfway: it never ran, start over.
		h.run("systemctl", "stop", unit(v.Name))
	}
	if err := h.start(v, true); err != nil {
		h.run("systemctl", "stop", unit(v.Name))
		return err
	}
	for end := time.Now().Add(wakeTimeout(v)); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if state, err := h.vmmStateWithin(v.Name, min(10*time.Second, time.Until(end))); err == nil && state == "Paused" {
			err := h.forgetSleep(v.Name)
			if err == nil {
				_, err = h.chRemote(v.Name, "resume")
			}
			if err != nil {
				h.run("systemctl", "stop", unit(v.Name))
				h.run("systemctl", "reset-failed", unit(v.Name))
				return fmt.Errorf("%s did not resume after the restore: %v", v.Name, err)
			}
			return nil
		}
		if !h.Running(v.Name) {
			return fmt.Errorf("%s could not be restored (journalctl -u %s on the host)", v.Name, unit(v.Name))
		}
	}
	h.run("systemctl", "stop", unit(v.Name))
	return fmt.Errorf("%s: no answer after the restore", v.Name)
}

// forgetSleep deletes a VM's snapshot. Only what is in the directory: the
// directory itself is mounted into the VM's hypervisor.
func (h *Hypervisor) forgetSleep(name string) error {
	if h.SleepDir == "" {
		return nil
	}
	dir := h.sleepDir(name)
	// The marker first: what is left after a failure is not a snapshot.
	if err := os.Remove(filepath.Join(dir, sleepDone)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// A VM's sleep directory is its hypervisor's to write, and the hypervisor
// is what a VM could break out to: boxed, as root, follows no link left
// there and writes only into files it expects.

// markSaved marks the snapshot in dir complete: a file of its own, never
// one that is there already.
func markSaved(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, sleepDone), os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// retarget points the snapshot of v at its devices and kernel as they are now: the
// zvol may have another /dev/zdN after a host reboot. An error if the saved
// memory is not whole: the hypervisor would take what is missing as zeroes.
func (h *Hypervisor) retarget(v VM, disk string) error {
	// One open file, read and rewritten: the hypervisor writes it, so it
	// must still be readable by the hypervisor, and a regular file.
	f, err := os.OpenFile(filepath.Join(h.sleepDir(v.Name), "config.json"), os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("%s: the snapshot's configuration is not a file", v.Name)
	}
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return err
	}
	var c map[string]any
	if err := json.Unmarshal(b, &c); err != nil {
		return err
	}
	memory, _ := c["memory"].(map[string]any)
	size, _ := memory["size"].(float64)
	fi, err := os.Lstat(filepath.Join(h.sleepDir(v.Name), "memory-ranges"))
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || size <= 0 || fi.Size() < int64(size) {
		return fmt.Errorf("%s: the saved memory is not whole: %d bytes of %.0f", v.Name, fi.Size(), size)
	}
	disks, _ := c["disks"].([]any)
	nets, _ := c["net"].([]any)
	if len(disks) != 2 || len(nets) != 1 {
		return fmt.Errorf("%s: unexpected devices in the snapshot", v.Name)
	}
	disk0, ok0 := disks[0].(map[string]any)
	disk1, ok1 := disks[1].(map[string]any)
	net0, ok2 := nets[0].(map[string]any)
	if !ok0 || !ok1 || !ok2 {
		return fmt.Errorf("%s: unexpected devices in the snapshot", v.Name)
	}
	if p, ok := c["payload"].(map[string]any); ok {
		// Not used to wake it up, but read again when it reboots: only the
		// current kernel is there for its hypervisor (start).
		p["kernel"] = h.Kernel
	}
	disk0["path"] = disk
	disk1["path"] = h.config(v.Name)
	net0["tap"] = tap(v)
	net0["mac"] = v.MAC()
	if vs, ok := c["vsock"].(map[string]any); ok {
		vs["socket"] = vsockPath(v.Name)
	}
	if b, err = json.Marshal(c); err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err = f.WriteAt(b, 0)
	return err
}

// CPUUsage is the CPU time v's hypervisor has used, in ns; -1 if unknown.
func (h *Hypervisor) CPUUsage(name string) int64 {
	out, err := h.exec(5*time.Second, "systemctl", "show", "-p", "CPUUsageNSec", "--value", unit(name))
	n, perr := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || perr != nil {
		return -1
	}
	return n
}

// MemUsage is the RAM v's hypervisor takes on the host, in bytes: the
// guest memory touched so far plus the hypervisor's own; 0 if unknown.
func (h *Hypervisor) MemUsage(name string) int64 {
	out, _ := h.exec(5*time.Second, "systemctl", "show", "-p", "MemoryCurrent", "--value", unit(name))
	n, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return n
}

// DiskUsage is the space each VM's disk takes in the pool, in bytes, by
// VM name: what the VM wrote, plus the image it started from.
func (h *Hypervisor) DiskUsage() map[string]int64 {
	use := map[string]int64{}
	out, err := h.exec(10*time.Second, "zfs", "list", "-Hp", "-o", "name,referenced", "-r", h.Dataset)
	if err != nil {
		return use
	}
	for _, line := range strings.Split(string(out), "\n") {
		ds, n, ok := strings.Cut(line, "\t")
		if name, isVM := strings.CutPrefix(ds, h.Dataset+"/"); ok && isVM {
			use[name], _ = strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		}
	}
	return use
}

// cpuPercent is the CPU v used since the last check of sleepIdle, up to a
// minute ago: 100 is one core. 0 if unknown.
func (b *Box) cpuPercent(name string, now time.Time) float64 {
	cpu := b.hv.CPUUsage(name)
	b.actMu.Lock()
	var last int64
	var at time.Time
	if a := b.act[name]; a != nil {
		last, at = a.cpu, a.at
	}
	b.actMu.Unlock()
	if cpu < last || at.IsZero() || now.Sub(at) < time.Second {
		return 0
	}
	return float64(cpu-last) / float64(now.Sub(at)) * 100
}

// Traffic is what v has sent and received, in bytes.
func Traffic(v VM) int64 {
	var total int64
	for _, f := range []string{"rx_bytes", "tx_bytes"} {
		b, _ := os.ReadFile(filepath.Join("/sys/class/net", tap(v), "statistics", f))
		n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		total += n
	}
	return total
}

// What counts as work: a VM doing less than this, with nobody connected,
// is idle. An idle VM uses about 2% of a CPU and almost no network.
const (
	busyCPU     = 0.05      // share of one CPU
	busyTraffic = 16 * 1024 // bytes per minute
)

// activity is what boxed knows of a running VM's use.
type activity struct {
	conns   int       // open SSH jumps and web requests
	front   int       // connections boxed -front pipes to it (front.go)
	last    time.Time // last time it was in use
	cpu     int64     // CPU time and traffic at the last check
	traffic int64
	at      time.Time
	job     time.Time // woken up for the job due then, unused since
	// Attempts to put it to sleep that failed since it was last used, and
	// when the next one may be: later each time, up to maxSleepFails.
	sleepFails int
	sleepRetry time.Time
	health     string // "paused" or "unresponsive": it does not run (checkVMM)
	noAnswer   int    // checks in a row its hypervisor or the VM itself did not answer
	run        int    // one more each time the VM boots (booted)
}

// answers tells whether the VM answered when it was last checked. Called
// with b.actMu held.
func (a *activity) answers() bool { return a == nil || a.health == "" && a.noAnswer == 0 }

// unused tells whether nobody is connected to the VM. Called with b.actMu
// held.
func (a *activity) unused() bool { return a == nil || a.conns+a.front == 0 }

// change marks the VM named name as changing (it boots, goes to sleep,
// wakes up) until the function it returns is called: who wants to reach it
// waits for b.mu. All others are reached without it: what takes long for
// one VM does not hold them up. Called with b.mu held.
func (b *Box) change(name string) (done func()) {
	b.actMu.Lock()
	defer b.actMu.Unlock()
	if b.changing == nil {
		b.changing = map[string]int{}
	}
	b.changing[name]++
	return func() {
		b.actMu.Lock()
		defer b.actMu.Unlock()
		if b.changing[name]--; b.changing[name] == 0 {
			delete(b.changing, name)
		}
	}
}

// A VM that cannot be put to sleep (a disk that stalls, a full one) is not
// asked again every minute: after sleepBackoff, then twice as long each
// time, and after maxSleepFails attempts not until someone uses it again.
const (
	maxSleepFails = 5
	sleepBackoff  = 5 * time.Minute
)

// sleepFailed records that v could not be put to sleep. Called with b.mu
// held.
func (b *Box) sleepFailed(v VM, now time.Time, err error) {
	b.actMu.Lock()
	a := b.activityOf(v.Name, now)
	a.sleepFails++
	fails := a.sleepFails
	a.sleepRetry = now.Add(sleepBackoff << (fails - 1))
	if fails >= maxSleepFails {
		a.sleepRetry = now.AddDate(100, 0, 0)
	}
	if errors.Is(err, errLeftPaused) {
		a.health = "paused"
	}
	b.actMu.Unlock()
	if fails == maxSleepFails {
		log.Printf("%s: %s could not be put to sleep %d times in a row: it stays awake until someone uses it again", v.Owner, v.Name, fails)
	}
}

// mayRetrySleep tells whether a VM used as a says may be put to sleep now:
// not while it waits after a failed attempt. Called with b.actMu held.
func (a *activity) mayRetrySleep(now time.Time) bool {
	return a == nil || !now.Before(a.sleepRetry)
}

// noAnswerChecks is how many checks in a row a hypervisor or its VM may
// miss before the VM shows as unresponsive: the hypervisor is busy while it
// saves the VM, and a VM may be short of CPU or still booting.
const noAnswerChecks = 3

// agentRetry is how many checks apart boxe-agent in a VM that shows as
// unresponsive is asked again; sshd is at every check. Cloud Hypervisor
// v55.0 leaks a descriptor for each vsock connection that a hung VM leaves
// unanswered, and may end up using a whole CPU (fixed upstream in #9745).
const agentRetry = 30

var errGuestSilent = errors.New("neither boxe-agent nor sshd in it answers")

// guestAnswers tells whether anything in v answers. The hypervisor of a VM
// whose kernel crashed still does, and says it is running. Without
// boxe-agent (an older image) sshd tells: its first byte, or a connection
// refused or closed, which takes a kernel that works. askAgent false leaves
// boxe-agent out.
func (h *Hypervisor) guestAnswers(v VM, askAgent bool) bool {
	if askAgent && h.agent(v.Name, "ping", 5*time.Second) == nil {
		return true
	}
	c, err := h.dial("tcp", v.IP()+":22", 3*time.Second)
	if err != nil {
		return errors.Is(err, syscall.ECONNREFUSED)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = c.Read(make([]byte, 1))
	return !errors.Is(err, os.ErrDeadlineExceeded)
}

// checkVMM looks at what v's hypervisor says of it, and whether v itself
// answers, for a VM that should be running. Paused, it was left so by a sleep or a fork that failed: it
// runs on; with a whole snapshot, its sleep is finished. Its state shows in
// ls and the panel until it runs.
func (b *Box) checkVMM(v VM, now time.Time) {
	b.actMu.Lock()
	a := b.activityOf(v.Name, now)
	missed, run, changing := a.noAnswer, a.run, b.changing[v.Name] > 0
	b.actMu.Unlock()
	if changing {
		return
	}
	state, err := b.hv.vmmState(v.Name)
	health := ""
	switch {
	case err != nil:
		health = "unresponsive"
	case state == "Paused":
		health = "paused"
		// Under b.mu: a wake or a fork pauses VMs too, for a moment.
		b.mu.Lock()
		cur, gerr := b.store.Get(v.Name)
		if gerr != nil || !cur.same(v) || b.hv.State(v.Name) != "running" {
			b.mu.Unlock()
			return
		}
		if b.hv.Sleeping(v.Name) {
			// Saved, and its hypervisor is still there: boxed stopped
			// before it ended, or it did not end. It never ran on.
			if state, err := b.hv.vmmState(v.Name); err == nil && state == "Paused" {
				b.hv.endVMM(v.Name)
				log.Printf("%s: %s was saved and its hypervisor was still there: it sleeps now", v.Owner, v.Name)
			}
			b.mu.Unlock()
			return
		}
		if err = b.hv.Unpause(v.Name); err == nil {
			health = ""
			log.Printf("%s: %s was left paused by a failed sleep or copy: it runs again", v.Owner, v.Name)
		}
		b.mu.Unlock()
	case !b.hv.guestAnswers(v, missed < noAnswerChecks || missed%agentRetry == 0):
		health, err = "unresponsive", errGuestSilent
	}
	b.actMu.Lock()
	if b.act[v.Name] != a || a.run != run || b.changing[v.Name] > 0 {
		b.actMu.Unlock()
		return // it restarted or slept meanwhile: that was its previous run
	}
	if health == "unresponsive" {
		if a.noAnswer++; a.noAnswer < noAnswerChecks {
			health = a.health // not yet: as it was
		}
	} else {
		a.noAnswer = 0
	}
	was := a.health
	a.health = health
	if health == "" && was != "" {
		a.last = now // unused from now, not from before it stopped
	}
	b.actMu.Unlock()
	if health != was && health != "" {
		log.Printf("%s: %s is %s and answers nobody: %v (ssh %s restart %s boots it afresh)", v.Owner, v.Name, health, err, b.name, v.Name)
	}
	if health == "" && was == "unresponsive" {
		log.Printf("%s: %s answers again", v.Owner, v.Name)
	}
}

// vmState is v's state as ls and the panel show it: the hypervisor's, or
// what keeps a VM with a hypervisor from running.
func (b *Box) vmState(name string) string {
	state := b.hv.State(name)
	if state == "running" {
		b.actMu.Lock()
		if a := b.act[name]; a != nil && a.health != "" {
			state = a.health
		}
		b.actMu.Unlock()
	}
	return state
}

// busy counts a connection to the VM opening (+1) or closing (-1); 0 for a
// use that is counted elsewhere (boxed -front) or not at all (a wake).
func (b *Box) busy(name string, delta int) {
	b.actMu.Lock()
	defer b.actMu.Unlock()
	a := b.activityOf(name, time.Now())
	a.conns += delta
	a.last = time.Now()
	a.job = time.Time{} // in use: no longer just up for a job
	if delta >= 0 {
		a.sleepFails, a.sleepRetry = 0, time.Time{} // used again: sleeping gets its tries back
	}
}

// booted forgets what boxed knew of the VM's previous run: a new
// hypervisor counts CPU time and traffic from zero, and is not paused.
// Its open connections stay counted. It counts as used from now.
func (b *Box) booted(name string) {
	b.actMu.Lock()
	defer b.actMu.Unlock()
	a := b.activityOf(name, time.Now())
	*a = activity{conns: a.conns, front: a.front, last: time.Now(), run: a.run + 1}
}

// forget drops what boxed knew of a VM that no longer runs. Connections
// that are not closed yet stay counted. Called with b.actMu held.
func (b *Box) forget(name string) {
	if a := b.act[name]; a != nil && a.conns != 0 {
		*a = activity{conns: a.conns, last: a.last, run: a.run + 1}
		return
	}
	delete(b.act, name)
}

func (b *Box) activityOf(name string, now time.Time) *activity {
	if b.act == nil {
		b.act = map[string]*activity{}
	}
	a := b.act[name]
	if a == nil {
		a = &activity{last: now}
		b.act[name] = a
	}
	return a
}

// syncFront takes from boxed -front how many connections it pipes to each
// VM. false if it does not answer: then no VM counts as unused.
func (b *Box) syncFront(now time.Time) bool {
	if b.front == nil {
		return true
	}
	b.frontMu.Lock() // an older answer must not undo a newer one
	defer b.frontMu.Unlock()
	open, err := b.front.conns()
	if err != nil {
		log.Printf("front: %v", err)
		return false
	}
	b.actMu.Lock()
	defer b.actMu.Unlock()
	for _, a := range b.act {
		a.front = 0
	}
	for name, n := range open {
		b.activityOf(name, now).front = n
	}
	return true
}

// idle tells whether a VM used as a says can go to sleep: nobody has used
// it for sleepAfter or, woken up for a job, it has been idle for jobIdle
// since the job's time. Called with b.actMu held.
func (b *Box) idle(a *activity, now time.Time) bool {
	if a == nil || !a.unused() || !a.answers() || !a.mayRetrySleep(now) {
		return false
	}
	if !a.job.IsZero() {
		since := a.last
		if a.job.After(since) {
			since = a.job
		}
		return now.Sub(since) >= jobIdle
	}
	return b.sleepAfter > 0 && now.Sub(a.last) >= b.sleepAfter
}

// sleepIdle puts to sleep the VMs nobody has used for sleepAfter: no SSH or
// web connection, little CPU, little traffic. Runs every minute or so; its
// readings also give the CPU use in ls, so it runs even if VMs never sleep.
func (b *Box) sleepIdle(now time.Time) {
	sleeps := b.hv.SleepDir != "" && b.syncFront(now)
	vms, err := b.store.List("")
	if err != nil {
		log.Printf("sleep: %v", err)
		return
	}
	for _, v := range vms {
		state := b.hv.State(v.Name)
		b.noticePower(v, state)
		if state != "running" {
			b.actMu.Lock()
			b.forget(v.Name)
			b.actMu.Unlock()
			continue
		}
		if b.hv.SleepDir != "" { // only then is ch-remote there, and are VMs ever paused
			b.checkVMM(v, now)
		}
		cpu, traffic := b.hv.CPUUsage(v.Name), Traffic(v)
		b.actMu.Lock()
		a := b.activityOf(v.Name, now)
		if dt := now.Sub(a.at); !a.at.IsZero() && dt > 0 {
			if float64(cpu-a.cpu) > busyCPU*float64(dt) || float64(traffic-a.traffic) > busyTraffic*dt.Minutes() {
				a.last = now
			}
		}
		if a.conns > 0 || a.front > 0 || v.KeepAwake {
			a.last = now // a VM kept awake is unused from when that ends
		}
		a.cpu, a.traffic, a.at = cpu, traffic, now
		idle := sleeps && b.idle(a, now)
		b.actMu.Unlock()
		if idle {
			b.sleepIfIdle(v, now)
		}
	}
}

// sleepIfIdle puts v to sleep unless it was used meanwhile, or went to
// sleep already: a wake may have made room with it. A VM with a job due
// soon stays awake for it.
func (b *Box) sleepIfIdle(v VM, now time.Time) {
	// The front and boxe-agent first, without b.mu: a VM that keeps its
	// agent from answering must not hold up everyone else. A connection
	// opened meanwhile marks the VM used, which is checked again below.
	if !b.syncFront(now) {
		return
	}
	schedule := b.schedule(v, 5*time.Second)
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.change(v.Name)() // before the last look: who comes later waits
	b.actMu.Lock()
	a := b.act[v.Name]
	idle, job := b.idle(a, now), a != nil && !a.job.IsZero()
	b.actMu.Unlock()
	cur, err := b.store.Get(v.Name)
	if !idle || err != nil || !cur.same(v) || cur.Name != v.Name || cur.KeepAwake || b.hv.State(v.Name) != "running" {
		return
	}
	if next, _ := nextJob(schedule, now); !next.IsZero() && next.Sub(now) < minNap {
		return
	}
	if err := b.sleep(cur, schedule, now); err != nil {
		log.Printf("%s: sleep %s: %v", cur.Owner, cur.Name, err)
		return
	}
	if job {
		log.Printf("%s: %s went back to sleep after its job", cur.Owner, cur.Name)
	} else {
		log.Printf("%s: %s went to sleep, unused for %s", cur.Owner, cur.Name, b.sleepAfter)
	}
}

// sleep puts v to sleep and records when the next job of schedule (what
// boxe-agent said is scheduled in v) runs: WakeLoop wakes v up for it.
// Called with b.mu held.
func (b *Box) sleep(v VM, schedule string, now time.Time) error {
	defer b.change(v.Name)()
	if err := b.hv.Sleep(v); err != nil {
		b.sleepFailed(v, now, err)
		return err
	}
	b.actMu.Lock()
	b.forget(v.Name)
	b.actMu.Unlock()
	next, what := nextJob(schedule, now)
	if err := b.store.SetNextJob(v.Name, next, schedule); err != nil {
		log.Printf("%s: sleep %s: %v", v.Owner, v.Name, err)
	}
	if !next.IsZero() {
		log.Printf("%s: %s wakes up at %s for %s", v.Owner, v.Name, next.Add(-wakeLead).Local().Format(time.DateTime), what)
	}
	return nil
}

// sleepForRoom puts v to sleep to make room, unless someone reaches it
// meanwhile, or used it less than idle ago. Called with b.mu held.
func (b *Box) sleepForRoom(v VM, idle time.Duration, now time.Time) error {
	schedule := b.schedule(v, time.Second) // under b.mu: boxe-agent gets little time
	defer b.change(v.Name)()
	// Who comes from now on waits. Who came before is counted here, then by
	// the front once it has the connection: here, the front, and here again.
	unused := func() bool {
		b.actMu.Lock()
		defer b.actMu.Unlock()
		a := b.act[v.Name]
		return a.unused() && (a == nil || now.Sub(a.last) >= idle)
	}
	if !unused() || !b.syncFront(now) || !unused() {
		return errors.New("in use again")
	}
	return b.sleep(v, schedule, now)
}

// SleepLoop records what VMs use and puts idle ones to sleep, every so
// often (a minute: the CPU of a sample is over the time since the last).
func (b *Box) SleepLoop(every time.Duration) {
	for {
		time.Sleep(every)
		now := time.Now()
		b.sample(now)
		b.sleepIdle(now)
	}
}

// sampleMaxAge is how long the usage of VMs is kept, for the panel's charts.
const sampleMaxAge = 30 * 24 * time.Hour

// sample records what each VM uses now.
func (b *Box) sample(now time.Time) {
	vms, list, err := b.list("", now)
	if err != nil {
		log.Printf("sample: %v", err)
		return
	}
	for i, v := range vms {
		j := list[i]
		if err := b.store.AddSample(v.Name, Sample{At: now, CPU: j.CPUPercent, Mem: j.MemUsed, Disk: j.DiskUsed}); err != nil {
			log.Printf("sample: %v", err)
			return
		}
	}
	if err := b.store.PruneSamples(now.Add(-sampleMaxAge)); err != nil {
		log.Printf("sample: %v", err)
	}
	if err := b.store.PruneLLMUsage(now.Add(-llmUsageMaxAge)); err != nil {
		log.Printf("sample: %v", err)
	}
}

// wake wakes the VM named name if it sleeps, and waits for its SSH server.
// user: only who may use it may wake it; empty: any member (the web).
func (b *Box) wake(user, name string) error {
	return b.wakeIf(name, func(v VM) bool { return user == "" || b.store.HasAccess(v, user) })
}

// wakeVM wakes v, not a VM that took its name since: the web checked who
// may reach v, not the new one.
func (b *Box) wakeVM(v VM) error {
	return b.wakeIf(v.Name, v.same)
}

// wakeIf wakes the VM named name if it sleeps and ok says so. For one that
// is awake it does not wait for what goes on with other VMs. Who is about
// to connect to the VM counts as using it (busy) before calling: otherwise
// it could go to sleep in between.
func (b *Box) wakeIf(name string, ok func(VM) bool) error {
	if v, err := b.store.Get(name); err != nil || !ok(v) {
		return nil // whoever called reports what is wrong
	}
	b.actMu.Lock()
	changing := b.changing[name] > 0
	b.actMu.Unlock()
	if !changing && !b.hv.Sleeping(name) {
		return nil
	}
	b.mu.Lock()
	v, err := b.store.Get(name)
	if err == nil && !ok(v) {
		err = errNotFound
	}
	if err != nil || !b.hv.Sleeping(name) {
		b.mu.Unlock()
		return nil // nothing to wake: whoever called reports what is wrong
	}
	if err := b.makeRoom(v); err != nil {
		b.mu.Unlock()
		return err
	}
	start := time.Now()
	err = b.wakeUp(v)
	b.mu.Unlock()
	if err != nil {
		log.Printf("%s: wake %s: %v", v.Owner, name, err)
		return hostErrorf("could not wake %s up", name)
	}
	b.busy(name, 0) // it counts as used from now
	if err := b.hv.WaitSSH(v, 10*time.Second); err != nil {
		return err
	}
	go b.afterWake(v) // not in the way of who woke it
	log.Printf("%s: %s woke up in %s", v.Owner, name, time.Since(start).Round(time.Millisecond))
	return nil
}

// makeRoom makes room for v to wake up, in its owner's RAM quota and in
// the host's RAM. Called with b.mu held.
func (b *Box) makeRoom(v VM) error {
	if err := b.makeUserRoom(v); err != nil {
		return err
	}
	return b.makeHostRoom(v, "")
}

// makeUserRoom puts v's owner's idle VMs to sleep, the longest unused
// first, until v fits awake in their RAM quota. VMs in use or kept awake
// stay awake. Called with b.mu held.
func (b *Box) makeUserRoom(v VM) error {
	if b.limits.UserMem == 0 {
		return nil
	}
	vms, err := b.store.List(v.Owner)
	if err != nil {
		return err
	}
	awake, _ := memMiB(v.Mem)
	var idle []VM
	last := map[string]time.Time{}
	synced := b.syncFront(time.Now())
	b.actMu.Lock()
	for _, o := range vms {
		if o.Name == v.Name || b.hv.Sleeping(o.Name) || o.Power == powerStopped {
			continue
		}
		m, _ := memMiB(o.Mem)
		awake += m
		if a := b.act[o.Name]; a.unused() && a.answers() {
			if a != nil {
				last[o.Name] = a.last
			}
			if !o.KeepAwake && b.hv.SleepDir != "" && synced && a.mayRetrySleep(time.Now()) {
				idle = append(idle, o)
			}
		}
	}
	b.actMu.Unlock()
	sort.SliceStable(idle, func(i, j int) bool { return last[idle[i].Name].Before(last[idle[j].Name]) })
	for _, o := range idle {
		if awake <= b.limits.UserMem {
			break
		}
		if b.hv.State(o.Name) != "running" {
			continue
		}
		if err := b.sleepForRoom(o, 0, time.Now()); err != nil {
			log.Printf("%s: sleep %s: %v", o.Owner, o.Name, err)
			continue
		}
		log.Printf("%s: %s went to sleep to make room for %s", o.Owner, o.Name, v.Name)
		m, _ := memMiB(o.Mem)
		awake -= m
	}
	if awake > b.limits.UserMem {
		return fmt.Errorf("%s does not fit in your %dG of RAM next to your other awake VMs, which are in use or kept awake: put one to sleep (ssh %s sleep <name>) or delete one",
			v.Name, b.limits.UserMem/1024, b.name)
	}
	return nil
}

// roomIdle is how long a VM must have been unused before someone else's
// VM may put it to sleep to make room in the host's RAM. Doing work (an
// agent, a build) counts as use.
const roomIdle = 5 * time.Minute

// makeHostRoom puts awake VMs to sleep, anyone's, the longest unused
// first, until v fits awake in the host's RAM. Only VMs with no
// connection, unused for roomIdle and not kept awake; never keep (the
// source of a copy). Called with b.mu held.
func (b *Box) makeHostRoom(v VM, keep string) error {
	if b.limits.HostMem == 0 {
		return nil
	}
	vms, err := b.store.List("")
	if err != nil {
		return err
	}
	awake, _ := memMiB(v.Mem)
	var idle []VM
	last := map[string]time.Time{}
	now := time.Now()
	synced := b.syncFront(now)
	b.actMu.Lock()
	for _, o := range vms {
		if o.Name == v.Name || b.hv.Sleeping(o.Name) || o.Power == powerStopped {
			continue
		}
		m, _ := memMiB(o.Mem)
		awake += m
		a := b.act[o.Name]
		if a != nil && a.unused() && a.answers() && now.Sub(a.last) >= roomIdle &&
			o.Name != keep && !o.KeepAwake && b.hv.SleepDir != "" && synced && a.mayRetrySleep(now) {
			last[o.Name] = a.last
			idle = append(idle, o)
		}
	}
	b.actMu.Unlock()
	sort.SliceStable(idle, func(i, j int) bool { return last[idle[i].Name].Before(last[idle[j].Name]) })
	for _, o := range idle {
		if awake <= b.limits.HostMem {
			break
		}
		if b.hv.State(o.Name) != "running" {
			continue
		}
		if err := b.sleepForRoom(o, roomIdle, now); err != nil {
			log.Printf("%s: sleep %s: %v", o.Owner, o.Name, err)
			continue
		}
		log.Printf("%s: %s went to sleep to make room in the host's RAM for %s", o.Owner, o.Name, v.Name)
		m, _ := memMiB(o.Mem)
		awake -= m
	}
	if awake > b.limits.HostMem {
		log.Printf("no room in the host's RAM for %s (%s): %dM awake, at most %dM", v.Name, v.Mem, awake, b.limits.HostMem)
		return fmt.Errorf("the host has no RAM left for %s: the other awake VMs are in use; try again in a few minutes, put one of yours to sleep (ssh %s sleep <name>) or use less --mem",
			v.Name, b.name)
	}
	return nil
}

func (b *Box) cmdSleep(o output, user string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: ssh %s sleep <name>", b.name)
	}
	b.mu.RLock()
	v, err := b.owned(user, args[0])
	b.mu.RUnlock()
	if err != nil {
		return err
	}
	// What is scheduled in it before b.mu, as in sleepIfIdle.
	schedule := b.schedule(v, 5*time.Second)
	b.mu.Lock()
	defer b.mu.Unlock()
	if cur, err := b.owned(user, v.Name); err != nil || !cur.same(v) {
		return fmt.Errorf("%s changed meanwhile: try again", v.Name)
	}
	now := time.Now()
	if err := b.sleep(v, schedule, now); err != nil {
		log.Printf("%s: sleep %s: %v", user, v.Name, err)
		if errors.Is(err, errGuestSilent) {
			return fmt.Errorf("%s does not answer, and would wake up the same: ssh %s restart %s boots it afresh", v.Name, b.name, v.Name)
		}
		return hostErrorf("could not put %s to sleep: %v", v.Name, err)
	}
	log.Printf("%s: put %s to sleep", user, v.Name)
	text := v.Name + " is asleep: it wakes up when you connect to it\n"
	if cur, err := b.store.Get(v.Name); err == nil && !cur.NextJob.IsZero() {
		text = fmt.Sprintf("%s is asleep: it wakes up when you connect to it, and at %s for the next job scheduled in it\n",
			v.Name, wakeTime(cur.NextJob.Add(-wakeLead), now))
	}
	o.print(done{v.Name, "sleeping"}, text)
	return nil
}

func (b *Box) cmdWake(o output, user string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: ssh %s wake <name>", b.name)
	}
	v, err := b.usable(user, args[0])
	if err != nil {
		return err
	}
	if err := b.wake(user, args[0]); err != nil {
		return err
	}
	switch state := b.hv.State(v.Name); state {
	case "running", "starting":
	case "stopped":
		return b.offError(user, v)
	default:
		return fmt.Errorf("%s is %s: ssh %s restart %s boots it afresh", v.Name, state, b.name, v.Name)
	}
	o.print(done{args[0], "running"}, args[0]+" is awake\n")
	return nil
}

func (b *Box) cmdKeepAwake(o output, user string, args []string) error {
	if len(args) != 2 || (args[1] != "on" && args[1] != "off") {
		return fmt.Errorf("usage: ssh %s keep-awake <name> on|off", b.name)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	v, err := b.owned(user, args[0])
	if err != nil {
		return err
	}
	if err := b.store.SetKeepAwake(v.Name, args[1] == "on"); err != nil {
		return err
	}
	v.KeepAwake = args[1] == "on"
	text := v.Name + " goes to sleep when unused\n"
	if v.KeepAwake {
		text = v.Name + " stays awake\n"
	}
	o.print(b.vmJSON(v), text)
	return nil
}

// wakeKeptAwake wakes up the sleeping VMs that are kept awake: servers put
// to sleep by hand before the host rebooted. Run as boxed starts.
func (b *Box) wakeKeptAwake() {
	vms, err := b.store.List("")
	if err != nil {
		log.Printf("wake: %v", err)
		return
	}
	for _, v := range vms {
		if !v.KeepAwake || !b.hv.Sleeping(v.Name) {
			continue
		}
		if err := b.wake("", v.Name); err != nil {
			log.Printf("%s: %s is kept awake and did not wake up: %v", v.Owner, v.Name, err)
		}
	}
}
