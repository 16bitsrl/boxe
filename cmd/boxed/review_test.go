package main

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// Commands the panel shows are pasted into shells: an emoji stays as it
// is, anything a shell reads (backticks, carets, dollars) gets quotes.
func TestCmdLineQuotesWhatShellsRead(t *testing.T) {
	for in, want := range map[string]string{
		"🍷": "🍷", "🛠️": "🛠️", "👍🏽": "👍🏽", "👩‍💻": "👩‍💻", "ok-1.2": "ok-1.2",
		"`id`": "'`id`'", "a^b": "'a^b'", "$(id)": "'$(id)'", "x;y": "'x;y'", "´": "´",
	} {
		if got := cmdLine([]string{in}); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}

var copyButton = regexp.MustCompile(`<button[^>]*class="copy[^>]*>`)

// A Copy button in a form copies, it does not send the form.
func TestCopyButtonsDoNotSubmit(t *testing.T) {
	pt := newPanelTest(t)
	pt.c.must("alice", "integrations add http stripe --target https://api.stripe.com/v1 --header 'Authorization: Bearer x'")
	b := pt.browser("member")
	for _, path := range []string{"/", "/new", "/vm/test", "/integrations", "/me"} {
		_, page := b.page(path)
		for _, button := range copyButton.FindAllString(page, -1) {
			if !strings.Contains(button, `type="button"`) {
				t.Errorf("%s: %s", path, button)
			}
		}
	}
}

// A VM named all is that VM, not every VM.
func TestPanelAttachToAVMNamedAll(t *testing.T) {
	pt := newPanelTest(t)
	pt.c.must("alice", "new all")
	pt.c.must("alice", "integrations add http stripe --target https://api.stripe.com/v1 --header 'Authorization: Bearer x'")
	ran := pt.recordRuns()
	b := pt.browser("member")
	_, page := b.page("/vm/all")
	token := csrf(t, page)
	b.post("/vm/all/attach", url.Values{"csrf": {token}, "integration": {"stripe"}}, fromPanel)
	if got := last(ran); got != "alice: integrations attach stripe vm:all --json" {
		t.Errorf("vm page ran %q", got)
	}
	b.post("/integrations/stripe/detach", url.Values{"csrf": {token}, "vm": {"all"}}, fromPanel)
	if got := last(ran); got != "alice: integrations detach stripe vm:all --json" {
		t.Errorf("integrations page ran %q", got)
	}
	if ig, _ := pt.c.box.store.Integration("alice", "stripe"); ig.All {
		t.Error("attached to every VM")
	}
}

// What goes back to the form after a mistake: never a secret, and the
// choices as they were.
func TestPanelAddIntegrationMistakes(t *testing.T) {
	pt := newPanelTest(t)
	pt.c.must("alice", "integrations add github gh --token ghp_one")
	b := pt.browser("member")
	_, page := b.page("/integrations")
	token := csrf(t, page)
	res := b.post("/integrations/add", url.Values{"csrf": {token}, "preset": {"slack"}, "name": {"a b"},
		"target": {"https://hooks.slack.com/services/T/B/hookSecret"}}, fromPanel)
	if page := body(res); res.StatusCode != http.StatusBadRequest || strings.Contains(page, "hookSecret") {
		t.Errorf("webhook: %d\n%s", res.StatusCode, page)
	}
	// "-" is no URL: it would take the key's place as the answer.
	res = b.post("/integrations/add", url.Values{"csrf": {token}, "preset": {"http"}, "name": {"api"}, "target": {"-"}, "header": {"X-Key"}, "secret": {"k3y"}}, fromPanel)
	if page := body(res); res.StatusCode != http.StatusBadRequest || strings.Contains(page, "k3y") {
		t.Errorf("target -: %d\n%s", res.StatusCode, page)
	}
	if _, err := pt.c.box.store.Integration("alice", "api"); err != errNotFound {
		t.Errorf("api added: %v", err)
	}
	res = b.post("/integrations/add", url.Values{"csrf": {token}, "preset": {"github"}, "name": {"gh"}, "token": {"ghp_two"}, "read_only": {"on"}}, fromPanel)
	if page := body(res); res.StatusCode != http.StatusBadRequest || !strings.Contains(page, `name="read_only" checked`) {
		t.Errorf("read only lost: %d\n%s", res.StatusCode, page)
	}
}

// A resize changes only what the form changed, even if the VM changed
// since the page was opened.
func TestPanelResizeFromAStalePage(t *testing.T) {
	pt := newPanelTest(t)
	ran := pt.recordRuns()
	b := pt.browser("member")
	_, page := b.page("/vm/test")
	token := csrf(t, page)
	pt.c.must("alice", "resize test --mem 4G")
	b.post("/vm/test/resize", url.Values{"csrf": {token}, "cpu": {"4"}, "mem": {"2G"}, "was_cpu": {"2"}, "was_mem": {"2G"}}, fromPanel)
	if got := last(ran); got != "alice: resize test --cpu 4 --json" {
		t.Errorf("ran %q", got)
	}
	if v, _ := pt.c.box.store.Get("test"); v.Mem != "4G" {
		t.Errorf("RAM %s", v.Mem)
	}
}

// Who may use a VM may wake it from the panel, as over SSH.
func TestPanelWakeASharedVM(t *testing.T) {
	pt := newPanelTest(t)
	pt.c.must("alice", "access nap add bob")
	pt.c.must("alice", "sleep nap")
	ran := pt.recordRuns()
	b := pt.browser("bob")
	_, page := b.page("/vm/nap")
	if !strings.Contains(page, `action="/vm/nap/wake"`) || strings.Contains(page, `action="/vm/nap/restart"`) {
		t.Fatalf("bob's page:\n%s", page)
	}
	res := b.post("/vm/nap/wake", url.Values{"csrf": {csrf(t, page)}}, fromPanel)
	if got := last(ran); res.StatusCode != http.StatusSeeOther || got != "bob: wake nap --json" {
		t.Errorf("%d, ran %q", res.StatusCode, got)
	}
	// Restart stays for who manages it.
	if res := b.post("/vm/nap/restart", url.Values{"csrf": {csrf(t, page)}}, fromPanel); res.StatusCode != http.StatusNotFound {
		t.Errorf("restart: %d", res.StatusCode)
	}
}

// A flag typed in a field is refused, not read as a flag.
func TestPanelRefusesFlagsInFields(t *testing.T) {
	pt := newPanelTest(t)
	pt.c.must("alice", "emoji test 🍷")
	ran := pt.recordRuns()
	b := pt.browser("member")
	_, page := b.page("/vm/test")
	n := len(*ran)
	res := b.post("/vm/test/emoji", url.Values{"csrf": {csrf(t, page)}, "emoji": {"--json"}}, fromPanel)
	if res.StatusCode != http.StatusBadRequest || len(*ran) != n {
		t.Errorf("%d, ran %q", res.StatusCode, last(ran))
	}
	if v, _ := pt.c.box.store.Get("test"); v.Emoji != "🍷" {
		t.Errorf("emoji %q", v.Emoji)
	}
}
