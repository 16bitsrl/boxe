package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

// powerOffInside is `sudo poweroff` in the VM: its hypervisor ends.
func (c *cli) powerOffInside(name string) {
	c.host.mu.Lock()
	defer c.host.mu.Unlock()
	delete(c.host.running, unit(name))
}

// hostReboots turns every VM off as a reboot of the host does; asleep they
// stay asleep.
func (c *cli) hostReboots() {
	c.host.mu.Lock()
	defer c.host.mu.Unlock()
	clear(c.host.running)
	c.box.act = nil
}

func (c *cli) wantState(name, want string) {
	c.t.Helper()
	if s := c.box.hv.State(name); s != want {
		c.t.Errorf("%s is %s, want %s", name, s, want)
	}
}

// A VM its owner turned off stays off, through restarts of boxed (every
// deploy) and reboots of the host, until they restart it.
func TestStoppedVMStaysOff(t *testing.T) {
	c := newCLI(t, "alice", "bob")
	c.must("alice", "new test")
	c.must("alice", "new other")
	c.box.startVMs("boot1")
	if _, _, ok := c.run("bob", "stop test"); ok {
		t.Fatal("bob turned alice's VM off")
	}
	if out := c.must("alice", "stop test"); !strings.Contains(out, "test is off") || !strings.Contains(out, "restart test") {
		t.Errorf("stop: %q", out)
	}
	c.wantState("test", "stopped")
	c.box.startVMs("boot1")
	c.wantState("test", "stopped")
	c.hostReboots()
	c.box.startVMs("boot2")
	c.wantState("test", "stopped")
	c.wantState("other", "running")

	c.must("alice", "restart test")
	c.wantState("test", "running")
	c.hostReboots()
	c.box.startVMs("boot3")
	c.wantState("test", "running")
}

// So does one turned off from inside, once boxed noticed.
func TestVMPoweredOffInsideStaysOff(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new seen")
	c.must("alice", "new unseen")
	c.must("alice", "new other")
	c.box.startVMs("boot1")
	c.powerOffInside("seen")
	c.box.sleepIdle(time.Now())
	c.powerOffInside("unseen") // and boxed is replaced before it looks
	c.box.startVMs("boot1")
	c.wantState("unseen", "stopped")
	c.box.sleepIdle(time.Now())
	c.hostReboots()
	c.box.startVMs("boot2")
	c.wantState("seen", "stopped")
	c.wantState("unseen", "stopped")
	c.wantState("other", "running")
}

// The host shutting down turns VMs off too: those come back.
func TestHostShutdownDoesNotCountAsStop(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test")
	c.box.startVMs("boot1")
	c.host.stopping = true
	c.powerOffInside("test")
	c.box.sleepIdle(time.Now())
	c.host.stopping = false
	c.box.startVMs("boot2")
	c.wantState("test", "running")
}

// systemd too busy to answer does not make a VM look turned off.
func TestNoAnswerDoesNotCountAsStop(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test")
	c.box.startVMs("boot1")
	c.host.fail["systemctl is-active"] = true
	c.box.sleepIdle(time.Now())
	delete(c.host.fail, "systemctl is-active")
	c.hostReboots()
	c.box.startVMs("boot2")
	c.wantState("test", "running")
}

// The first boxed that keeps track of it cannot tell a VM that was turned
// off from one that did not boot: it starts them all, once.
func TestFirstStartWithStop(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new off")
	c.must("alice", "new other")
	c.powerOffInside("off")
	c.box.startVMs("boot1")
	c.wantState("off", "running")
}

// The host may be shutting down and too busy to say so.
func TestUnknownHostStateDoesNotCountAsStop(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test")
	c.box.startVMs("boot1")
	c.host.fail["systemctl is-system-running"] = true
	c.powerOffInside("test")
	c.box.sleepIdle(time.Now())
	c.box.startVMs("boot1")
	c.hostReboots()
	c.box.startVMs("boot2")
	c.wantState("test", "running")
}

