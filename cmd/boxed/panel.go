package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// The panel on https://<domain>: each member's VMs, all of them for an
// admin, which they can restart and delete; members make new VMs and copy
// theirs. Every action shows the command that does it over SSH, and runs
// exactly that command: the panel can do nothing ssh boxe cannot.
// Pages are server-rendered; panel.js only adds the copy buttons, keeps the
// commands of forms up to date, and refreshes the data-live parts of a page
// by reading the same page again, so it sees what the page would show. VM pages are on the same site and
// untrusted, hence the headers in panelHeaders, no state change on a GET, and
// the origin check and the session's token on every form (act).

//go:embed panel
var panelFiles embed.FS

var panelPages = func() map[string]*template.Template {
	funcs := template.FuncMap{
		"size":   size,
		"tokens": tokens,
		// cost is what a VM's use of a model cost, as llm usage says it.
		"cost": func(u llmUsageJSON) string {
			switch {
			case isPlan(u.Provider):
				return "subscription"
			case u.CostUSD == nil:
				return "?"
			}
			return fmt.Sprintf("$%.2f", *u.CostUSD)
		},
		"list": func(s ...string) []string { return s },
		"pct": func(p float64) string {
			if p <= 0 {
				return "-"
			}
			return fmt.Sprintf("%.0f%%", p)
		},
		"when": func(rfc3339 string) string {
			t, err := time.Parse(time.RFC3339, rfc3339)
			if err != nil {
				return "-"
			}
			return t.Local().Format("2006-01-02 15:04")
		},
		// static is the address of a file in panel/static, which changes
		// with the file: browsers keep them for an hour.
		"static": func(name string) string {
			b, err := panelFiles.ReadFile("panel/static/" + name)
			if err != nil {
				panic(err)
			}
			h := sha256.Sum256(b)
			return fmt.Sprintf("/static/%s?v=%x", name, h[:5])
		},
	}
	layout := template.Must(template.New("").Funcs(funcs).ParseFS(panelFiles, "panel/layout.html"))
	pages := map[string]*template.Template{}
	for _, name := range []string{"vms", "vm", "console", "new", "me", "host", "message", "integrations"} {
		pages[name] = template.Must(template.Must(layout.Clone()).ParseFS(panelFiles, "panel/"+name+".html"))
	}
	return pages
}()

var panelStatic = func() http.Handler {
	sub, _ := fs.Sub(panelFiles, "panel")
	return http.FileServerFS(sub)
}()

// panel serves the panel on w's domain with the VMs of this box.
func (b *Box) panel(w *Web) {
	w.memberOf = b.keys.Member
	w.vms = func(owner string) ([]vmJSON, error) {
		_, list, err := b.list(owner, time.Now())
		return list, err
	}
	w.keysOf = b.keys.AuthorizedKeys
	w.run = func(user, line string, answers ...string) ([]byte, error) {
		// The answers to the command's questions, in turn: its secrets.
		ask := func(prompt string) (string, error) {
			if len(answers) == 0 {
				return noInput(prompt)
			}
			a := answers[0]
			answers = answers[1:]
			return a, nil
		}
		var out bytes.Buffer
		err := b.run(&out, ask, user, line, "")
		return out.Bytes(), err
	}
	w.host = b.hostInfo
	w.integrations = func(user string) ([]integrationJSON, error) {
		list, err := b.store.Integrations(user)
		js := []integrationJSON{}
		for _, ig := range list {
			js = append(js, b.integrationJSON(ig))
		}
		return js, err
	}
	w.samples = b.store.Samples
	w.images = b.hv.Images
	w.console = func(name string) (string, error) {
		v, err := b.store.Get(name)
		if err != nil {
			return "", err
		}
		return b.hv.Console(v, consoleLines)
	}
	w.sshName = b.name
}

