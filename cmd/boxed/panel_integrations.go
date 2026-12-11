package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// The integrations page of the panel: a member's integrations, which they
// add, attach and delete, and their models (the LLM gateway). As elsewhere
// in the panel, it changes them only with the commands it shows. A
// secret goes in as the answer to the command's question (- as its value):
// never on a command line, so never in a page or a log line.

// preset fills the form of a new integration for a known service.
type preset struct {
	ID, Label  string
	Kind       string // kindHTTP or kindGitHub
	Target     string // the API's URL; "" for a webhook, whose URL is the secret
	Header     string // the header the key goes in
	Prefix     string // before the key in the header, e.g. "Bearer "
	Host       string // how its integrations are recognized
	TargetHint string // the field's example
	SecretHint string
	Use        string // a request from a VM; URL stands for the integration's address
	Help       string // where to get the key or the URL
}

// Webhook says whether the URL of p's integrations is their secret.
func (p preset) Webhook() bool { return p.Kind == kindHTTP && p.Target == "" && p.Host != "" }

const jsonPost = `curl -H 'Content-Type: application/json' -d `

var presets = []preset{
	{ID: "http", Label: "HTTP API", Kind: kindHTTP, TargetHint: "https://api.example.com/v1", SecretHint: "Bearer …",
		Use: "curl URL", Help: "Any API: VMs call it without its key, boxe adds the header."},
	{ID: "slack", Label: "Slack webhook", Kind: kindHTTP, Host: "hooks.slack.com", TargetHint: "https://hooks.slack.com/services/…",
		Use: jsonPost + `'{"text":"Hello"}' URL`, Help: "An incoming webhook of a Slack app: its URL posts to one channel."},
	{ID: "discord", Label: "Discord webhook", Kind: kindHTTP, Host: "discord.com", TargetHint: "https://discord.com/api/webhooks/…",
		Use: jsonPost + `'{"content":"Hello"}' URL`, Help: "Channel settings, Integrations, Webhooks: copy its URL."},
	{ID: "basecamp", Label: "Basecamp chatbot", Kind: kindHTTP, Host: "3.basecamp.com", TargetHint: "https://3.basecamp.com/…/lines",
		Use: jsonPost + `'{"content":"Hello"}' URL`, Help: "A chatbot of a Campfire: the URL it posts lines to."},
	{ID: "stripe", Label: "Stripe", Kind: kindHTTP, Target: "https://api.stripe.com/v1", Header: "Authorization", Prefix: "Bearer ",
		Host: "api.stripe.com", SecretHint: "sk_test_…", Use: "curl URLcustomers", Help: "A secret or restricted key, from Developers, API keys."},
	{ID: "resend", Label: "Resend", Kind: kindHTTP, Target: "https://api.resend.com", Header: "Authorization", Prefix: "Bearer ",
		Host: "api.resend.com", SecretHint: "re_…", Use: "curl URLdomains", Help: "An API key, from API Keys."},
	{ID: "gitlab", Label: "GitLab", Kind: kindHTTP, Target: "https://gitlab.com/api/v4", Header: "PRIVATE-TOKEN",
		Host: "gitlab.com", SecretHint: "glpat-…", Use: "curl 'URLprojects?membership=true'", Help: "A personal or project access token."},
	{ID: "github", Label: "GitHub", Kind: kindGitHub, SecretHint: "github_pat_…",
		Use: "git clone URLOWNER/REPO", Help: "A fine-grained personal access token: git and the API, for the repositories it allows."},
}

func presetNamed(id string) (preset, bool) {
	for _, p := range presets {
		if p.ID == id {
			return p, true
		}
	}
	return preset{}, false
}

// presetOf is the preset an integration looks made from, by its target.
func presetOf(j integrationJSON) preset {
	if j.Kind == kindGitHub {
		p, _ := presetNamed("github")
		return p
	}
	if u, err := url.Parse(j.Target); err == nil {
		for _, p := range presets {
			if p.Host != "" && (u.Host == p.Host || (p.ID == "discord" && u.Host == "discordapp.com")) {
				return p
			}
		}
	}
	return presets[0]
}

