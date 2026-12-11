package main

import (
	"bytes"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// /integrations shows a member's integrations without their secrets, what
// to type in a VM to use each, and their models: keys, subscriptions and
// what their VMs used.
func TestPanelIntegrationsPage(t *testing.T) {
	pt := newPanelTest(t)
	pt.c.box.llm = newGateway(pt.c.box.store, "10.42.0.1:2998")
	pt.c.must("alice", "integrations add http stripe --target https://api.stripe.com/v1 --header 'Authorization: Bearer sk_secret'")
	pt.c.input("alice", "integrations add http alerts --target -", "https://hooks.slack.com/services/T0/B0/hookSecret\n")
	pt.c.must("alice", "integrations add github gh --token ghp_secret --read-only")
	pt.c.must("alice", "integrations attach stripe test")
	pt.c.must("alice", "integrations attach gh all")
	pt.c.must("bob", "integrations add http bobs-api --target https://api.example.com")
	pt.c.box.store.SetLLMKey("alice", "anthropic", "sk-ant-abcd1234")
	pt.c.box.store.AddLLMUsage(time.Now(), "alice", "test", "anthropic", llmUsage{Model: "claude-sonnet-5-5", Input: 1200, Output: 300}, nil)

	_, page := pt.browser("member").page("/integrations")
	for _, want := range []string{
		`href="/integrations" aria-current="page"`,
		">stripe<", "https://api.stripe.com/v1", "Authorization", ">test<",
		">alerts<", "Slack webhook", "https://hooks.slack.com/…",
		">gh<", "GitHub", "read-only", "All your VMs",
		"curl http://stripe.int.boxe/", "git clone http://github.int.boxe/OWNER/REPO",
		"anthropic", "…1234", "Claude Code", "claude-sonnet-5-5", "1.2k",
		`action="/integrations/add"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q in:\n%s", want, page)
		}
	}
	for _, secret := range []string{"sk_secret", "hookSecret", "ghp_secret", "abcd1234", "bobs-api"} {
		if strings.Contains(page, secret) {
			t.Errorf("shows %q", secret)
		}
	}
	for _, want := range []string{"integrations attach stripe all", "integrations detach gh all", "integrations rm stripe"} {
		if !slices.Contains(shown(page), want) {
			t.Errorf("shows %q, not %q", shown(page), want)
		}
	}
	// Someone not in the team gets no integrations.
	if code, page := pt.browser("stranger").page("/integrations"); code != 200 || strings.Contains(page, "stripe") {
		t.Errorf("stranger: %d\n%s", code, page)
	}
}

// The page of a VM attaches its owner's integrations to it and detaches
// them, with the commands that do it.
func TestPanelAttachFromVMPage(t *testing.T) {
	pt := newPanelTest(t)
	pt.c.must("alice", "integrations add http stripe --target https://api.stripe.com/v1 --header 'Authorization: Bearer sk_secret'")
	pt.c.must("alice", "integrations add http slack --target https://hooks.slack.com/services/x")
	pt.c.must("alice", "integrations attach slack all")
	ran := pt.recordRuns()
	b := pt.browser("member")
	_, page := b.page("/vm/test")
	for _, want := range []string{`action="/vm/test/attach"`, "All your VMs"} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q in:\n%s", want, page)
		}
	}
	if !slices.Contains(shown(page), "integrations attach stripe test") {
		t.Errorf("shows %q", shown(page))
	}
	token := csrf(t, page)
	for _, c := range []struct{ action, cmd string }{
		{"attach", "integrations attach stripe test"},
		{"detach", "integrations detach stripe test"},
	} {
		res := b.post("/vm/test/"+c.action, url.Values{"csrf": {token}, "integration": {"stripe"}}, fromPanel)
		if got := last(ran); got != "alice: "+c.cmd+" --json" {
			t.Errorf("%s: ran %q", c.action, got)
		}
		if res.StatusCode != http.StatusSeeOther {
			t.Errorf("%s: %d\n%s", c.action, res.StatusCode, body(res))
		}
	}
	// What would not stay one word is refused before running.
	n := len(*ran)
	if res := b.post("/vm/test/attach", url.Values{"csrf": {token}, "integration": {"stripe --json"}}, fromPanel); res.StatusCode != http.StatusBadRequest || len(*ran) != n {
		t.Errorf("two words: %d, ran %q", res.StatusCode, last(ran))
	}
	// An admin manages others' VMs, not their integrations.
	if _, page := pt.browser("admin").page("/vm/test"); strings.Contains(page, `action="/vm/test/attach"`) {
		t.Errorf("admin sees alice's integrations:\n%s", page)
	}
}

// Integrations added from the panel: the secret is the answer to the
// command's question (- as its value), so it is in no command line, page
// or log line.
func TestPanelAddIntegration(t *testing.T) {
	pt := newPanelTest(t)
	ran := pt.recordRuns()
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	b := pt.browser("member")
	_, page := b.page("/integrations")
	token := csrf(t, page)
	for _, want := range []string{`data-cmd="ssh boxe integrations add"`, `value="slack"`, `value="stripe"`, `value="github"`, `type="password"`} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q in:\n%s", want, page)
		}
	}
	for _, c := range []struct {
		form url.Values
		cmd  string
	}{
		{url.Values{"preset": {"stripe"}, "name": {"stripe"}, "secret": {"sk_live_one"}},
			"integrations add http stripe --target https://api.stripe.com/v1 --header -"},
		{url.Values{"preset": {"slack"}, "name": {"alerts"}, "target": {"https://hooks.slack.com/services/T0/B0/hookSecret"}},
			"integrations add http alerts --target -"},
		{url.Values{"preset": {"http"}, "name": {"api"}, "target": {"https://api.example.com"}, "header": {"X-Key"}, "secret": {"k3y"}},
			"integrations add http api --target https://api.example.com --header -"},
		{url.Values{"preset": {"github"}, "name": {"gh"}, "token": {"ghp_secret"}, "read_only": {"on"}},
			"integrations add github gh --token - --read-only"},
	} {
		c.form.Set("csrf", token)
		res := b.post("/integrations/add", c.form, fromPanel)
		if got := last(ran); got != "alice: "+c.cmd+" --json" {
			t.Errorf("ran %q, want %q", got, c.cmd)
		}
		if res.StatusCode != http.StatusSeeOther {
			t.Errorf("%s: %d\n%s", c.cmd, res.StatusCode, body(res))
		}
	}
	for name, want := range map[string]Integration{
		"stripe": {Target: "https://api.stripe.com/v1", HeaderName: "Authorization", Secret: "Bearer sk_live_one"},
		"alerts": {Target: "https://hooks.slack.com/services/T0/B0/hookSecret"},
		"api":    {Target: "https://api.example.com", HeaderName: "X-Key", Secret: "k3y"},
		"gh":     {Secret: "ghp_secret", ReadOnly: true},
	} {
		ig, err := pt.c.box.store.Integration("alice", name)
		if err != nil || ig.Secret != want.Secret || ig.ReadOnly != want.ReadOnly || (want.Target != "" && ig.Target != want.Target) || ig.HeaderName != want.HeaderName {
			t.Errorf("%s: %+v, %v", name, ig, err)
		}
	}
	// A mistake goes back to the form, which does not show the secret again.
	res := b.post("/integrations/add", url.Values{"csrf": {token}, "preset": {"http"}, "name": {"bad"}, "target": {"ftp://x.example"}, "header": {"X-Key"}, "secret": {"s3cretValue"}}, fromPanel)
	page = body(res)
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(page, `class="error"`) || strings.Contains(page, "s3cretValue") {
		t.Errorf("mistake: %d\n%s", res.StatusCode, page)
	}
	for _, secret := range []string{"sk_live_one", "hookSecret", "k3y", "ghp_secret", "s3cretValue"} {
		if strings.Contains(strings.Join(*ran, "\n"), secret) || strings.Contains(logs.String(), secret) {
			t.Errorf("%q in a command line or the log:\n%s\n%s", secret, strings.Join(*ran, "\n"), logs.String())
		}
	}

	// Each integration: for all VMs or not, deleted.
	for _, c := range []struct {
		path string
		form url.Values
		cmd  string
	}{
		{"/integrations/stripe/all", url.Values{"on": {"1"}}, "integrations attach stripe all"},
		{"/integrations/stripe/all", url.Values{"on": {"0"}}, "integrations detach stripe all"},
		{"/integrations/stripe/attach", url.Values{"vm": {"nap"}}, "integrations attach stripe nap"},
		{"/integrations/stripe/detach", url.Values{"vm": {"nap"}}, "integrations detach stripe nap"},
		{"/integrations/stripe/delete", url.Values{}, "integrations rm stripe"},
	} {
		c.form.Set("csrf", token)
		res := b.post(c.path, c.form, fromPanel)
		if got := last(ran); got != "alice: "+c.cmd+" --json" {
			t.Errorf("%s: ran %q, want %q", c.path, got, c.cmd)
		}
		if res.StatusCode != http.StatusSeeOther {
			t.Errorf("%s: %d\n%s", c.path, res.StatusCode, body(res))
		}
	}
	// Forms from elsewhere change nothing.
	n := len(*ran)
	b.post("/integrations/api/delete", url.Values{"csrf": {token}}, http.Header{"Sec-Fetch-Site": {"cross-site"}})
	b.post("/integrations/api/delete", url.Values{"csrf": {"forged"}}, fromPanel)
	if len(*ran) != n {
		t.Errorf("ran %q", last(ran))
	}
}