// panelPage is what a page of the panel shows.
type panelPage struct {
	Title   string
	Nav     string // the current section: vms, integrations, host or me
	Email   string // who is logged in; "" on pages without a session
	User    string // their GitHub user; "" if not linked
	Admin   bool
	SSH     string // what members ssh to
	Domain  string
	VMs     []vmJSON
	Rows    []vmRow // VMs as the list shows them
	Mixed   bool    // the list has VMs of others: it offers to show only theirs
	VM      vmJSON
	Links   []panelLink // of VM
	Manage  bool        // they may restart and delete VM
	CSRF    string      // the token of the session, for forms
	Error   string      // what went wrong with the last form
	Host    hostInfo    // for an admin
	Usage   usage       // of VM
	Owns    bool        // VM is theirs
	Form    newVM       // as typed in the form of a new VM
	Default newVM       // what a new VM is without options
	Images  []image     // to make it from
	CPUs    []string    // to resize VM to
	Mems    []string
	Sleep   bool              // they may put VM to sleep (it is theirs and awake)
	Wake    bool              // or wake it up
	Emojis  []string          // to pick from
	Cmds    map[string]string // the command of each action, after ssh boxe
	Console string            // what VM printed lately
	Keys    []string
	Message string
	Logout  bool      // the message offers to log out
	Action  panelLink // or this

	Integrations   []igRow         // of the member
	VMIntegrations []vmIntegration // the member's, on the page of their VM
	LLM            []llmRow        // their keys and subscriptions; nil: no gateway
	LLMUsage       []llmUsageJSON  // of the last 30 days
	LLMTotal       string
	Presets        []preset // to add an integration from
	Add            addForm  // as typed in the form of a new integration
}

type panelLink struct{ Label, URL string }

// vmRow is a VM in the list, with the addresses of its terminal and agent
// if the member may use it.
type vmRow struct {
	vmJSON
	Mine        bool
	Term, Agent string
	Search      string // what the filter looks in
}

// cpuChoices and memChoices are the sizes the panel offers.
var cpuChoices, memChoices = []string{"1", "2", "4", "8"}, []string{"1G", "2G", "4G", "8G"}

// emojiChoices are offered on the page of a VM; any other can be typed.
var emojiChoices = []string{"🧪", "🚀", "🛠️", "📊", "📝", "🌐", "🤖", "🎨", "🍷", "☁️", "🔥", "🐛", "📦", "🔒", "⭐", "🧭"}

// newVM is the form of a new VM; a copy has only the name.
type newVM struct{ Name, Image, CPU, Mem string }

// defaultVM is a new VM without options, as parseVMFlags makes it.
var defaultVM = newVM{CPU: "2", Mem: "2G"}

// newCommand is the command that makes n; defaultImage is the image new
// VMs start from without --image. Options at their default are left out.
func newCommand(n newVM, defaultImage string) []string {
	words := []string{"new"}
	if n.Name != "" {
		words = append(words, n.Name)
	}
	for _, o := range []struct{ flag, value, def string }{
		{"--image", n.Image, defaultImage}, {"--cpu", n.CPU, defaultVM.CPU}, {"--mem", n.Mem, defaultVM.Mem}} {
		if o.value != "" && o.value != o.def {
			words = append(words, o.flag, o.value)
		}
	}
	return words
}

// copyCommand is the command that copies the VM src, to name if given.
func copyCommand(src, name string) []string {
	if name == "" {
		return []string{"cp", src}
	}
	return []string{"cp", src, name}
}

// safeWord needs no quotes: these ASCII characters, and emoji (symbols,
// their modifiers and joiners) outside ASCII, which shells read as text;
// ASCII symbols such as ` and ^ get quotes.
func safeWord(w string) bool {
	for _, r := range w {
		switch {
		case r < 0x80 && !strings.ContainsRune(safeASCII, r):
			return false
		case r >= 0x80 && r != 0x200D && !unicode.In(r, unicode.So, unicode.Sk, unicode.Mn):
			return false
		}
	}
	return w != ""
}

const safeASCII = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._/:=@%+-"

// cmdLine writes words as a command line, quoted as a shell wants them
// (panel.js does the same).
func cmdLine(words []string) string {
	var q []string
	for _, w := range words {
		if !safeWord(w) {
			w = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
		}
		q = append(q, w)
	}
	return strings.Join(q, " ")
}

// oneWord refuses what would not stay one word of the command line, even
// quoted: run reads --agent before it reads quotes, and --json anywhere.
func oneWord(field, value string) error {
	if strings.ContainsFunc(value, unicode.IsSpace) || strings.HasPrefix(value, "--") {
		return fmt.Errorf("invalid %s %q", field, value)
	}
	return nil
}

// panelHeaders keep the browser from framing the panel, sending its forms
// elsewhere, running anything but its own files, or guessing types.
func panelHeaders(h http.Header, static bool) {
	csp := "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"
	if static {
		csp += "; style-src 'self' 'unsafe-inline'" // the favicon picks its color for dark mode
	}
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	if !static {
		h.Set("Cache-Control", "no-store")
	}
}

