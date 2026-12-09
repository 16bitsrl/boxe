package main

import (
	"net/http"
	"strings"
	"testing"
)

// `ssh boxe public <vm> [port]` opens that port of the VM to anyone, at its
// usual address; `private` closes it again. One port per VM, set by its
// owner or an admin; ls says which.
func TestPublicCommand(t *testing.T) {
	c := newCLI(t, "alice", "bob", "dave")
	c.box.keys.mu.Lock()
	c.box.keys.admins = map[string]bool{"dave": true}
	c.box.keys.users = []string{"alice", "bob", "dave"}
	c.box.keys.mu.Unlock()
	c.must("alice", "new test")

	out := c.must("alice", "public test")
	if !strings.Contains(out, "https://test.boxe.example.com") || !strings.Contains(out, "private test") {
		t.Errorf("public: %q", out)
	}
	if v, _ := c.box.store.Get("test"); v.PublicPort != vmWebPort {
		t.Errorf("public port %d, want %d", v.PublicPort, vmWebPort)
	}
	if out := c.must("alice", "ls"); !strings.Contains(out, "PUBLIC") || !strings.Contains(out, "8000") {
		t.Errorf("ls does not say it is public:\n%s", out)
	}
	var j struct {
		Name string `json:"name"`
		Port int    `json:"port"`
		URL  string `json:"url"`
	}
	c.json("alice", "public test 3000 --json", &j)
	if j.Name != "test" || j.Port != 3000 || j.URL != "https://test--3000.boxe.example.com" {
		t.Errorf("public --json: %+v", j)
	}
	var list []vmJSON
	c.json("alice", "ls --json", &list)
	if len(list) != 1 || list[0].Public != "https://test--3000.boxe.example.com" {
		t.Errorf("ls --json: %+v", list)
	}
	for _, bad := range []string{"public test 80", "public test agent", "public test 2999", "public", "private", "private test 8000"} {
		if _, _, ok := c.run("alice", bad); ok {
			t.Errorf("%s succeeded", bad)
		}
	}
	if _, errOut, ok := c.run("bob", "public test"); ok || !strings.Contains(errOut, "no VM named test") {
		t.Errorf("bob made alice's VM public: %q", errOut)
	}
	if _, errOut, ok := c.run("bob", "private test"); ok || !strings.Contains(errOut, "no VM named test") {
		t.Errorf("bob made alice's VM private: %q", errOut)
	}
	// Access to the VM is not enough: managing it stays the owner's.
	c.must("alice", "access test add bob")
	if _, _, ok := c.run("bob", "public test"); ok {
		t.Error("a member with access made the VM public")
	}

	if out := c.must("alice", "private test"); !strings.Contains(out, "test") {
		t.Errorf("private: %q", out)
	}
	if v, _ := c.box.store.Get("test"); v.PublicPort != 0 {
		t.Errorf("still public on %d", v.PublicPort)
	}
	list = nil
	c.json("alice", "ls --json", &list)
	if list[0].Public != "" {
		t.Errorf("ls --json after private: %+v", list[0])
	}

	// An admin may, for anyone's VM.
	if out := c.must("dave", "public test"); !strings.Contains(out, "alice's") {
		t.Errorf("admin's public: %q", out)
	}
	c.must("dave", "private test")

	// A new VM with the name of a public one is not public.
	c.must("alice", "public test")
	c.must("alice", "rm test")
	c.must("alice", "new test")
	if v, _ := c.box.store.Get("test"); v.PublicPort != 0 {
		t.Error("a new VM inherited the public port")
	}
	// Nor is a copy.
	c.must("alice", "public test")
	c.must("alice", "cp test copy")
	if v, _ := c.box.store.Get("copy"); v.PublicPort != 0 {
		t.Error("a copy inherited the public port")
	}
}