// addForm is the form of a new integration, as typed: never its secrets.
type addForm struct {
	Preset, Name, Target, Header string
	ReadOnly                     bool
}

// igRow is an integration as the page shows it.
type igRow struct {
	integrationJSON
	Label  string
	Use    string   // what to type in a VM
	Auth   string   // how boxe signs its requests
	Others []string // the member's VMs it is not attached to
	Cmds   map[string]string
}

// llmRow is a key or subscription of the member's.
type llmRow struct {
	Provider, Label, Shown, InVMs string
	Set, Plan                     bool
}

// vmIntegration is an integration of the member's on the page of their VM.
type vmIntegration struct {
	Name, Label   string
	Attached, All bool
	Cmd           string // attach or detach
}

// vmWord is the VM name as integrations attach and detach read it: a VM
// named all is vm:all, all alone means every VM.
func vmWord(name string) string {
	if name == "all" {
		return "vm:all"
	}
	return name
}

// runJSON runs line as user with --json and reads its answer into v.
func (w *Web) runJSON(user, line string, v any) error {
	out, err := w.run(user, line+" --json")
	if err != nil {
		return err
	}
	return json.Unmarshal(out, v)
}

// ownVMs are the names of user's own VMs.
func (w *Web) ownVMs(user string) []string {
	vms, err := w.vms(user)
	if err != nil {
		log.Printf("web: panel: VMs of %s: %v", user, err)
	}
	var names []string
	for _, v := range vms {
		if v.Owner == user {
			names = append(names, v.Name)
		}
	}
	return names
}

func (w *Web) integrationsPage(rw http.ResponseWriter, status int, p panelPage, f addForm) {
	p.Title, p.Nav, p.Presets, p.Add = "Integrations", "integrations", presets, f
	if p.Add.Preset == "" {
		p.Add.Preset = "http"
	}
	if p.User != "" {
		list, err := w.integrations(p.User)
		if err != nil {
			log.Printf("web: panel: integrations of %s: %v", p.User, err)
			p.Error = "The integrations could not be read, try again."
		}
		vms := w.ownVMs(p.User)
		for _, j := range list {
			pr := presetOf(j)
			r := igRow{integrationJSON: j, Label: pr.Label, Use: strings.ReplaceAll(pr.Use, "URL", j.URL), Auth: "none (the URL is the secret)",
				Cmds: map[string]string{"rm": cmdLine([]string{"integrations", "rm", j.Name}),
					"all":    cmdLine([]string{"integrations", "attach", j.Name, "all"}),
					"notall": cmdLine([]string{"integrations", "detach", j.Name, "all"}),
					"attach": cmdLine([]string{"integrations", "attach", j.Name})}}
			switch {
			case j.Kind == kindGitHub && j.ReadOnly:
				r.Auth = "token, read-only"
			case j.Kind == kindGitHub:
				r.Auth = "token"
			case j.Header != "":
				r.Auth = j.Header + " header"
			case !strings.HasSuffix(j.Target, "/…"):
				r.Auth = "none"
			}
			for _, v := range vms {
				if !slices.Contains(j.VMs, v) {
					r.Others = append(r.Others, v)
				}
			}
			p.Integrations = append(p.Integrations, r)
		}
		w.llmSection(&p)
	}
	p.Cmds = map[string]string{"add": cmdLine(addCommand(p.Add))}
	w.render(rw, status, "integrations", p)
}