func (w *Web) render(rw http.ResponseWriter, status int, name string, p panelPage) {
	p.SSH, p.Domain = w.sshName, w.cfg.Domain
	if p.SSH == "" {
		p.SSH = "boxe"
	}
	panelHeaders(rw.Header(), false)
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.WriteHeader(status)
	if err := panelPages[name].ExecuteTemplate(rw, "layout", p); err != nil {
		log.Printf("web: panel %s: %v", name, err)
	}
}

// message is a page with only a sentence (and a log out button).
func (w *Web) message(rw http.ResponseWriter, status int, title, msg string) {
	w.render(rw, status, "message", panelPage{Title: title, Message: msg})
}

// servePanel answers the requests to <domain> that are not the login, the
// logout or /healthz.
func (w *Web) servePanel(rw http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/favicon.ico" {
		r.URL.Path = "/static/favicon-32.png" // asked for by browsers, also mid-login
	}
	if strings.HasPrefix(r.URL.Path, "/static/") {
		panelHeaders(rw.Header(), true)
		rw.Header().Set("Cache-Control", "public, max-age=3600")
		panelStatic.ServeHTTP(rw, r)
		return
	}
	if name, action, ok := panelAction(r.URL.Path); ok && r.Method == http.MethodPost {
		w.act(rw, r, name, action)
		return
	}
	if name, action, ok := integrationAction(r.URL.Path); ok && r.Method == http.MethodPost {
		w.actIntegration(rw, r, name, action)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		rw.Header().Set("Allow", "GET, HEAD")
		w.message(rw, http.StatusMethodNotAllowed, "Not allowed", "This page can only be read.")
		return
	}
	s, ok := w.session(r, w.cfg.Domain)
	if !ok {
		http.Redirect(rw, r, "/__boxe/login?"+url.Values{"r": {"https://" + w.cfg.Domain + r.URL.RequestURI()}}.Encode(), http.StatusFound)
		return
	}
	p := w.page(s)
	switch path := r.URL.Path; {
	case path == "/":
		w.vmList(rw, p)
	case path == "/new":
		w.newPage(rw, http.StatusOK, p, defaultVM)
	case path == "/integrations":
		w.integrationsPage(rw, http.StatusOK, p, addForm{})
	case path == "/me":
		p.Title, p.Nav = "Account", "me"
		if p.User != "" {
			p.Keys = strings.Split(strings.TrimSpace(w.keysOf(p.User)), "\n")
		}
		w.render(rw, http.StatusOK, "me", p)
	case path == "/host" && p.Admin:
		p.Title, p.Nav, p.Host = "Host", "host", w.host()
		w.render(rw, http.StatusOK, "host", p)
	case strings.HasPrefix(path, "/vm/"):
		switch name, sub, _ := strings.Cut(strings.TrimPrefix(path, "/vm/"), "/"); sub {
		case "":
			w.vmDetail(rw, p, name, r.URL.Query().Get("range"))
		case "console":
			w.consolePage(rw, p, name)
		default:
			w.notFound(rw, p)
		}
	default:
		w.notFound(rw, p)
	}
}

func (w *Web) notFound(rw http.ResponseWriter, p panelPage) {
	p.Title, p.Message = "Not found", "There is nothing here."
	w.render(rw, http.StatusNotFound, "message", p)
}

// visible is what p's member may see: their VMs, every VM for an admin,
// none if their email is linked to nobody.
func (w *Web) visible(p panelPage) ([]vmJSON, error) {
	switch {
	case p.User == "":
		return nil, nil
	case p.Admin:
		return w.vms("")
	}
	return w.vms(p.User)
}

func (w *Web) vmList(rw http.ResponseWriter, p panelPage) {
	p.Title, p.Nav = "VMs", "vms"
	vms, err := w.visible(p)
	if err != nil {
		log.Printf("web: panel: %v", err)
		w.message(rw, http.StatusInternalServerError, "Error", "The VMs could not be listed, try again.")
		return
	}
	// An admin's own VMs first, then everyone else's, each by name.
	sort.SliceStable(vms, func(i, j int) bool { return vms[i].Owner == p.User && vms[j].Owner != p.User })
	p.VMs = vms
	host := func(label string) string { return "https://" + label + "." + w.cfg.Domain }
	for _, v := range vms {
		r := vmRow{vmJSON: v, Mine: v.Owner == p.User,
			Search: strings.ToLower(strings.Join([]string{v.Name, v.Owner, v.Image, v.Comment}, " "))}
		if r.Mine || w.usable(v, p.User) {
			r.Term, r.Agent = host(v.Name+"--term"), host(v.Name+"--agent")
		}
		p.Mixed = p.Mixed || !r.Mine
		p.Rows = append(p.Rows, r)
	}
	w.render(rw, http.StatusOK, "vms", p)
}

