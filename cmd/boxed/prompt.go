package main

import (
	"fmt"
	"strings"

	"github.com/gliderlabs/ssh"
	"golang.org/x/term"
)

// commands are what tab completes first at the prompt.
var commands = []string{"new", "ls", "rm", "cp", "fork", "ttl", "restart", "stop", "resize", "sleep", "wake", "keep-awake",
	"comment", "emoji", "share", "unshare", "public", "private", "access", "exec", "computer", "egress", "integrations", "images", "llm", "token", "ssh-config", "known-hosts", "whoami", "help", "exit"}

// prompt is `ssh boxe` from a terminal: one command after another, with
// history and tab completion, until exit or ctrl-d.
func (b *Box) prompt(s ssh.Session, user string, size ssh.Window, resized <-chan ssh.Window) {
	t := term.NewTerminal(s, b.name+" ▶ ")
	t.SetSize(size.Width, size.Height)
	go func() {
		for w := range resized {
			t.SetSize(w.Width, w.Height)
		}
	}()
	t.AutoCompleteCallback = func(line string, pos int, key rune) (string, int, bool) {
		if key != '\t' {
			return "", 0, false
		}
		return b.complete(user, line, pos)
	}
	fmt.Fprintln(t, "boxe: microVMs for your team. Type help for the commands, exit to leave.")
	for {
		line, err := t.ReadLine()
		if err != nil {
			return
		}
		switch strings.TrimSpace(line) {
		case "":
			continue
		case "exit", "quit":
			return
		}
		if err := b.run(t, func(p string) (string, error) { return askOn(t, p) }, user, line, ""); err != nil {
			fmt.Fprintln(t, "error:", err)
		}
	}
}

// complete fills in the word before the cursor: a command first, then one
// of the user's VMs. With several matches it goes as far as they agree.
func (b *Box) complete(user, line string, pos int) (string, int, bool) {
	r := []rune(line)
	before := string(r[:pos])
	start := strings.LastIndexByte(before, ' ') + 1
	word := before[start:]
	var options []string
	prev := strings.Fields(before[:start])
	integration := len(prev) == 2 && prev[0] == "integrations" && (prev[1] == "rm" || prev[1] == "attach" || prev[1] == "detach")
	switch {
	case len(prev) == 0:
		options = commands
	case len(prev) == 1 && prev[0] == "integrations":
		options = []string{"add", "rm", "attach", "detach", "ls"}
	case len(prev) == 2 && prev[0] == "integrations" && prev[1] == "add":
		options = []string{kindHTTP, kindGitHub}
	case len(prev) == 2 && prev[0] == "computer":
		for _, a := range computerActions {
			options = append(options, a.name)
		}
	case len(prev) == 2 && prev[0] == "egress":
		options = []string{egressAll, egressIntegrations}
	case integration:
		list, err := b.store.Integrations(user)
		if err != nil {
			return "", 0, false
		}
		for _, ig := range list {
			options = append(options, ig.Name)
		}
	default:
		vms, err := b.store.List(user)
		if err != nil {
			return "", 0, false
		}
		for _, v := range vms {
			options = append(options, v.Name)
		}
	}
	var match []string
	for _, o := range options {
		if strings.HasPrefix(o, word) {
			match = append(match, o)
		}
	}
	if len(match) == 0 {
		return "", 0, false
	}
	common := match[0]
	for _, m := range match[1:] {
		for !strings.HasPrefix(m, common) {
			common = common[:len(common)-1]
		}
	}
	if len(match) == 1 {
		common += " "
	}
	if common == word {
		return "", 0, false
	}
	head := before[:start] + common
	return head + string(r[pos:]), len([]rune(head)), true
}

// askOn reads an answer on t without showing it. The lines of prompt before
// the last are written as they are: t counts its prompt as one line, and
// would wrap them where that line fills the terminal.
func askOn(t *term.Terminal, prompt string) (string, error) {
	if i := strings.LastIndex(prompt, "\n"); i >= 0 {
		if _, err := t.Write([]byte(prompt[:i+1])); err != nil {
			return "", err
		}
		prompt = prompt[i+1:]
	}
	return t.ReadPassword(prompt)
}