// llmSection fills p with the member's models, if the gateway is on.
func (w *Web) llmSection(p *panelPage) {
	var keys []struct {
		Provider     string `json:"provider"`
		Subscription bool   `json:"subscription"`
		Set          bool   `json:"set"`
		Key          string `json:"key"`
		BaseURL      string `json:"base_url"`
	}
	if err := w.runJSON(p.User, "llm", &keys); err != nil {
		return // off in this installation
	}
	labels := map[string]string{"anthropic": "Anthropic API", "openai": "OpenAI API", "claude": "Claude subscription", "chatgpt": "ChatGPT subscription"}
	for _, k := range keys {
		r := llmRow{Provider: k.Provider, Label: labels[k.Provider], Set: k.Set, Plan: k.Subscription, Shown: "not set"}
		if r.Label == "" {
			r.Label = k.Provider
		}
		switch {
		case k.Set && k.Key != "" && !k.Subscription:
			r.Shown = "key " + k.Key
		case k.Set:
			r.Shown = "signed in"
		}
		switch k.Provider {
		case "claude":
			r.InVMs = "Claude Code"
		case "chatgpt":
			r.InVMs = "Codex"
		default:
			if p, ok := llmProviderNamed(k.Provider); ok {
				r.InVMs = p.baseEnv + "=" + k.BaseURL
			}
		}
		p.LLM = append(p.LLM, r)
	}
	if err := w.runJSON(p.User, "llm usage", &p.LLMUsage); err != nil {
		log.Printf("web: panel: llm usage of %s: %v", p.User, err)
	}
	total, unknown := 0.0, false
	for _, u := range p.LLMUsage {
		switch {
		case isPlan(u.Provider):
		case u.CostUSD != nil:
			total += *u.CostUSD
		default:
			unknown = true
		}
	}
	p.LLMTotal = fmt.Sprintf("$%.2f", total)
	if unknown {
		p.LLMTotal += " and models whose price boxe does not know"
	}
}

// addCommand is the command that adds the integration of f, with "-" for
// its secrets: the header, or the URL of a webhook.
func addCommand(f addForm) []string {
	pr, ok := presetNamed(f.Preset)
	if !ok {
		pr = presets[0]
	}
	name := f.Name
	if name == "" {
		name = "NAME"
	}
	words := []string{"integrations", "add", pr.Kind, name}
	if pr.Kind == kindGitHub {
		return append(words, "--token", "-")
	}
	target := f.Target
	if target == "" {
		target = pr.Target
	}
	if target == "" {
		target = "URL" // as panel.js shows it until one is typed
	}
	if pr.Header == "" && f.Header == "" {
		return append(words, "--target", "-")
	}
	return append(words, "--target", target, "--header", "-")
}

// addIntegration runs the form of a new integration: the command and the
// answers to its questions.
func (w *Web) addIntegration(r *http.Request) (addForm, []string, []string, error) {
	f := addForm{Preset: r.PostFormValue("preset"), Name: strings.TrimSpace(r.PostFormValue("name")),
		Header: strings.TrimSpace(r.PostFormValue("header")), ReadOnly: r.PostFormValue("read_only") != ""}
	pr, ok := presetNamed(f.Preset)
	if !ok {
		return f, nil, nil, fmt.Errorf("unknown kind of integration %q", f.Preset)
	}
	target := strings.TrimSpace(r.PostFormValue("target"))
	secret := strings.TrimSpace(r.PostFormValue("secret"))
	// A webhook's URL is its secret: it goes in as an answer, and does not
	// go back to the form.
	webhook := pr.Webhook() || (pr.Kind == kindHTTP && secret == "" && f.Header == "" && pr.Header == "")
	if pr.Kind == kindHTTP && !webhook {
		f.Target = target
	}
	if err := oneWord("name", f.Name); err != nil {
		return f, nil, nil, err
	}
	if f.Name == "" {
		return f, nil, nil, fmt.Errorf("give it a name")
	}
	var words, answers []string
	switch {
	case pr.Kind == kindGitHub:
		f.Header = ""
		words = []string{"integrations", "add", kindGitHub, f.Name, "--token", "-"}
		answers = []string{strings.TrimSpace(r.PostFormValue("token"))}
		if f.ReadOnly {
			words = append(words, "--read-only")
		}
	case webhook:
		f.Header = ""
		words = []string{"integrations", "add", kindHTTP, f.Name, "--target", "-"}
		answers = []string{target}
	default:
		if f.Target == "" {
			f.Target = pr.Target
		}
		if f.Header == "" {
			f.Header = pr.Header
		}
		if secret == "" {
			return f, nil, nil, fmt.Errorf("paste the key that goes in the %s header", f.Header)
		}
		if err := oneWord("URL", f.Target); err != nil {
			return f, nil, nil, err
		}
		if f.Target == "" || f.Target == "-" {
			return f, nil, nil, fmt.Errorf("give the URL of the API")
		}
		if pr.Prefix != "" && !strings.HasPrefix(secret, pr.Prefix) {
			secret = pr.Prefix + secret
		}
		words = []string{"integrations", "add", kindHTTP, f.Name, "--target", f.Target, "--header", "-"}
		answers = []string{f.Header + ": " + secret}
	}
	return f, words, answers, nil
}