// page is a page of the panel for the session s.
func (w *Web) page(s claims) panelPage {
	p := panelPage{Email: s.E, CSRF: w.csrfToken(s)}
	p.User, p.Admin = w.memberOf(s.E)
	return p
}

// csrfToken is what the panel's forms carry: bound to the session (the
// email and the login at the IdP), unknown to VM pages, which can send
// forms here with the member's cookie but cannot read the panel.
func (w *Web) csrfToken(s claims) string {
	return base64.RawURLEncoding.EncodeToString(w.mac(fmt.Sprintf("csrf\x00%s\x00%d", s.E, s.A)))
}

// find is the VM name among those p's member may see.
func (w *Web) find(rw http.ResponseWriter, p panelPage, name string) (vmJSON, bool) {
	vms, err := w.visible(p)
	if err != nil {
		log.Printf("web: panel: %v", err)
		w.message(rw, http.StatusInternalServerError, "Error", "The VM could not be read, try again.")
		return vmJSON{}, false
	}
	for _, v := range vms {
		if v.Name == name {
			return v, true
		}
	}
	w.notFound(rw, p)
	return vmJSON{}, false
}

// manages is the VM name if p's member may manage it: theirs, or anyone's
// for an admin. Members with access use a VM, they do not manage it.
func (w *Web) manages(rw http.ResponseWriter, p panelPage, name string) (vmJSON, bool) {
	v, ok := w.find(rw, p, name)
	if ok && v.Owner != p.User && !p.Admin {
		w.notFound(rw, p)
		return vmJSON{}, false
	}
	return v, ok
}

// usable says whether user may use the VM v as a shell: its agent and desktop.
func (w *Web) usable(v vmJSON, user string) bool {
	vm, err := w.store.Get(v.Name)
	return err == nil && w.store.HasAccess(vm, user)
}

func (w *Web) vmDetail(rw http.ResponseWriter, p panelPage, name, rng string) {
	if v, ok := w.find(rw, p, name); ok {
		w.vmPage(rw, http.StatusOK, p, v, rng)
	}
}

// vmPage is the page of v, with its usage over rng (see usageOf).
func (w *Web) vmPage(rw http.ResponseWriter, status int, p panelPage, v vmJSON, rng string) {
	p.Title, p.Nav, p.VM = v.Name, "vms", v
	if _, ok := usageRanges[rng]; !ok {
		rng = "24h"
	}
	now := time.Now()
	samples, err := w.samples(v.Name, now.Add(-usageRanges[rng]))
	if err != nil {
		log.Printf("web: panel: samples of %s: %v", v.Name, err)
	}
	p.Usage = usageOf(v, samples, rng, now)
	host := func(label string) string { return "https://" + label + "." + w.cfg.Domain }
	p.Links = []panelLink{{"Web", host(v.Name)}}
	p.Owns = v.Owner == p.User
	if p.Owns || w.usable(v, p.User) {
		p.Links = append(p.Links, panelLink{"Terminal", host(v.Name + "--term")},
			panelLink{"Agent", host(v.Name + "--agent")}, panelLink{"Desktop", host(v.Name + "--desktop")})
	}
	p.Manage = v.Owner == p.User || p.Admin
	p.Cmds = map[string]string{"cp": cmdLine(copyCommand(v.Name, p.Form.Name)),
		"restart": cmdLine([]string{"restart", v.Name}), "rm": cmdLine([]string{"rm", v.Name}),
		"comment": cmdLine(labelCommand("comment", v.Name, v.Comment)), "emoji": cmdLine(labelCommand("emoji", v.Name, v.Emoji)),
		"resize": cmdLine([]string{"resize", v.Name}), "sleep": cmdLine([]string{"sleep", v.Name}), "wake": cmdLine([]string{"wake", v.Name})}
	p.CPUs, p.Mems, p.Emojis = withChoice(cpuChoices, strconv.Itoa(v.CPUs)), withChoice(memChoices, v.Mem), emojiChoices
	p.Sleep = p.Owns && v.State == "running"
	p.Wake = v.State == "sleeping" && (p.Owns || w.usable(v, p.User))
	if p.Owns {
		p.VMIntegrations = w.vmIntegrations(p.User, v.Name)
	}
	w.render(rw, status, "vm", p)
}