// Whatever boots or wakes up a VM records first that it should be on: if
// boxed dies half way, the next one starts it.
func TestBoxedKilledHalfWay(t *testing.T) {
	for name, do := range map[string]func(c *cli){
		"new":     func(c *cli) { c.run("alice", "new late") },
		"restart": func(c *cli) { c.run("alice", "restart test") },
		"resize":  func(c *cli) { c.run("alice", "resize test --cpu 1") },
		"wake":    func(c *cli) { c.must("alice", "sleep test"); c.run("alice", "wake test") },
		"job": func(c *cli) {
			c.must("alice", "sleep test")
			at := time.Now().Add(time.Minute)
			c.box.store.SetNextJob("test", at, "")
			c.box.wakeJobs(at)
		},
		"crashed": func(c *cli) {
			c.powerOffInside("test")
			c.host.failed[unit("test")] = true
			c.box.startVMs("boot1")
		},
		"reboot": func(c *cli) { c.hostReboots(); c.box.startVMs("boot2") },
	} {
		t.Run(name, func(t *testing.T) {
			c := newCLI(t, "alice")
			c.must("alice", "new test")
			c.box.startVMs("boot1")
			var got []string
			c.host.onRun = func(vm string) {
				v, _ := c.box.store.Get(vm)
				got = append(got, v.Power)
			}
			do(c)
			c.host.onRun = nil
			if len(got) != 1 || got[0] != powerStarting {
				t.Errorf("recorded as its hypervisor started: %q", got)
			}
			vms, _ := c.box.store.List("")
			for _, v := range vms {
				if v.Power != "" {
					t.Errorf("%s is recorded as %q after it started", v.Name, v.Power)
				}
			}
		})
	}
}

// A wake that fails after the snapshot is gone leaves the VM off, and
// nobody turned it off.
func TestFailedWakeDoesNotCountAsStop(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test")
	c.box.startVMs("boot1")
	c.must("alice", "sleep test")
	c.host.fail[chCmd("test", "resume")] = true
	c.run("alice", "wake test")
	delete(c.host.fail, chCmd("test", "resume"))
	c.box.sleepIdle(time.Now())
	if c.box.hv.Sleeping("test") {
		t.Fatal("still asleep: the test shows nothing")
	}
	c.box.startVMs("boot1")
	c.wantState("test", "running")
}

// A VM counts as off only once systemd says so.
func TestStopThatDoesNotEnd(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test")
	c.box.startVMs("boot1")
	c.host.fail["systemctl stop"], c.host.fail["systemctl is-active"] = true, true
	if out, _, ok := c.run("alice", "stop test"); ok {
		t.Errorf("stop: %q", out)
	}
	if v, _ := c.box.store.Get("test"); v.Power == powerStopped {
		t.Error("recorded as off")
	}
}

// Just turned off from inside, before boxed noticed.
func TestWakeOfVMJustPoweredOff(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test")
	c.powerOffInside("test")
	if out, errOut, ok := c.run("alice", "wake test"); ok || !strings.Contains(out+errOut, "test is off") {
		t.Errorf("wake: %v %q", ok, out+errOut)
	}
}

// A VM whose boot failed, or whose hypervisor crashed, was not turned off:
// boxed tries again when it starts.
func TestBootThatFailedIsTriedAgain(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test")
	c.must("alice", "new crashed")
	c.box.startVMs("boot1")
	c.host.fail["systemd-run"] = true
	if _, _, ok := c.run("alice", "restart test"); ok {
		t.Fatal("restarted")
	}
	c.powerOffInside("crashed")
	c.host.failed[unit("crashed")] = true
	c.box.sleepIdle(time.Now())
	delete(c.host.fail, "systemd-run")
	c.box.startVMs("boot1")
	c.wantState("test", "running")
	c.wantState("crashed", "running")

	c.hostReboots()
	c.host.fail["systemd-run"] = true
	c.box.startVMs("boot2")
	c.box.sleepIdle(time.Now())
	delete(c.host.fail, "systemd-run")
	c.box.startVMs("boot2")
	c.wantState("test", "running")
}

// Turned off, a sleeping VM forgets its memory; nothing wakes it up.
func TestStopSleepingVM(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test")
	c.must("alice", "sleep test")
	c.must("alice", "stop test")
	c.wantState("test", "stopped")
	if out, errOut, ok := c.run("alice", "wake test"); ok || !strings.Contains(out+errOut, "restart test") {
		t.Errorf("wake: %v %q", ok, out+errOut)
	}
	c.wantState("test", "stopped")
}