// integrationAction splits /integrations/add and /integrations/<name>/<action>.
func integrationAction(path string) (name, action string, ok bool) {
	rest, ok := strings.CutPrefix(path, "/integrations/")
	if !ok {
		return "", "", false
	}
	if rest == "add" {
		return "", "add", true
	}
	name, action, _ = strings.Cut(rest, "/")
	return name, action, slices.Contains([]string{"all", "attach", "detach", "delete"}, action)
}

// actIntegration runs a form of the integrations page.
func (w *Web) actIntegration(rw http.ResponseWriter, r *http.Request, name, action string) {
	p, email, ok := w.checkForm(rw, r)
	if !ok {
		return
	}
	if p.User == "" {
		p.Title, p.Message = "Not allowed", "Ask an admin to add you to the team."
		w.render(rw, http.StatusForbidden, "message", p)
		return
	}
	var f addForm
	var words, answers []string
	var err error
	switch action {
	case "add":
		f, words, answers, err = w.addIntegration(r)
	case "all":
		words = []string{"integrations", map[bool]string{true: "attach", false: "detach"}[r.PostFormValue("on") == "1"], name, "all"}
	case "attach", "detach":
		vm := r.PostFormValue("vm")
		err = oneWord("VM", vm)
		words = []string{"integrations", action, name, vmWord(vm)}
	case "delete":
		words = []string{"integrations", "rm", name}
	}
	if err == nil {
		err = oneWord("name", name)
	}
	if err != nil {
		p.Error = sentence(err)
		w.integrationsPage(rw, http.StatusBadRequest, p, f)
		return
	}
	if _, err := w.run(p.User, cmdLine(words)+" --json", answers...); err != nil {
		p.Error = sentence(err)
		w.integrationsPage(rw, http.StatusBadRequest, p, f)
		return
	}
	if action == "add" {
		name = f.Name
	}
	log.Printf("web: %s (%s): integrations %s %s", email, p.User, action, name)
	to := "/integrations"
	if action != "delete" {
		to += "#integration-" + name
	}
	http.Redirect(rw, r, to, http.StatusSeeOther)
}

// vmIntegrations are the member's integrations, as the page of their VM v
// attaches and detaches them.
func (w *Web) vmIntegrations(user, vm string) []vmIntegration {
	list, err := w.integrations(user)
	if err != nil {
		log.Printf("web: panel: integrations of %s: %v", user, err)
		return nil
	}
	var out []vmIntegration
	for _, j := range list {
		in := vmIntegration{Name: j.Name, Label: presetOf(j).Label, All: j.All, Attached: j.All || slices.Contains(j.VMs, vm)}
		do := "attach"
		if in.Attached {
			do = "detach"
		}
		in.Cmd = cmdLine([]string{"integrations", do, j.Name, vmWord(vm)})
		out = append(out, in)
	}
	return out
}