// labelCommand sets the comment or the emoji of the VM name to value; none
// clears it.
func labelCommand(cmd, name, value string) []string {
	if value == "" {
		return []string{cmd, name}
	}
	return []string{cmd, name, value}
}

// resizeCommand gives v cpu and mem, those that change.
func resizeCommand(v vmJSON, cpu, mem string) []string {
	words := []string{"resize", v.Name}
	if cpu != "" && cpu != strconv.Itoa(v.CPUs) {
		words = append(words, "--cpu", cpu)
	}
	if mem != "" && mem != v.Mem {
		words = append(words, "--mem", mem)
	}
	return words
}

// withChoice is choices with current among them.
func withChoice(choices []string, current string) []string {
	if current == "" || slices.Contains(choices, current) {
		return choices
	}
	return append(slices.Clone(choices), current)
}

// consoleLines is how much of a VM's console the panel shows.
const consoleLines = 200

// consolePage shows what the VM name printed lately, to whoever may manage
// it: its owner or an admin, not the members with access.
func (w *Web) consolePage(rw http.ResponseWriter, p panelPage, name string) {
	v, ok := w.manages(rw, p, name)
	if !ok {
		return
	}
	p.Title, p.Nav, p.VM = v.Name+" console", "vms", v
	var err error
	if p.Console, err = w.console(v.Name); err != nil {
		log.Printf("web: panel: console of %s: %v", v.Name, err)
		p.Error = "The console could not be read, try again."
	}
	w.render(rw, http.StatusOK, "console", p)
}

// newPage is the form of a new VM, filled with n.
func (w *Web) newPage(rw http.ResponseWriter, status int, p panelPage, n newVM) {
	p.Title, p.Nav, p.Form, p.Default = "New VM", "vms", n, defaultVM
	if p.User != "" {
		p.Images, p.Default.Image = w.imagesAndDefault()
	}
	p.Cmds = map[string]string{"new": cmdLine(newCommand(n, p.Default.Image))}
	w.render(rw, status, "new", p)
}

// imagesAndDefault are the images new VMs can start from and the name of
// the one they start from without --image.
func (w *Web) imagesAndDefault() ([]image, string) {
	images, err := w.images()
	if err != nil {
		log.Printf("web: panel: images: %v", err) // the form goes on with the default image
	}
	for _, im := range images {
		if im.Default {
			return images, im.Name
		}
	}
	return images, ""
}

// panelAction splits /vm/<name>/<action> and /new, the forms of the panel.
func panelAction(path string) (name, action string, ok bool) {
	if path == "/new" {
		return "", "new", true
	}
	rest, ok := strings.CutPrefix(path, "/vm/")
	name, action, _ = strings.Cut(rest, "/")
	return name, action, ok && slices.Contains([]string{"restart", "delete", "copy", "comment", "emoji", "resize", "sleep", "wake", "attach", "detach"}, action)
}

// checkForm lets a form of the panel through only from the panel itself,
// in the session it was made for: the page, and who sent it.
func (w *Web) checkForm(rw http.ResponseWriter, r *http.Request) (panelPage, string, bool) {
	s, ok := w.session(r, w.cfg.Domain)
	var p panelPage
	if ok {
		p = w.page(s)
	}
	if err := http.NewCrossOriginProtection().Check(r); err != nil {
		p.Title, p.Message = "Not allowed", "This can only be changed from this panel."
		w.render(rw, http.StatusForbidden, "message", p)
		return p, "", false
	}
	if !ok || !hmac.Equal([]byte(r.PostFormValue("csrf")), []byte(p.CSRF)) {
		p.Title, p.Message = "Page expired", "Open the page again and retry."
		w.render(rw, http.StatusForbidden, "message", p)
		return p, "", false
	}
	return p, s.E, true
}

