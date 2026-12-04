package main

import (
	"strings"
	"testing"
	"time"
)

// lastBoot is the last systemd-run that started name's hypervisor.
func (f *fakeHost) lastBoot(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	run := ""
	for _, c := range f.cmds {
		if strings.HasPrefix(c, "systemd-run") && strings.Contains(c, unit(name)) {
			run = c
		}
	}
	return run
}

// The owner changes a VM's CPUs and RAM: it powers off and boots again
// with them, same name, same disk, same address.
func TestResize(t *testing.T) {
	c := newCLI(t, "alice", "bob")
	c.must("alice", "new test --cpu 2 --mem 4G")
	if _, _, ok := c.run("bob", "resize test --mem 1G"); ok {
		t.Error("bob resized alice's VM")
	}
	out := c.must("alice", "resize test --mem 2G --cpu 1")
	if !strings.Contains(out, "test restarted with 1 CPU, 2G RAM") {
		t.Errorf("resize: %q", out)
	}
	var v vmJSON
	c.json("alice", "resize test --cpu 3 --json", &v)
	if v.Name != "test" || v.CPUs != 3 || v.Mem != "2G" || v.State != "running" || v.IP != "10.42.0.2" {
		t.Errorf("resize --json: %+v", v)
	}
	boot := c.host.lastBoot("test")
	for _, want := range []string{"--cpus boot=3", "--memory size=2G", "-p CPUQuota=300%"} {
		if !strings.Contains(boot, want) {
			t.Errorf("boot lacks %q:\n%s", want, boot)
		}
	}
	if c.host.ran("zfs destroy") {
		t.Error("the disk was destroyed")
	}
	var list []vmJSON
	c.json("alice", "ls --json", &list)
	if len(list) != 1 || list[0].CPUs != 3 || list[0].Mem != "2G" {
		t.Errorf("ls after resize: %+v", list)
	}
}

// A sleeping VM's memory cannot come back in a different size: it boots
// afresh.
func TestResizeSleepingVM(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test --mem 2G")
	c.must("alice", "sleep test")
	c.must("alice", "resize test --mem 1G")
	h := c.box.hv
	if h.Sleeping("test") || h.State("test") != "running" {
		t.Errorf("after resize: sleeping %v, %s", h.Sleeping("test"), h.State("test"))
	}
	if boot := c.host.lastBoot("test"); strings.Contains(boot, "--restore") || !strings.Contains(boot, "--memory size=1G") {
		t.Errorf("not a fresh boot with 1G:\n%s", boot)
	}
}

// What would not fit is refused before the VM is touched.
func TestResizeLimits(t *testing.T) {
	c := newCLI(t, "alice")
	c.box.limits = Limits{VMMem: 4096, UserMem: 4096}
	c.must("alice", "new test --mem 2G")
	c.must("alice", "new other --mem 2G")
	c.must("alice", "keep-awake other on")
	stops := c.host.count("systemctl stop " + unit("test"))
	for cmd, want := range map[string]string{
		"resize test":               "usage",
		"resize test --mem 8G":      "at most 4G",
		"resize test --mem 3G":      "does not fit",
		"resize test --cpu 9":       "--cpu between 1 and 8",
		"resize test --mem lots":    "--mem like",
		"resize nope --mem 1G":      "no VM named nope",
		"resize test --mem 2G":      "already",
		"resize test other --cpu 1": "usage",
	} {
		out, errOut, ok := c.run("alice", cmd)
		if ok || !strings.Contains(out+errOut, want) {
			t.Errorf("%s: %v %q, want an error with %q", cmd, ok, out+errOut, want)
		}
	}
	if n := c.host.count("systemctl stop " + unit("test")); n != stops || c.box.hv.State("test") != "running" {
		t.Error("the VM was touched")
	}
	var list []vmJSON
	c.json("alice", "ls --json", &list)
	for _, v := range list {
		if v.Mem != "2G" || v.CPUs != 2 {
			t.Errorf("changed anyway: %+v", v)
		}
	}
}

// A copy boots afresh: it can have other CPUs and RAM. A fork goes on
// from its source's memory: it cannot.
func TestCopyWithOtherSize(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test --cpu 2 --mem 4G")
	var v vmJSON
	c.json("alice", "cp test small --mem 1G --json", &v)
	if v.Name != "small" || v.Mem != "1G" || v.CPUs != 2 {
		t.Errorf("cp --mem: %+v", v)
	}
	c.json("alice", "cp --cpu 1 test one --json", &v)
	if v.Name != "one" || v.Mem != "4G" || v.CPUs != 1 {
		t.Errorf("cp --cpu: %+v", v)
	}
	if out, errOut, ok := c.run("alice", "fork test big --mem 8G"); ok || !strings.Contains(out+errOut, "cp") {
		t.Errorf("fork --mem: %v %q", ok, out+errOut)
	}
}

// A resized or restarted VM is a fresh boot: what boxed knew of the old
// one (it was paused, its CPU time and traffic) no longer holds.
func TestResizeForgetsTheOldRun(t *testing.T) {
	for _, cmd := range []string{"resize test --mem 1G", "restart test"} {
		c := newCLI(t, "alice")
		c.must("alice", "new test --mem 2G")
		c.box.actMu.Lock()
		a := c.box.activityOf("test", time.Now())
		a.health, a.cpu, a.traffic, a.job = "paused", 1<<40, 1<<40, time.Now()
		c.box.actMu.Unlock()
		c.must("alice", cmd)
		var list []vmJSON
		c.json("alice", "ls --json", &list)
		if len(list) != 1 || list[0].State != "running" {
			t.Errorf("%s: state after: %+v", cmd, list)
		}
		c.box.actMu.Lock()
		if a := c.box.act["test"]; a.cpu != 0 || a.traffic != 0 || !a.job.IsZero() {
			t.Errorf("%s: old counters kept: %+v", cmd, a)
		}
		c.box.actMu.Unlock()
	}
}

// Over the limits (lowered since, or full), a VM can still be given less
// RAM or other CPUs: it does not need more room.
func TestResizeDownOverTheLimits(t *testing.T) {
	c := newCLI(t, "alice")
	c.must("alice", "new test --mem 4G")
	c.must("alice", "new other --mem 2G")
	c.must("alice", "keep-awake other on")
	c.box.limits = Limits{VMMem: 2048, UserMem: 4096, HostMem: 4096}
	c.must("alice", "resize test --cpu 1")
	c.must("alice", "resize test --mem 3G")
	if _, _, ok := c.run("alice", "resize test --mem 4G"); ok {
		t.Error("grew past the limits")
	}
}
