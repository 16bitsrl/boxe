package main

import (
	"fmt"
	"log"
	"strings"
	"time"
)

// A VM that was turned off, with ssh boxe stop or from inside, stays off
// until someone restarts it. boxed records it (VM.Power): after a reboot of
// the host, every VM is off.

// bootKey is the setting with the host's boot in which boxed last started.
const bootKey = "boot_id"

// startVMs brings back the VMs that should be on, as boxed starts: after a
// reboot of the host (boot says which boot this is) all but those turned
// off; otherwise those that crashed or did not boot. Sleeping ones sleep on.
// One that is off for no known reason is left to noticePower.
func (b *Box) startVMs(boot string) ([]VM, error) {
	vms, err := b.store.List("")
	if err != nil {
		return nil, err
	}
	// The first time too, when it is not known which VMs were turned off.
	rebooted := true
	if last, err := b.store.Setting(bootKey); err != nil {
		log.Printf("start: %v", err)
	} else {
		rebooted = last != boot
	}
	if rebooted {
		if err := b.store.HostRebooted(boot); err != nil {
			log.Printf("start: %v", err) // they start all the same
		}
	}
	for _, v := range vms {
		if rebooted && v.Power == "" {
			v.Power = powerStarting
		}
		if !b.hv.Running(v.Name) && !b.hv.Sleeping(v.Name) {
			switch {
			case v.Power == powerStopped:
				continue
			case v.Power == "" && b.hv.activeState(v.Name) != "failed":
				continue
			case v.Power == "":
				b.setPower(v, powerStarting)
				v.Power = powerStarting
			}
		}
		if err := b.hv.Start(v); err != nil {
			log.Printf("start %s: %v", v.Name, err)
		} else if v.Power != "" {
			b.setPower(v, "")
		}
	}
	return vms, nil
}

// recordPower records v's power. What could not be recorded is kept for
// noticePower to try again. Called with b.mu held.
func (b *Box) recordPower(v VM, power string) error {
	if err := b.store.SetPower(v.Name, power); err != nil {
		if b.unsaved == nil {
			b.unsaved = map[string]string{}
		}
		b.unsaved[v.Name] = power
		return err
	}
	delete(b.unsaved, v.Name)
	return nil
}

// setPower is recordPower where failing to must not stop what goes on.
func (b *Box) setPower(v VM, power string) {
	if err := b.recordPower(v, power); err != nil {
		log.Printf("%s: %s: %v", v.Owner, v.Name, err)
	}
}

// wakeUp wakes v. If it fails with the snapshot gone, or boxed dies half
// way, v is off and should not be. Called with b.mu held.
func (b *Box) wakeUp(v VM) error {
	defer b.change(v.Name)()
	b.setPower(v, powerStarting)
	err := b.hv.Wake(v)
	if err == nil || b.hv.Sleeping(v.Name) {
		b.setPower(v, "")
	}
	return err
}

// activeState is what systemd says of v's hypervisor: active, inactive (it
// ended by itself, or was stopped), failed... Empty if it does not answer.
func (h *Hypervisor) activeState(name string) string {
	out, _ := h.exec(5*time.Second, "systemctl", "is-active", unit(name))
	return strings.TrimSpace(string(out))
}

// hostUp tells whether the host is surely not shutting down, which stops
// VMs too.
func (h *Hypervisor) hostUp() bool {
	out, _ := h.exec(5*time.Second, "systemctl", "is-system-running")
	s := strings.TrimSpace(string(out))
	return s == "running" || s == "degraded"
}

// noticePower records that v was turned off from inside, or is on after
// all. v and its state are as they were a moment ago. In doubt it leaves
// things as they are: a VM wrongly taken for turned off would stay off.
func (b *Box) noticePower(v VM, state string) {
	on, off := state == "running" && v.Power != "", state == "stopped" && v.Power == ""
	if !on && !off {
		return // as recorded
	}
	b.mu.Lock() // not while it restarts
	defer b.mu.Unlock()
	cur, err := b.store.Get(v.Name)
	if err != nil || !cur.same(v) {
		return
	}
	if power, ok := b.unsaved[v.Name]; ok {
		b.setPower(cur, power) // what boxed knew, not what it looks like
		return
	}
	switch {
	case cur.Power != "" && b.hv.Running(v.Name):
		b.setPower(cur, "")
	// The host last: it may have begun to shut down meanwhile.
	case cur.Power == "" && !b.hv.Sleeping(v.Name) && b.hv.activeState(v.Name) == "inactive" && b.hv.hostUp():
		log.Printf("%s: %s was turned off from inside: it stays off until it is restarted", v.Owner, v.Name)
		b.setPower(cur, powerStopped)
	}
}

// offError tells user that v is off and who can turn it on.
func (b *Box) offError(user string, v VM) error {
	if v.Owner == user || b.keys.Admin(user) {
		return fmt.Errorf("%s is off: ssh %s restart %s turns it on", v.Name, b.name, v.Name)
	}
	return fmt.Errorf("%s is off: ask %s to turn it on", v.Name, v.Owner)
}

func (b *Box) cmdStop(o output, user string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: ssh %s stop <name>", b.name)
	}
	v, err := b.stop(user, b.keys.Admin(user), args[0])
	if err != nil {
		return err
	}
	o.print(ownedDone{v.Name, "stopped", v.Owner}, fmt.Sprintf("%s is off%s: ssh %s restart %s turns it on again\n", v.Name, whose(user, v, "is"), b.name, v.Name))
	return nil
}

// stop turns the VM name of user (any VM for an admin) off. A sleeping VM
// forgets its memory.
func (b *Box) stop(user string, admin bool, name string) (VM, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, err := b.manageable(user, admin, name)
	if err != nil {
		return v, err
	}
	defer b.change(v.Name)()
	if err := b.hv.Stop(v); err != nil {
		log.Printf("%s: stop %s: %v", user, v.Name, err)
		return v, hostErrorf("could not turn %s off", v.Name)
	}
	if err := b.recordPower(v, powerStopped); err != nil {
		return v, err
	}
	b.actMu.Lock()
	b.forget(v.Name)
	b.actMu.Unlock()
	log.Printf("%s: turned %s off%s", user, v.Name, whose(user, v, "is"))
	return v, nil
}