// act runs a form of the panel on a VM the member may manage.
func (w *Web) act(rw http.ResponseWriter, r *http.Request, name, action string) {
	p, email, ok := w.checkForm(rw, r)
	if !ok {
		return
	}
	if action == "new" {
		n := newVM{Name: strings.TrimSpace(r.PostFormValue("name")), Image: r.PostFormValue("image"),
			CPU: r.PostFormValue("cpu"), Mem: r.PostFormValue("mem")}
		_, def := w.imagesAndDefault()
		w.createVM(rw, r, p, email, n, nil, newCommand(n, def))
		return
	}
	// Its owner or an admin; restart and remove check it again, and copy
	// only copies the member's own. Who may use it may wake it, as over SSH.
	var v vmJSON
	if action == "wake" {
		if v, ok = w.find(rw, p, name); ok && v.Owner != p.User && !p.Admin && !w.usable(v, p.User) {
			w.notFound(rw, p)
			ok = false
		}
	} else {
		v, ok = w.manages(rw, p, name)
	}
	if !ok {
		return
	}
	if action == "copy" {
		n := newVM{Name: strings.TrimSpace(r.PostFormValue("name"))}
		w.createVM(rw, r, p, email, n, &v, copyCommand(v.Name, n.Name))
		return
	}
	if action == "delete" && r.PostFormValue("confirm") != v.Name {
		p.Error = "Type " + v.Name + " to delete it."
		w.vmPage(rw, http.StatusBadRequest, p, v, "")
		return
	}
	var words []string
	var err error
	switch action {
	case "comment":
		c := strings.Join(strings.Fields(r.PostFormValue("comment")), " ")
		if slices.ContainsFunc(strings.Fields(c), func(w string) bool { return w == "--agent" || w == "--json" }) {
			err = fmt.Errorf("invalid comment %q", c)
		}
		words = labelCommand("comment", v.Name, c)
	case "emoji":
		e := strings.TrimSpace(r.PostFormValue("emoji"))
		err = oneWord("emoji", e)
		words = labelCommand("emoji", v.Name, e)
	case "resize":
		cpu, mem := r.PostFormValue("cpu"), r.PostFormValue("mem")
		err = errors.Join(oneWord("CPU", cpu), oneWord("RAM", mem))
		// What the page showed: only what the form changed changes, also
		// if the VM changed since.
		was := v
		if n, e := strconv.Atoi(r.PostFormValue("was_cpu")); e == nil {
			was.CPUs = n
		}
		if m := r.PostFormValue("was_mem"); m != "" {
			was.Mem = m
		}
		words = resizeCommand(was, cpu, mem)
	case "attach", "detach":
		ig := r.PostFormValue("integration")
		err = oneWord("integration", ig)
		words = []string{"integrations", action, ig, vmWord(v.Name)}
	default:
		words = []string{map[string]string{"delete": "rm"}[action], v.Name}
		if words[0] == "" {
			words[0] = action
		}
	}
	if err != nil {
		p.Error = sentence(err)
		w.vmPage(rw, http.StatusBadRequest, p, v, "")
		return
	}
	if _, err := w.run(p.User, cmdLine(words)+" --json"); err != nil {
		p.Error = sentence(err)
		w.vmPage(rw, http.StatusBadRequest, p, v, "")
		return
	}
	log.Printf("web: %s (%s): %s %s", email, p.User, action, v.Name)
	if action == "delete" {
		p.Title, p.Message = "Deleted", v.Name+" is deleted."
		w.render(rw, http.StatusOK, "message", p)
		return
	}
	to := "/vm/" + v.Name
	if action == "attach" || action == "detach" {
		to += "#integrations"
	}
	http.Redirect(rw, r, to, http.StatusSeeOther)
}

// createVM makes n for p's member, or a copy of src, with the command
// words, and goes to it; mistakes go back to the form.
func (w *Web) createVM(rw http.ResponseWriter, r *http.Request, p panelPage, email string, n newVM, src *vmJSON, words []string) {
	if p.User == "" {
		p.Title, p.Message = "Not allowed", "Ask an admin to add you to the team."
		w.render(rw, http.StatusForbidden, "message", p)
		return
	}
	did := "new"
	if src != nil {
		did = "copy " + src.Name + " to"
	}
	var j vmJSON
	err := errors.Join(oneWord("name", n.Name), oneWord("image", n.Image), oneWord("CPU", n.CPU), oneWord("RAM", n.Mem))
	if err == nil {
		var out []byte
		out, err = w.run(p.User, cmdLine(words)+" --json")
		json.Unmarshal(out, &j)
	}
	if err != nil {
		p.Error = sentence(err)
		p.Form = n
		if src != nil {
			w.vmPage(rw, http.StatusBadRequest, p, *src, "")
		} else {
			w.newPage(rw, http.StatusBadRequest, p, n)
		}
		return
	}
	log.Printf("web: %s (%s): %s %s", email, p.User, did, j.Name)
	http.Redirect(rw, r, "/vm/"+j.Name, http.StatusSeeOther)
}

// sentence is err for the panel: as ssh boxe says it, as a sentence.
func sentence(err error) string {
	msg := err.Error()
	return strings.ToUpper(msg[:1]) + msg[1:] + "."
}