// A VM that is off takes no RAM; turning it on again takes it.
func TestStoppedVMTakesNoRAM(t *testing.T) {
	c := newCLI(t, "alice")
	c.box.limits = Limits{UserMem: 4096, HostMem: 4096}
	c.must("alice", "new one --mem 2G")
	c.must("alice", "new two --mem 2G")
	c.must("alice", "keep-awake two on")
	c.must("alice", "stop one")
	c.must("alice", "new three --mem 2G")
	c.must("alice", "keep-awake three on")
	for _, cmd := range []string{"restart one", "resize one --cpu 1"} {
		if out, errOut, ok := c.run("alice", cmd); ok || !strings.Contains(out+errOut, "does not fit") {
			t.Errorf("%s: %v %q", cmd, ok, out+errOut)
		}
	}
	c.wantState("one", "stopped")
	c.must("alice", "stop two")
	c.must("alice", "restart one")
	c.wantState("one", "running")
}

// Who connects to a VM that is off is told so, and who can turn it on.
func TestConnectToStoppedVM(t *testing.T) {
	c := newCLI(t, "alice", "bob")
	c.must("alice", "new test")
	v, _ := c.box.store.Get("test")
	c.box.store.Grant(v, "bob")
	c.must("alice", "stop test")
	c.host.down[v.IP()+":22"] = true
	for user, want := range map[string]string{"alice": "test is off: ssh boxe restart test", "bob": "test is off: ask alice"} {
		_, _, _, err := c.box.jump(user, "test.boxe", 22)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", user, err, want)
		}
	}
	w := &Web{state: c.box.vmState}
	if s := w.notAnswering(v, 8000); !strings.Contains(s, "test is off") {
		t.Errorf("web: %q", s)
	}
}

// A VM that wakes up with the memory of a boot on an older kernel file
// finds the current one when it reboots.
func TestWakeUsesTheCurrentKernel(t *testing.T) {
	h, f := newFakeHypervisor(t)
	v := runningVM(t, h, "test")
	h.Sleep(v)
	f.fail["systemd-run"] = true // keep the snapshot to look at it
	h.Wake(v)
	if s := readFile(t, h.sleepDir("test")+"/config.json"); !strings.Contains(s, `"kernel":"vmlinux"`) || !strings.Contains(s, `"cmdline":"quiet"`) {
		t.Errorf("config: %s", s)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The database could not be written (a full disk) while a wake failed: the
// VM is not taken for one that was turned off once it can.
func TestFailedWakeWithTheDatabaseReadOnly(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test")
	c.box.startVMs("boot1")
	c.must("alice", "sleep test")
	c.host.fail[chCmd("test", "resume")] = true
	c.box.store.db.Exec("PRAGMA query_only = ON")
	c.run("alice", "wake test")
	c.box.store.db.Exec("PRAGMA query_only = OFF")
	delete(c.host.fail, chCmd("test", "resume"))
	for range 2 {
		c.box.sleepIdle(time.Now())
	}
	c.hostReboots()
	c.box.startVMs("boot2")
	c.wantState("test", "running")
}

// A VM that was off and does not boot with its new size is off again, with
// the old one: turning it on might not fit.
func TestResizeOfStoppedVMThatDoesNotBoot(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test --mem 4G")
	c.box.startVMs("boot1")
	c.must("alice", "stop test")
	boots := 0
	c.host.fail["systemd-run"] = true
	c.host.onRun = func(string) { boots++ }
	if out, errOut, ok := c.run("alice", "resize test --mem 2G"); ok || !strings.Contains(out+errOut, "is off, as it was") {
		t.Errorf("resize: %v %q", ok, out+errOut)
	}
	if boots != 1 {
		t.Errorf("booted %d times, want 1", boots)
	}
	if v, _ := c.box.store.Get("test"); v.Power != powerStopped || v.Mem != "4G" {
		t.Errorf("recorded as %q with %s", v.Power, v.Mem)
	}
}

// A VM whose hypervisor crashed is not awake.
func TestWakeOfCrashedVM(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test")
	c.powerOffInside("test")
	c.host.failed[unit("test")] = true
	if out, errOut, ok := c.run("alice", "wake test"); ok || !strings.Contains(out+errOut, "restart test") {
		t.Errorf("wake: %v %q", ok, out+errOut)
	}
}

// exec and computer say that a VM is off, at once.
func TestExecInStoppedVM(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test")
	c.must("alice", "stop test")
	for _, cmd := range []string{"exec test uptime", "computer test left_click 1 1"} {
		if out, errOut, ok := c.run("alice", cmd); ok || !strings.Contains(out+errOut, "test is off: ssh boxe restart test") {
			t.Errorf("%s: %v %q", cmd, ok, out+errOut)
		}
	}
	if c.host.ran("ssh") {
		t.Error("tried to reach it")
	}
}
