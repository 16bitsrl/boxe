package main

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// `ssh boxe comment <vm> [text]` says what a VM is for and `ssh boxe emoji
// <vm> [emoji]` marks it: set by its owner or an admin, shown by ls --json,
// cleared without a value.
func TestCommentAndEmoji(t *testing.T) {
	c := newCLI(t, "alice", "bob", "dave")
	c.box.keys.mu.Lock()
	c.box.keys.admins = map[string]bool{"dave": true}
	c.box.keys.users = []string{"alice", "bob", "dave"}
	c.box.keys.mu.Unlock()
	c.must("alice", "new test")

	if out := c.must("alice", "comment test Banfi demo, for the sales team"); !strings.Contains(out, "Banfi demo") {
		t.Errorf("comment: %q", out)
	}
	c.must("alice", "emoji test 🍷")
	var list []vmJSON
	c.json("alice", "ls --json", &list)
	if len(list) != 1 || list[0].Comment != "Banfi demo, for the sales team" || list[0].Emoji != "🍷" {
		t.Errorf("ls --json: %+v", list)
	}
	// Quoted as the panel sends it: one word, kept as typed.
	c.must("alice", "comment test "+cmdLine([]string{`it's a "demo"`}))
	if v, _ := c.box.store.Get("test"); v.Comment != `it's a "demo"` {
		t.Errorf("quoted comment %q", v.Comment)
	}

	for _, bad := range []string{"emoji test abc", "emoji test 🍷 🍷", "emoji test " + strings.Repeat("🍷", 9),
		"comment test " + strings.Repeat("x", 121), "comment nope hi", "emoji nope 🍷"} {
		if _, _, ok := c.run("alice", bad); ok {
			t.Errorf("%q: accepted", bad)
		}
	}
	// Someone else's VM: not bob's to label, but the admin's.
	if _, _, ok := c.run("bob", "comment test mine now"); ok {
		t.Errorf("bob commented alice's VM")
	}
	if out := c.must("dave", "emoji test 🧪"); !strings.Contains(out, "alice's") {
		t.Errorf("admin emoji: %q", out)
	}

	c.must("alice", "comment test")
	c.must("alice", "emoji test")
	if v, _ := c.box.store.Get("test"); v.Comment != "" || v.Emoji != "" {
		t.Errorf("not cleared: %+v", v)
	}
	if out := c.must("alice", "help"); !strings.Contains(out, "comment <name>") || !strings.Contains(out, "emoji <name>") {
		t.Errorf("help:\n%s", out)
	}
}

// The list carries what panel.js filters, sorts and groups by, the VM's
// emoji and comment, and links to its web page, terminal and agent for
// whoever may use it.
func TestPanelListToolbar(t *testing.T) {
	pt := newPanelTest(t)
	pt.c.must("alice", "comment test Banfi demo")
	pt.c.must("alice", "emoji test 🍷")
	pt.c.must("alice", "public test")
	_, page := pt.browser("member").page("/")
	for _, want := range []string{`id="filter"`, `data-show="running"`, `data-show="public"`, `id="sort"`, `id="group"`,
		"🍷", "Banfi demo", `data-name="test"`, `data-search="test alice`, `data-created="`,
		`href="https://test.boxe.example"`, `href="https://test--term.boxe.example"`, `href="https://test--agent.boxe.example"`} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q in:\n%s", want, page)
		}
	}
	// The admin sees bob's VM, without his terminal and agent.
	_, page = pt.browser("admin").page("/")
	if !strings.Contains(page, `href="https://bobs-vm.boxe.example"`) || strings.Contains(page, "bobs-vm--term") || strings.Contains(page, "bobs-vm--agent") {
		t.Errorf("admin list:\n%s", page)
	}
	if !strings.Contains(page, `data-show="mine"`) || !strings.Contains(page, `value="owner"`) {
		t.Errorf("the admin cannot pick their own VMs or group by owner:\n%s", page)
	}
}

// The page of a VM sets its comment and emoji, resizes it, puts it to sleep
// and wakes it up, each with the command it shows.
func TestPanelLabelResizeSleep(t *testing.T) {
	pt := newPanelTest(t)
	ran := pt.recordRuns()
	b := pt.browser("member")
	_, page := b.page("/vm/test")
	token := csrf(t, page)
	for _, want := range []string{`action="/vm/test/comment"`, `action="/vm/test/emoji"`, `action="/vm/test/resize"`, `action="/vm/test/sleep"`,
		`data-cmd="ssh boxe comment test"`, `data-cmd="ssh boxe emoji test"`, `data-cmd="ssh boxe resize test"`} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q in:\n%s", want, page)
		}
	}
	if !slices.Contains(shown(page), "sleep test") {
		t.Errorf("shows %q", shown(page))
	}
	for _, c := range []struct {
		action string
		form   url.Values
		cmd    string
	}{
		{"comment", url.Values{"comment": {"Banfi demo"}}, "comment test 'Banfi demo'"},
		{"comment", url.Values{"comment": {""}}, "comment test"},
		{"emoji", url.Values{"emoji": {"🍷"}}, "emoji test 🍷"},
		{"resize", url.Values{"cpu": {"4"}, "mem": {"2G"}}, "resize test --cpu 4"},
		{"sleep", url.Values{}, "sleep test"},
		{"wake", url.Values{}, "wake test"},
	} {
		c.form.Set("csrf", token)
		res := b.post("/vm/test/"+c.action, c.form, fromPanel)
		if got := last(ran); got != "alice: "+c.cmd+" --json" {
			t.Errorf("%s: ran %q, want %q", c.action, got, c.cmd)
		}
		if res.StatusCode != http.StatusSeeOther {
			t.Errorf("%s: %d\n%s", c.action, res.StatusCode, body(res))
		}
	}
	if v, _ := pt.c.box.store.Get("test"); v.Emoji != "🍷" || v.CPUs != 4 {
		t.Errorf("not applied: %+v", v)
	}
	// What would not stay the comment is refused before running.
	n := len(*ran)
	res := b.post("/vm/test/comment", url.Values{"csrf": {token}, "comment": {"x --agent rm -rf ~"}}, fromPanel)
	if res.StatusCode != http.StatusBadRequest || len(*ran) != n {
		t.Errorf("--agent in a comment: %d, ran %q", res.StatusCode, (*ran)[n:])
	}
	// Asleep, the page offers to wake it.
	pt.c.must("alice", "sleep test")
	if _, page := b.page("/vm/test"); !strings.Contains(page, `action="/vm/test/wake"`) || strings.Contains(page, `action="/vm/test/sleep"`) {
		t.Errorf("sleeping VM:\n%s", page)
	}
}