// Anyone reaches the public port of a VM without logging in, as nobody:
// no X-Box-Email, even one they send, and no shared caching. Other ports,
// the agent, the desktop and the terminal still want a login.
func TestWebPublicPort(t *testing.T) {
	wt := newWebTest(t)
	v, _ := wt.web.store.Get("test")
	if err := wt.web.store.SetPublic(v.Name, vmWebPort); err != nil {
		t.Fatal(err)
	}
	wt.reply = func(w http.ResponseWriter) { w.Header().Set("Cache-Control", "public, max-age=600") }
	b := wt.browser("outsider")
	for _, path := range []string{"/", "/contatti"} {
		// X_Box_Email too: some servers read it as X-Box-Email.
		res := b.do("https://test.boxe.example"+path, http.Header{"X-Box-Email": {"boss@example.com"},
			"X_Box_Email": {"boss@example.com"}, "X-Box-Whatever": {"x"}})
		if res.StatusCode != 200 || body(res) != "hello from test.boxe.example" {
			t.Fatalf("%s: %d, want 200", path, res.StatusCode)
		}
		if wt.seen.URL.Path != path {
			t.Errorf("the VM got %s", wt.seen.URL.Path)
		}
		for k := range wt.seen.Header {
			if strings.HasPrefix(strings.ToLower(strings.ReplaceAll(k, "_", "-")), "x-box-") {
				t.Errorf("%s reached the VM: %q", k, wt.seen.Header[k])
			}
		}
		if cc := res.Header.Get("Cache-Control"); !strings.Contains(cc, "private") || strings.Contains(cc, "public") {
			t.Errorf("Cache-Control %q", cc)
		}
		// The page may change once the visitor logs in: the browser must
		// not reuse it.
		if v := res.Header.Values("Vary"); !strings.Contains(strings.Join(v, ","), "Cookie") {
			t.Errorf("Vary %q", v)
		}
	}
	// A request that asks for a WebSocket and gets a page stays out of
	// shared caches too.
	wt.web.handOff = true
	res := b.do("https://test.boxe.example/", http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}})
	if cc := res.Header.Get("Cache-Control"); res.StatusCode != 200 || !strings.Contains(cc, "private") || strings.Contains(cc, "public") {
		t.Errorf("upgrade answered with a page: %d, Cache-Control %q", res.StatusCode, cc)
	}
	wt.web.handOff = false
	if wt.idp.authorizes.Load() != 0 {
		t.Error("the visitor was sent to log in")
	}
	for _, other := range []string{"https://other.boxe.example/", "https://test--3000.boxe.example/",
		"https://test--agent.boxe.example/", "https://test--desktop.boxe.example/", "https://test--term.boxe.example/"} {
		if res := b.do(other, nil); res.StatusCode != http.StatusFound || !strings.Contains(res.Header.Get("Location"), "/__boxe/login") {
			t.Errorf("%s of a VM public on 8000: %d, want the login", other, res.StatusCode)
		}
	}

	// Members are nobody too, until they log in on the VM's host, and then
	// keep their identity.
	m := wt.browser("member")
	if res := m.get("https://test.boxe.example/", nil); res.StatusCode != 200 || wt.seen.Header.Get("X-Box-Email") != "" {
		t.Fatalf("member before logging in: %d", res.StatusCode)
	}
	if res := m.get("https://test.boxe.example/__boxe/login", nil); res.StatusCode != 200 || wt.seen.URL.Path != "/" {
		t.Fatalf("member logging in: %d", res.StatusCode)
	}
	if res := m.get("https://test.boxe.example/", nil); res.StatusCode != 200 {
		t.Fatalf("member: %d", res.StatusCode)
	}
	if got := wt.seen.Header.Get("X-Box-Email"); got != "alice@example.com" {
		t.Errorf("member on a public VM: X-Box-Email %q", got)
	}

	// Another port: only that one is public.
	wt.web.store.SetPublic(v.Name, 3000)
	if res := b.do("https://test--3000.boxe.example/", nil); res.StatusCode != 200 {
		t.Errorf("public port 3000: %d", res.StatusCode)
	}
	if res := b.do("https://test.boxe.example/", nil); res.StatusCode != http.StatusFound {
		t.Errorf("port 8000 once 3000 is public: %d, want the login", res.StatusCode)
	}

	wt.web.store.SetPublic(v.Name, 0)
	if res := b.do("https://test--3000.boxe.example/", nil); res.StatusCode != http.StatusFound {
		t.Errorf("after private: %d, want the login", res.StatusCode)
	}
}

// A public VM deleted while a request is on its way, and replaced by one
// with the same name and address, is not reached: even one of the same
// owner, made in the same second.
func TestPublicDoesNotReachAReplacedVM(t *testing.T) {
	wt := newWebTest(t)
	wt.web.store.SetPublic("test", vmWebPort)
	store := wt.web.store
	wt.web.wake = func(VM) error {
		store.Delete("test")
		store.Insert(&VM{Name: "test", Owner: "alice", CPUs: 1, Mem: "1G"})
		return nil
	}
	wt.seen = nil
	res := wt.browser("outsider").do("https://test.boxe.example/", nil)
	if wt.seen != nil {
		t.Fatal("the visitor reached the new VM")
	}
	if res.StatusCode != http.StatusBadGateway && res.StatusCode != http.StatusNotFound {
		t.Errorf("status %d, want 502 or 404", res.StatusCode)
	}
}

// The panel says a VM is public, in the list and in its page.
func TestPanelShowsPublic(t *testing.T) {
	pt := newPanelTest(t)
	pt.c.must("alice", "public test")
	b := pt.browser("member")
	if _, page := b.page("/"); !strings.Contains(page, ">public<") {
		t.Errorf("the list does not say test is public:\n%s", page)
	}
	_, page := b.page("/vm/test")
	if !strings.Contains(page, "open to anyone") || !strings.Contains(page, "private test") {
		t.Errorf("the VM page does not say it is public:\n%s", page)
	}
	if _, page := b.page("/vm/nap"); strings.Contains(page, "open to anyone") {
		t.Errorf("nap is said to be public:\n%s", page)
	}
}

// Only WebSockets are upgraded: after another upgrade (h2c), the requests
// on the connection would reach the VM without boxed seeing their headers,
// X-Box-Email among them.
func TestWebOnlyWebSocketUpgrades(t *testing.T) {
	for _, handOff := range []bool{false, true} {
		wt := newWebTest(t)
		wt.web.handOff = handOff
		wt.web.store.SetPublic("test", vmWebPort)
		wt.seen = nil
		res := wt.browser("outsider").do("https://test.boxe.example/", http.Header{
			"Connection": {"Upgrade, HTTP2-Settings"}, "Upgrade": {"h2c"}, "Http2-Settings": {"AAMAAABkAAQAAP__"}})
		if res.StatusCode != http.StatusBadRequest || wt.seen != nil {
			t.Errorf("h2c (handOff %v): %d, reached the VM: %v", handOff, res.StatusCode, wt.seen != nil)
		}
	}
}
