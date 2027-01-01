package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/anmitsu/go-shlex"
	"github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/term"
)

type ctxKey string

const userKey ctxKey = "boxe-user"

// Box is the SSH front end: `ssh boxe <command>` and the jump host for
// `ssh <vm>.boxe`.
type Box struct {
	store *Store
	keys  *Keys
	hv    *Hypervisor
	mu    sync.RWMutex // serializes changes to VMs

	staleMu sync.Mutex
	stale   map[string]bool // VMs asleep when their owner's keys changed: whether Shelley restarts too
	limits  Limits
	name    string // what users ssh to, e.g. boxe

	backupConf, backupLast string // backups are on if backupConf exists; backupLast: when the last complete one ended
	backupStatus           string // the last run, as boxe-backup.sh writes it

	connsMu sync.Mutex
	conns   map[ssh.Context]net.Conn // open SSH connections, to drop revoked users

	sleepAfter time.Duration // an unused VM goes to sleep after this long; 0: never
	actMu      sync.Mutex
	frontMu    sync.Mutex           // one question to the front at a time (syncFront)
	unsaved    map[string]string    // VM.Power that could not be recorded yet (recordPower); under mu
	act        map[string]*activity // running VMs: how they are used (sleep.go)
	changing   map[string]int       // VMs that boot, go to sleep or wake up now (change)

	llm *Gateway // nil: no LLM gateway

	updates  *Updates // official images; nil: off
	diskWarn int      // /healthz tells when the system disk or the pool is this full, in percent; 0: never

	// front is boxed -front, which holds the users' connections (front.go);
	// nil: this process does.
	front *frontClient
}

const keyKey ctxKey = "boxe-key"

// revalidate drops the connections whose user or key is no longer valid.
// Runs after every key refresh.
func (b *Box) revalidate() {
	if b.front != nil {
		if err := b.front.revalidate(); err != nil {
			log.Printf("front: %v", err)
		}
	}
	b.connsMu.Lock()
	defer b.connsMu.Unlock()
	for ctx, conn := range b.conns {
		user, _ := ctx.Value(userKey).(string)
		key, _ := ctx.Value(keyKey).(string)
		if u, ok := b.keys.userOf(key); !ok || u != user {
			log.Printf("%s: key revoked, disconnecting", user)
			conn.Close()
		}
	}
}

// RefreshLoop refreshes the keys and drops revoked users, every so often.
func (b *Box) RefreshLoop(every time.Duration) {
	for {
		time.Sleep(every)
		b.keys.Refresh()
		b.revalidate()
	}
}

// Limits keep one member, or one mistake, from taking the whole host.
// Sizes in MiB; 0 means no limit.
type Limits struct {
	VMMem   int // per VM
	UserMem int // total of a member's VMs that are awake
	UserVMs int // number of a member's VMs
	HostMem int // total of all awake VMs, everyone's
}

// admit says whether user may have one more VM with mem.
func (b *Box) admit(user, mem string) error {
	mib, err := memMiB(mem)
	if err != nil {
		return err
	}
	if b.limits.VMMem > 0 && mib > b.limits.VMMem {
		return fmt.Errorf("at most %dG of RAM per VM", b.limits.VMMem/1024)
	}
	vms, err := b.store.List(user)
	if err != nil {
		return err
	}
	if b.limits.UserVMs > 0 && len(vms) >= b.limits.UserVMs {
		return fmt.Errorf("you already have %d VMs, the most you can have: delete one first", len(vms))
	}
	total := mib
	for _, v := range vms {
		if b.hv.Sleeping(v.Name) || v.Power == powerStopped {
			continue // its memory is on disk, or it has none
		}
		m, _ := memMiB(v.Mem)
		total += m
	}
	if b.limits.UserMem > 0 && total > b.limits.UserMem {
		return fmt.Errorf("your awake VMs would use %dG of RAM, more than your %dG: put one to sleep (ssh %s sleep <name>), delete one or use less --mem",
			total/1024, b.limits.UserMem/1024, b.name)
	}
	return nil
}

func (b *Box) server() *ssh.Server {
	return &ssh.Server{
		Handler: b.session,
		PublicKeyHandler: func(ctx ssh.Context, key ssh.PublicKey) bool {
			u, ok := b.keys.User(key)
			if ok {
				ctx.SetValue(userKey, u)
				ctx.SetValue(keyKey, string(key.Marshal()))
			}
			return ok
		},
		ConnCallback: func(ctx ssh.Context, conn net.Conn) net.Conn {
			b.connsMu.Lock()
			if b.conns == nil {
				b.conns = map[ssh.Context]net.Conn{}
			}
			b.conns[ctx] = conn
			b.connsMu.Unlock()
			go func() {
				<-ctx.Done()
				b.connsMu.Lock()
				delete(b.conns, ctx)
				b.connsMu.Unlock()
			}()
			return conn
		},
		ChannelHandlers: map[string]ssh.ChannelHandler{
			"session":      ssh.DefaultSessionHandler,
			"direct-tcpip": b.directTCPIP,
		},
	}
}

// help is the text of `ssh boxe`, with this installation's names; cmd
// comes before each command ("ssh boxe ", or nothing at the prompt).
func (b *Box) help(cmd string) string {
	h := strings.NewReplacer("SSH ", cmd, "SUFFIX", b.hv.SSHSuffix).Replace(`boxe: microVMs for your team

  SSH new [name]                        create a VM (options: --cpu 2 --mem 2G --ttl 2h --image <name>)
  SSH ls [-a]                           your VMs and those you may use (-a: everyone's)
  SSH rm <name>                         delete a VM (an admin: anyone's)
  SSH cp <name> [new-name]              copy a VM, even a running one (as after a power cut;
                                        --cpu and --mem to change its size)
  SSH fork <name> [new-name]            copy a running VM with its memory: programs keep running
  SSH ttl <name> <2h|3d|off>            delete a VM by itself after a while
  SSH restart <name>                    power a VM off and on again (an admin: anyone's)
  SSH stop <name>                       turn a VM off: it stays off until you restart it
                                        (an admin: anyone's)
  SSH resize <name> --cpu N --mem SIZE  change a VM's CPUs or RAM: it restarts, its disk stays
                                        (an admin: anyone's)
  SSH sleep <name>                      put a VM to sleep now (it wakes up when you connect)
  SSH wake <name>                       wake a VM up
  SSH keep-awake <name> on|off          never put this VM to sleep when unused
  SSH comment <name> [text]             say what a VM is for (shown in the panel; no text: none)
  SSH emoji <name> [emoji]              mark a VM with an emoji in the panel (none: no emoji)
  SSH share <name> [port]               a link that shows the VM (port 8000) to anyone who has it
  SSH unshare <name>                    make the VM's links stop working
  SSH public <name> [port]              open the VM's address (port 8000) to anyone, without logging in
  SSH private <name>                    make the VM's address need a login again (share links stay)
  SSH access <name> [add|rm <member>]   let other members use a VM (or the whole team: team)
  SSH exec <name> <command>             run a command in a VM, as ssh <name>.SUFFIX <command> does
  SSH computer <name> <action>          drive the VM's desktop: screenshot, left_click, type, key...
  SSH egress <name> all|integrations    let the VM reach the internet, or only its integrations
  SSH integrations                      your API secrets, which VMs use without seeing them:
      integrations add http <name> --target <url> [--header 'Name: value']
      integrations add github <name> --token <token> [--read-only]
      integrations rm <name>
      integrations attach|detach <name> <vm|all>
    (all: every VM of yours, later ones too; - as a value reads it from stdin;
     in the VM: http://<name>.int.SUFFIX/)
  SSH images                            the images new VMs can start from
  SSH images prune                      an admin: delete now the old images no VM uses
  SSH images update                     an admin: download now a newer official image, if any
  SSH images default <version>          an admin: the image new VMs start from without --image
  SSH llm                               your API keys and subscriptions for the models, used by all your VMs
  SSH llm set <anthropic|openai>        add or change a key (asked for; ssh -t hides it)
  SSH llm set <claude|chatgpt>          your Claude or ChatGPT plan, for Claude Code and Codex (tells how)
  SSH llm rm <provider>                 remove a key or a subscription
  SSH llm usage [--days 30]             tokens and cost of your VMs, per model
  SSH token new [options]               a token for the HTTPS API (--label x --exp 30d --cmds ls,new)
  SSH token ls | token rm <id|label>    your tokens; delete one
  SSH ssh-config                        config for ~/.ssh/config
  SSH known-hosts                       line for ~/.ssh/known_hosts
  SSH whoami

Add --json to a command for output a program can read.
Add --agent <what to do>, last, to new, cp or fork: the VM's agent starts on it.

To log into a VM: ssh <name>.SUFFIX
`)
	if d := b.hv.WebDomain; d != "" {
		h += fmt.Sprintf("On the web: https://<name>.%s (port 8000),\n            https://<name>--<port>.%s (ports 3000-9999),\n            https://<name>--agent.%s (the agent, for who may use the VM),\n            https://<name>--desktop.%s (a desktop with a browser, the same)\n", d, d, d, d)
	}
	return h + fmt.Sprintf("\nOnce per computer:\n  ssh %[1]s ssh-config >> ~/.ssh/config\n  ssh %[1]s known-hosts >> ~/.ssh/known_hosts\n", b.name)
}

func (b *Box) session(s ssh.Session) {
	user, _ := s.Context().Value(userKey).(string)
	if pty, win, isPty := s.Pty(); isPty && s.RawCommand() == "" {
		b.prompt(s, user, pty.Window, win)
		s.Exit(0)
		return
	}
	var t *term.Terminal // one per session: it may have read ahead
	ask := func(prompt string) (string, error) {
		if pty, _, isPty := s.Pty(); isPty {
			if t == nil {
				t = term.NewTerminal(s, "")
				if pty.Window.Width > 0 {
					t.SetSize(pty.Window.Width, pty.Window.Height)
				}
			}
			return askOn(t, prompt)
		}
		fmt.Fprint(s.Stderr(), prompt)
		return readLine(s)
	}
	if err := b.run(s, ask, user, s.RawCommand(), "ssh "+b.name+" "); err != nil {
		// A command run in a VM exits as it did there, as with ssh <vm>.
		var status exitStatus
		if errors.As(err, &status) {
			if _, bare := err.(exitStatus); !bare {
				fmt.Fprintln(s.Stderr(), "error:", err)
			}
			s.Exit(int(status))
			return
		}
		fmt.Fprintln(s.Stderr(), "error:", err)
		s.Exit(1)
		return
	}
	s.Exit(0)
}

// noInput is ask where nobody can answer: the HTTPS API and the panel.
func noInput(string) (string, error) {
	return "", errors.New("this needs an answer typed in: run it with ssh")
}

// run is one command line, as typed after `ssh boxe` or at the prompt;
// cmd is how the help writes a command there. ask reads a secret.
func (b *Box) run(w io.Writer, ask func(prompt string) (string, error), user, line, cmd string) error {
	l := parseLine(line)
	// exec passes the rest of the line to the VM as typed: --json and
	// --agent included.
	if l.command == "exec" {
		return b.cmdExec(w, user, line)
	}
	// So does computer, for the text it types.
	if l.command == "computer" {
		return b.cmdComputer(w, user, line)
	}
	args, agent, hasAgent := l.args, l.agent, l.hasAgent
	o := output{w: w, json: l.json}
	if len(args) == 0 {
		io.WriteString(w, b.help(cmd))
		return nil
	}
	var err error
	if hasAgent && agent == "" {
		err = fmt.Errorf("--agent needs a prompt, last on the line: ssh %s %s ... --agent <what to do>", b.name, args[0])
	} else if hasAgent && args[0] != "new" && args[0] != "cp" && args[0] != "fork" {
		err = fmt.Errorf("--agent works with new, cp and fork")
	}
	switch {
	case err != nil:
	case args[0] == "new":
		err = b.cmdNew(o, user, args[1:], agent)
	case args[0] == "ls":
		err = b.cmdLs(o, user, args[1:])
	case args[0] == "rm":
		err = b.cmdRm(o, user, args[1:])
	case args[0] == "cp":
		err = b.cmdCp(o, user, args[1:], false, agent)
	case args[0] == "fork":
		err = b.cmdCp(o, user, args[1:], true, agent)
	case args[0] == "restart":
		err = b.cmdRestart(o, user, args[1:])
	case args[0] == "stop":
		err = b.cmdStop(o, user, args[1:])
	case args[0] == "resize":
		err = b.cmdResize(o, user, args[1:])
	case args[0] == "ttl":
		err = b.cmdTTL(o, user, args[1:])
	case args[0] == "sleep":
		err = b.cmdSleep(o, user, args[1:])
	case args[0] == "wake":
		err = b.cmdWake(o, user, args[1:])
	case args[0] == "keep-awake":
		err = b.cmdKeepAwake(o, user, args[1:])
	case args[0] == "comment":
		err = b.cmdComment(o, user, args[1:])
	case args[0] == "emoji":
		err = b.cmdEmoji(o, user, args[1:])
	case args[0] == "share":
		err = b.cmdShare(o, user, args[1:])
	case args[0] == "unshare":
		err = b.cmdUnshare(o, user, args[1:])
	case args[0] == "public":
		err = b.cmdPublic(o, user, args[1:])
	case args[0] == "private":
		err = b.cmdPrivate(o, user, args[1:])
	case args[0] == "access":
		err = b.cmdAccess(o, user, args[1:])
	case args[0] == "egress":
		err = b.cmdEgress(o, user, args[1:])
	case args[0] == "integrations":
		err = b.cmdIntegrations(o, ask, user, args[1:])
	case args[0] == "images" && len(args) > 1:
		err = b.cmdImagesAdmin(o, user, args[1:])
	case args[0] == "images":
		err = b.cmdImages(o)
	case args[0] == "llm":
		err = b.cmdLLM(o, ask, user, args[1:])
	case args[0] == "token":
		err = b.cmdToken(o, user, args[1:])
	case args[0] == "ssh-config":
		fmt.Fprintf(w, "Host *.%s\n  User boxedev\n  ProxyJump %s\n", b.hv.SSHSuffix, b.name)
	case args[0] == "known-hosts":
		// Every VM's host key is signed by boxe: one line trusts them all.
		fmt.Fprintf(w, "@cert-authority *.%s %s", b.hv.SSHSuffix, gossh.MarshalAuthorizedKey(b.hv.HostCA.PublicKey()))
	case args[0] == "whoami":
		o.print(map[string]string{"user": user}, user+"\n")
	case args[0] == "help":
		io.WriteString(w, b.help(cmd))
	default:
		err = fmt.Errorf("unknown command: %s (ssh %s help)", args[0], b.name)
	}
	if err != nil && l.json {
		o.print(map[string]string{"error": err.Error()}, "")
	}
	return err
}

// line is a command line, split as run reads it.
type line struct {
	command        string   // what runs it: args[0], or "help"
	args           []string // the words, without --json and --agent
	json, hasAgent bool
	agent          string
}

// parseLine splits a command line as run does. The API checks command
// before running the line: both must read it the same way.
func parseLine(s string) line {
	raw, agent, hasAgent := cutAgent(s)
	words, _ := shlex.Split(raw, true)
	args, asJSON := cutFlag(words, "--json")
	l := line{command: "help", args: args, json: asJSON, hasAgent: hasAgent, agent: agent}
	if len(args) > 0 {
		l.command = args[0]
	}
	return l
}

// hostError is a command that failed on the host's side, not because of
// what was asked: the API answers it with a 500.
type hostError struct{ error }

func hostErrorf(format string, a ...any) error { return hostError{fmt.Errorf(format, a...)} }

// output prints a command's result for people, or as JSON with --json.
type output struct {
	w    io.Writer
	json bool
}

func (o output) print(v any, text string) {
	if o.json {
		json.NewEncoder(o.w).Encode(v)
		return
	}
	io.WriteString(o.w, text)
}

// cutAgent splits the command line at --agent: what follows, as typed,
// is the prompt for the VM's agent. Taken before the line is split into
// words, so that quotes and apostrophes in the prompt need no escaping.
func cutAgent(raw string) (rest, prompt string, found bool) {
	for i := 0; i+len("--agent") <= len(raw); i++ {
		end := i + len("--agent")
		if raw[i:end] == "--agent" && (i == 0 || raw[i-1] == ' ') && (end == len(raw) || raw[end] == ' ') {
			return raw[:i], strings.TrimSpace(raw[end:]), true
		}
	}
	return raw, "", false
}

// cutFlag removes flag from args, wherever it is, and says whether it was there.
func cutFlag(args []string, flag string) ([]string, bool) {
	var rest []string
	found := false
	for _, a := range args {
		if a == flag {
			found = true
		} else {
			rest = append(rest, a)
		}
	}
	return rest, found
}

// readLine reads up to a newline or the end, at most 8 KiB.
func readLine(r io.Reader) (string, error) {
	var line []byte
	c := make([]byte, 1)
	for len(line) < 8<<10 {
		n, err := r.Read(c)
		if n == 1 && c[0] == '\n' {
			return string(line), nil
		}
		line = append(line, c[:n]...)
		if err == io.EOF && len(line) > 0 {
			return string(line), nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("line too long")
}

// vmJSON is a VM as `--json` shows it.
type vmJSON struct {
	Name         string  `json:"name"`
	Owner        string  `json:"owner"`
	IP           string  `json:"ip"`
	CPUs         int     `json:"cpus"`
	Mem          string  `json:"mem"`
	State        string  `json:"state"`
	Created      string  `json:"created"`
	Image        string  `json:"image"`
	SSH          string  `json:"ssh"`
	URL          string  `json:"url,omitempty"`
	ReadySeconds float64 `json:"ready_seconds,omitempty"`
	Expires      string  `json:"expires,omitempty"` // when it is deleted by itself (--ttl)
	KeepAwake    bool    `json:"keep_awake,omitempty"`
	Egress       string  `json:"egress"`             // all, or integrations: it reaches nothing else
	WakesAt      string  `json:"wakes_at,omitempty"` // asleep: when it wakes up for a job scheduled in it
	Agent        string  `json:"agent,omitempty"`    // the conversation --agent started
	Public       string  `json:"public,omitempty"`   // the address anyone reaches without logging in
	Comment      string  `json:"comment,omitempty"`  // what it is for (ssh boxe comment)
	Emoji        string  `json:"emoji,omitempty"`    // what marks it in the panel (ssh boxe emoji)
	// What it uses, in ls: CPU over the last minute (100: one core), the
	// RAM it takes on the host and the space its disk takes, in bytes.
	CPUPercent float64 `json:"cpu_percent,omitempty"`
	MemUsed    int64   `json:"mem_used,omitempty"`
	DiskUsed   int64   `json:"disk_used,omitempty"`
}

func (b *Box) vmJSON(v VM) vmJSON {
	j := vmJSON{Name: v.Name, Owner: v.Owner, IP: v.IP(), CPUs: v.CPUs, Mem: v.Mem, State: b.vmState(v.Name),
		Created: v.Created.Format(time.RFC3339), Image: imageName(v.Image), SSH: v.Name + "." + b.hv.SSHSuffix}
	if d := b.hv.WebDomain; d != "" {
		j.URL = "https://" + v.Name + "." + d
	}
	j.Expires = timeCol(v.Expires)
	j.KeepAwake = v.KeepAwake
	j.Egress = v.Egress
	j.Comment, j.Emoji = v.Comment, v.Emoji
	if v.PublicPort != 0 && b.hv.WebDomain != "" {
		j.Public = b.webURL(v, v.PublicPort)
	}
	if j.State == "sleeping" && !v.NextJob.IsZero() {
		j.WakesAt = timeCol(v.NextJob.Add(-wakeLead))
	}
	return j
}

// imageName is the short name of an image snapshot, e.g. boxeuntu-20261029.
func imageName(snapshot string) string {
	return strings.TrimSuffix(snapshot[strings.LastIndex(snapshot, "/")+1:], "@base")
}

var validName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}[a-z0-9]$`)

func checkName(name string) error {
	// "--" separates the port in https://<vm>--<port>.<domain>.
	if !validName.MatchString(name) || name == "boxe" || strings.Contains(name, "--") {
		return fmt.Errorf("invalid name %q: lowercase letters, digits and single dashes, 2 to 32 characters", name)
	}
	return nil
}

var (
	adjectives = []string{"agile", "bold", "brave", "bright", "calm", "clever", "eager", "gentle", "happy", "keen", "lucky", "nimble", "quick", "quiet", "steady", "swift"}
	nouns      = []string{"badger", "beaver", "deer", "dolphin", "eagle", "falcon", "fox", "heron", "lynx", "marmot", "otter", "owl", "panda", "sparrow", "squirrel", "wolf"}
)

func (b *Box) randomName() (string, error) {
	for range 200 {
		n := adjectives[rand.IntN(len(adjectives))] + "-" + nouns[rand.IntN(len(nouns))]
		_, err := b.store.Get(n)
		if err == errNotFound {
			return n, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("no free random name: choose one")
}

// parseVMFlags parses [name] [--cpu N] [--mem SIZE] in any order.
func parseVMFlags(args []string) (name string, cpus int, mem string, err error) {
	pos, cpus, mem, err := parseSizeFlags(args)
	if err != nil {
		return
	}
	if len(pos) > 1 {
		err = fmt.Errorf("too many arguments: %s", strings.Join(pos, " "))
	} else if len(pos) == 1 {
		name = pos[0]
	}
	if cpus == 0 {
		cpus = 2
	}
	if mem == "" {
		mem = "2G"
	}
	return
}

// parseSizeFlags takes --cpu N and --mem SIZE out of args, wherever they
// are: 0 and "" when not given.
func parseSizeFlags(args []string) (pos []string, cpus int, mem string, err error) {
	fs := flag.NewFlagSet("size", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.IntVar(&cpus, "cpu", 0, "")
	fs.StringVar(&mem, "mem", "", "")
	for len(args) > 0 {
		if err = fs.Parse(args); err != nil {
			return
		}
		args = fs.Args()
		if len(args) > 0 {
			pos, args = append(pos, args[0]), args[1:]
		}
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "cpu" && (cpus < 1 || cpus > 8) {
			err = fmt.Errorf("--cpu between 1 and 8")
		}
		if _, merr := memMiB(mem); f.Name == "mem" && merr != nil {
			err = fmt.Errorf("--mem like 512M or 4G")
		}
	})
	return
}

func (b *Box) cmdNew(o output, user string, args []string, agent string) error {
	args, ttl, err := cutTTL(args)
	if err != nil {
		return err
	}
	args, image, err := cutImage(args)
	if err != nil {
		return err
	}
	name, cpus, mem, err := parseVMFlags(args)
	if err != nil {
		return err
	}
	snapshot := "" // the default, read once b.create holds b.mu
	if image != "" {
		if snapshot, err = b.hv.Image(image); err != nil {
			return fmt.Errorf("%v: ssh %s images lists them", err, b.name)
		}
	}
	return b.create(o, user, name, cpus, mem, "", snapshot, ttl, false, agent)
}

// cutImage takes --image <name> out of args.
func cutImage(args []string) ([]string, string, error) {
	for i, a := range args {
		if a == "--image" || a == "-image" {
			if i+1 == len(args) {
				return nil, "", fmt.Errorf("--image needs a name: ssh boxe images lists them")
			}
			return append(args[:i:i], args[i+2:]...), args[i+1], nil
		}
	}
	return args, "", nil
}

func (b *Box) cmdImages(o output) error {
	images, err := b.hv.Images()
	if err != nil {
		log.Printf("images: %v", err)
		return hostErrorf("could not list the images")
	}
	if o.json {
		o.print(images, "")
		return nil
	}
	w := tabwriter.NewWriter(o.w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tVERSION\tBUILT FROM")
	for _, im := range images {
		version, source, def := "-", "-", ""
		if _, date, _ := imageOf(im.Version); date != "" {
			version = strings.TrimPrefix(im.Version, im.Name+"-")
		}
		if im.Source != "" {
			source = im.Source
		}
		if im.Default {
			def = "\tdefault"
		}
		fmt.Fprintf(w, "%s\t%s\t%s%s\n", im.Name, version, source, def)
	}
	fmt.Fprintf(w, "\nssh %s new --image <name> starts from the newest version.\n", b.name)
	return w.Flush()
}

// pruneJSON is the answer of images prune --json.
type pruneJSON struct {
	Images []string `json:"images"`
	Builds []string `json:"builds"`
}

// cmdImagesAdmin runs the admins' images commands: prune, update, default.
func (b *Box) cmdImagesAdmin(o output, user string, args []string) error {
	usage := fmt.Errorf("usage: ssh %s images [prune | update | default <version>]", b.name)
	switch {
	case args[0] != "prune" && args[0] != "update" && args[0] != "default":
		return usage
	case !b.keys.Admin(user):
		return fmt.Errorf("only an admin can change the images")
	case args[0] == "prune" && len(args) == 1:
		return b.cmdPrune(o)
	case args[0] == "update" && len(args) == 1:
		if b.updates == nil {
			return fmt.Errorf("updates of the images are off on this host (-image-updates)")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		msg, err := b.updateImage(ctx, false)
		if err != nil {
			return err
		}
		o.print(map[string]string{"message": strings.TrimSpace(msg)}, msg)
		return nil
	case args[0] == "default" && len(args) == 2:
		snap, err := b.hv.Image(args[1])
		if err != nil {
			return fmt.Errorf("%v: ssh %s images lists them", err, b.name)
		}
		if err := b.setDefault(snap); err != nil {
			log.Printf("images: %v", err)
			return hostErrorf("could not change the default image")
		}
		v := path.Base(strings.TrimSuffix(snap, "@base"))
		log.Printf("%s: new VMs start from %s", user, v)
		o.print(map[string]string{"default": v}, "New VMs start from "+v+".\n")
		return nil
	}
	return usage
}

// cmdPrune does now what boxed does every so often: it deletes the image
// versions no VM uses and nobody can pick, and the Docker images of those.
func (b *Box) cmdPrune(o output) error {
	images, builds := b.pruneImages()
	// Not while an image is being downloaded: see pruneUntagged.
	if u := b.updates; u == nil {
		b.hv.pruneUntagged()
	} else if u.run.TryLock() {
		b.hv.pruneUntagged()
		u.run.Unlock()
	}
	var text strings.Builder
	for _, v := range images {
		fmt.Fprintf(&text, "removed the image %s\n", v)
	}
	for _, v := range builds {
		fmt.Fprintf(&text, "removed the build %s\n", v)
	}
	if text.Len() == 0 {
		text.WriteString("Nothing to remove: every old image is in use, or is the newest of its name.\n")
	}
	o.print(pruneJSON{append([]string{}, images...), append([]string{}, builds...)}, text.String())
	return nil
}

// shareJSON is the answer of share --json.
type shareJSON struct {
	Name string `json:"name"`
	Port int    `json:"port"`
	URL  string `json:"url"`
}

// webPort is the port of `share <name> [port]` and `public <name> [port]`:
// 8000, or one of 3000-9999.
func webPort(args []string) (int, error) {
	if len(args) < 2 {
		return vmWebPort, nil
	}
	p, err := strconv.Atoi(args[1])
	if err != nil || p < minVMPort || p > 9999 {
		return 0, fmt.Errorf("invalid port %q: 3000 to 9999", args[1])
	}
	return p, nil
}

// webURL is the address of port of v: https://<vm>.<domain> for 8000,
// https://<vm>--<port>.<domain> for the others.
func (b *Box) webURL(v VM, port int) string {
	host := v.Name
	if port != vmWebPort {
		host += fmt.Sprintf("--%d", port)
	}
	return "https://" + host + "." + b.hv.WebDomain
}

func (b *Box) cmdShare(o output, user string, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return fmt.Errorf("usage: ssh %s share <name> [port]", b.name)
	}
	if b.hv.WebDomain == "" {
		return fmt.Errorf("this installation has no web front end")
	}
	port, err := webPort(args)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	v, err := b.owned(user, args[0])
	if err != nil {
		return err
	}
	token, err := b.store.Share(v, port)
	if err != nil {
		return err
	}
	j := shareJSON{v.Name, port, b.webURL(v, port) + "/__boxe/share/" + token}
	log.Printf("%s: shared port %d of %s", user, port, v.Name)
	o.print(j, fmt.Sprintf("Anyone with this link sees port %d of %s, without logging in (ssh %s unshare %s to stop it):\n\n  %s\n",
		port, v.Name, b.name, v.Name, j.URL))
	return nil
}

func (b *Box) cmdUnshare(o output, user string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: ssh %s unshare <name>", b.name)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	v, err := b.owned(user, args[0])
	if err != nil {
		return err
	}
	n, err := b.store.Unshare(v.Name)
	if err != nil {
		return err
	}
	log.Printf("%s: unshared %s (%d links)", user, v.Name, n)
	o.print(done{v.Name, "unshared"}, fmt.Sprintf("%d links of %s no longer work\n", n, v.Name))
	return nil
}

// cmdPublic opens one port of the VM to anyone at its usual address,
// without logging in, until `private`. Like share, only for its owner (or
// an admin): who may only use the VM cannot publish it.
func (b *Box) cmdPublic(o output, user string, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return fmt.Errorf("usage: ssh %s public <name> [port]", b.name)
	}
	if b.hv.WebDomain == "" {
		return fmt.Errorf("this installation has no web front end")
	}
	port, err := webPort(args)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	v, err := b.manageable(user, b.keys.Admin(user), args[0])
	if err != nil {
		return err
	}
	if err := b.store.SetPublic(v.Name, port); err != nil {
		return err
	}
	j := shareJSON{v.Name, port, b.webURL(v, port)}
	log.Printf("%s: made port %d of %s public%s", user, port, v.Name, whose(user, v, "is"))
	text := fmt.Sprintf("Anyone sees port %d of %s at this address, without logging in (ssh %s private %s to stop it)%s:\n\n  %s\n",
		port, v.Name, b.name, v.Name, whose(user, v, "is"), j.URL)
	if v.PublicPort != 0 && v.PublicPort != port {
		text += fmt.Sprintf("\nPort %d is no longer public: only one port of a VM is.\n", v.PublicPort)
	}
	o.print(j, text)
	return nil
}

func (b *Box) cmdPrivate(o output, user string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: ssh %s private <name>", b.name)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	v, err := b.manageable(user, b.keys.Admin(user), args[0])
	if err != nil {
		return err
	}
	if err := b.store.SetPublic(v.Name, 0); err != nil {
		return err
	}
	log.Printf("%s: made %s private%s", user, v.Name, whose(user, v, "is"))
	o.print(done{v.Name, "private"}, fmt.Sprintf("The address of %s needs a login again%s; its share links work until ssh %s unshare %s\n",
		v.Name, whose(user, v, "is"), b.name, v.Name))
	return nil
}

// cutTTL takes --ttl <duration> out of args.
func cutTTL(args []string) ([]string, time.Duration, error) {
	for i, a := range args {
		if a == "--ttl" || a == "-ttl" {
			if i+1 == len(args) {
				return nil, 0, fmt.Errorf("--ttl needs a duration, like 2h or 3d")
			}
			ttl, err := parseTTL(args[i+1])
			return append(args[:i:i], args[i+2:]...), ttl, err
		}
	}
	return args, 0, nil
}

const maxTTL = 30 * 24 * time.Hour

// parseTTL reads durations like 30m, 2h or 3d.
func parseTTL(s string) (time.Duration, error) {
	d, err := parseDays(s)
	if err != nil || d < time.Minute || d > maxTTL {
		return 0, fmt.Errorf("invalid ttl %q: a duration like 30m, 2h or 3d, at most 30d", s)
	}
	return d, nil
}

// parseDays reads a duration, also in days: 30m, 2h, 3d.
func parseDays(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		return time.Duration(days) * 24 * time.Hour, err
	}
	return time.ParseDuration(s)
}

// cmdCp copies a VM: its disk, or with fork its memory too.
func (b *Box) cmdCp(o output, user string, args []string, fork bool, agent string) error {
	args, ttl, err := cutTTL(args)
	if err != nil {
		return err
	}
	args, cpus, mem, err := parseSizeFlags(args)
	if err != nil {
		return err
	}
	if fork && (cpus != 0 || mem != "") {
		return fmt.Errorf("a fork goes on with its source's CPUs and RAM: copy it with cp to choose others")
	}
	if len(args) < 1 || len(args) > 2 {
		if fork {
			return fmt.Errorf("usage: ssh %s fork <name> [new-name]", b.name)
		}
		return fmt.Errorf("usage: ssh %s cp <name> [new-name] [--cpu N] [--mem SIZE]", b.name)
	}
	name := ""
	if len(args) == 2 {
		name = args[1]
	}
	if fork {
		// Only a running VM can be forked.
		if _, err := b.owned(user, args[0]); err != nil {
			return err
		}
		if err := b.wake(user, args[0]); err != nil {
			return err
		}
	}
	return b.create(o, user, name, cpus, mem, args[0], "", ttl, fork, agent)
}

// create makes a new VM from the image snapshot, or a copy of the VM named
// src (then image comes from it, and cpus and mem unless given). The source is looked up under the lock: it cannot be
// replaced by another VM with the same name meanwhile. With a ttl, the VM
// deletes itself after that long. With agent, a prompt, the VM's agent
// starts working on it.
func (b *Box) create(o output, user, name string, cpus int, mem string, srcName, image string, ttl time.Duration, fork bool, agent string) error {
	start := time.Now()
	b.mu.Lock()
	var src *VM
	if srcName != "" {
		v, err := b.owned(user, srcName)
		if err != nil {
			b.mu.Unlock()
			return err
		}
		src, image = &v, v.Image
		if cpus == 0 {
			cpus = v.CPUs
		}
		if mem == "" {
			mem = v.Mem
		}
	}
	if image == "" {
		image = b.hv.Base()
	}
	if name == "" {
		var err error
		if name, err = b.randomName(); err != nil {
			b.mu.Unlock()
			return err
		}
	}
	if err := checkName(name); err != nil {
		b.mu.Unlock()
		return err
	}
	if _, err := b.store.Get(name); err == nil {
		b.mu.Unlock()
		return fmt.Errorf("a VM named %s already exists", name)
	}
	if err := b.admit(user, mem); err != nil {
		b.mu.Unlock()
		return err
	}
	keep := ""
	if src != nil {
		keep = src.Name
	}
	if err := b.makeHostRoom(VM{Name: name, Mem: mem}, keep); err != nil {
		b.mu.Unlock()
		return err
	}
	if b.hv.MinFree > 0 {
		if free, err := b.hv.FreeSpace(); err != nil || free < b.hv.MinFree {
			b.mu.Unlock()
			log.Printf("%s: create %s: free space %d: %v", user, name, free, err)
			return hostErrorf("the host is short of disk space: ask an admin")
		}
	}
	v := VM{Name: name, Owner: user, CPUs: cpus, Mem: mem, Image: image, Power: powerStarting}
	if src != nil {
		v.Egress = src.Egress
	}
	if ttl > 0 {
		v.Expires = start.Add(ttl)
	}
	done := b.change(name) // before anyone can find it
	if err := b.store.Insert(&v); err != nil {
		done()
		b.mu.Unlock()
		return err
	}
	if src != nil {
		if err := b.store.CopyAttachments(*src, v); err != nil {
			b.store.Delete(name)
			done()
			b.mu.Unlock()
			return err
		}
	}
	if fork {
		saved, copied := b.change(src.Name), done // the source is paused while it is saved
		done = func() { saved(); copied() }
	}
	var err error
	if fork {
		err = b.hv.Fork(*src, v, b.keys.AuthorizedKeys(user))
	} else if src != nil {
		err = b.hv.Copy(*src, v, b.keys.AuthorizedKeys(user))
	} else {
		err = b.hv.Create(v, image, b.keys.AuthorizedKeys(user))
	}
	done()
	if err != nil {
		log.Printf("%s: create %s: %v", user, name, err)
		if errors.Is(err, errLeftBehind) {
			b.mu.Unlock()
			return hostErrorf("could not create the VM, nor clean up after it: delete it with ssh %s rm %s", b.name, name)
		}
		b.store.Delete(name)
		b.mu.Unlock()
		if strings.Contains(err.Error(), "could not flush") {
			return hostErrorf("could not copy: %s did not flush its disk; try again", srcName)
		}
		if errors.Is(err, errNoAgent) {
			return fmt.Errorf("%s comes from an older image and cannot be forked: copy it with cp", srcName)
		}
		return hostErrorf("could not create the VM")
	}
	b.setPower(v, "")
	b.booted(name) // nothing of a deleted VM that had its name
	b.mu.Unlock()
	if err := b.hv.WaitSSH(v, 30*time.Second); err != nil {
		return err
	}
	took := time.Since(start)
	log.Printf("%s: created %s (%s) in %s", user, name, v.IP(), took.Round(time.Millisecond))
	j := b.vmJSON(v)
	j.ReadySeconds = took.Round(time.Millisecond).Seconds()
	text := fmt.Sprintf("%s ready in %.1f s\n\n  ssh %s.%s\n\n  IP %s, %d CPU, %s RAM\n",
		name, took.Seconds(), name, b.hv.SSHSuffix, v.IP(), v.CPUs, v.Mem)
	if !v.Expires.IsZero() {
		text += fmt.Sprintf("  Deleted by itself %s (ssh %s ttl %s off to keep it)\n", expiresIn(v.Expires, time.Now()), b.name, name)
	}
	if agent != "" {
		// Under the lock, so that v cannot be deleted and its name and
		// address go to someone else's VM while the prompt is on its way.
		b.mu.Lock()
		cur, err := b.store.Get(name)
		if err != nil || !cur.same(v) {
			b.mu.Unlock()
			return fmt.Errorf("%s was deleted before its agent could start", name)
		}
		slug, err := b.hv.StartAgent(v, agent)
		b.mu.Unlock()
		if err != nil {
			log.Printf("%s: agent in %s: %v", user, name, err)
			return fmt.Errorf("%s is ready, but %v", name, err)
		}
		j.Agent = fmt.Sprintf("https://%s--agent.%s/c/%s", name, b.hv.WebDomain, slug)
		text += "\n  Agent at work: " + j.Agent + "\n"
	}
	o.print(j, text)
	return nil
}

func (b *Box) owned(user, name string) (VM, error) {
	v, err := b.store.Get(name)
	if err == errNotFound || (err == nil && v.Owner != user) {
		return v, fmt.Errorf("you have no VM named %s", name)
	}
	return v, err
}

func (b *Box) cmdRestart(o output, user string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: ssh %s restart <name>", b.name)
	}
	v, err := b.restart(user, b.keys.Admin(user), args[0])
	if err != nil {
		return err
	}
	if err := b.hv.WaitSSH(v, 30*time.Second); err != nil {
		return err
	}
	o.print(ownedDone{v.Name, "restarted", v.Owner}, v.Name+" restarted"+whose(user, v, "is")+"\n")
	return nil
}

// cmdResize gives a VM other CPUs or RAM. They are fixed while it runs:
// it powers off and boots again with them, and a sleeping VM forgets its
// memory. Its disk, name and address stay.
func (b *Box) cmdResize(o output, user string, args []string) error {
	pos, cpus, mem, err := parseSizeFlags(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || (cpus == 0 && mem == "") {
		return fmt.Errorf("usage: ssh %s resize <name> [--cpu N] [--mem SIZE] (it restarts the VM)", b.name)
	}
	v, err := b.resize(user, b.keys.Admin(user), pos[0], cpus, mem)
	if err != nil {
		return err
	}
	if err := b.hv.WaitSSH(v, 30*time.Second); err != nil {
		return err
	}
	o.print(b.vmJSON(v), fmt.Sprintf("%s restarted with %d CPU, %s RAM%s\n", v.Name, v.CPUs, v.Mem, whose(user, v, "is")))
	return nil
}

// resize powers the VM name off and boots it with cpus and mem (0 and "":
// as they are). What does not fit is refused before the VM is touched.
func (b *Box) resize(user string, admin bool, name string, cpus int, mem string) (VM, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	old, err := b.manageable(user, admin, name)
	if err != nil {
		return old, err
	}
	v := old
	if cpus != 0 {
		v.CPUs = cpus
	}
	if mem != "" {
		v.Mem = mem
	}
	if v.CPUs == old.CPUs && v.Mem == old.Mem {
		return old, fmt.Errorf("%s already has %d CPU, %s RAM", v.Name, v.CPUs, v.Mem)
	}
	// Less RAM, or only other CPUs, takes no room an awake VM does not
	// have already: allowed even over limits lowered since.
	mib, _ := memMiB(v.Mem)
	oldMiB, _ := memMiB(old.Mem)
	if mib > oldMiB && b.limits.VMMem > 0 && mib > b.limits.VMMem {
		return old, fmt.Errorf("at most %dG of RAM per VM", b.limits.VMMem/1024)
	}
	if mib > oldMiB || b.hv.Sleeping(old.Name) || old.Power == powerStopped {
		if err := b.makeRoom(v); err != nil {
			return old, err
		}
	}
	defer b.change(v.Name)()
	wasOff := old.Power == powerStopped // until the new size is recorded
	if !wasOff {
		if err := b.recordPower(v, powerStarting); err != nil {
			log.Printf("%s: resize %s: %v", user, v.Name, err)
			return old, hostErrorf("could not resize %s: it is as it was", v.Name)
		}
	}
	if err := b.hv.Stop(old); err != nil {
		log.Printf("%s: resize %s: %v", user, v.Name, err)
		return old, hostErrorf("could not power off %s", v.Name)
	}
	if err := b.store.SetSize(v.Name, v.CPUs, v.Mem, powerStarting); err != nil {
		log.Printf("%s: resize %s: %v", user, v.Name, err)
		if wasOff {
			return old, hostErrorf("could not resize %s: it is off, as it was", v.Name)
		}
		if b.hv.Start(old) == nil {
			b.setPower(old, "")
			return old, hostErrorf("could not resize %s: it is back as it was", v.Name)
		}
		return old, hostErrorf("could not resize %s: ssh %s restart %s", v.Name, b.name, v.Name)
	}
	if err := b.hv.Start(v); err != nil {
		// Back as it was, if it can.
		log.Printf("%s: resize %s to %d CPU, %s: %v", user, v.Name, v.CPUs, v.Mem, err)
		b.hv.Stop(v)
		if wasOff && b.store.SetSize(old.Name, old.CPUs, old.Mem, powerStopped) == nil {
			return old, hostErrorf("could not start %s with %d CPU, %s RAM: it is off, as it was", v.Name, v.CPUs, v.Mem)
		}
		if !wasOff && b.store.SetSize(old.Name, old.CPUs, old.Mem, powerStarting) == nil && b.hv.Start(old) == nil {
			b.setPower(old, "")
			return old, hostErrorf("could not start %s with %d CPU, %s RAM: it is back as it was", v.Name, v.CPUs, v.Mem)
		}
		return old, hostErrorf("could not start %s: ssh %s restart %s", v.Name, b.name, v.Name)
	}
	b.setPower(v, "")
	b.booted(v.Name)
	log.Printf("%s: resized %s from %d CPU, %s to %d CPU, %s%s", user, v.Name, old.CPUs, old.Mem, v.CPUs, v.Mem, whose(user, v, "is"))
	return v, nil
}

// whose tells an admin that the VM they changed is (or was) someone else's.
func whose(user string, v VM, verb string) string {
	if v.Owner == user {
		return ""
	}
	return " (it " + verb + " " + v.Owner + "'s)"
}

// manageable is the VM name if user may restart or delete it: theirs, or
// anyone's for an admin.
func (b *Box) manageable(user string, admin bool, name string) (VM, error) {
	v, err := b.owned(user, name)
	if err != nil && admin {
		if v, err := b.store.Get(name); err == nil {
			return v, nil
		}
	}
	return v, err
}

// restart stops and starts the VM name of user (any VM for an admin).
func (b *Box) restart(user string, admin bool, name string) (VM, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, err := b.manageable(user, admin, name)
	if err != nil {
		return v, err
	}
	if b.hv.Sleeping(v.Name) || v.Power == powerStopped {
		if err := b.makeRoom(v); err != nil {
			return v, err
		}
	}
	defer b.change(v.Name)()
	// Not turned off, if this does not end.
	if err = b.recordPower(v, powerStarting); err == nil {
		err = b.hv.Stop(v)
	}
	if err == nil {
		err = b.hv.Start(v)
	}
	if err != nil {
		log.Printf("%s: restart %s: %v", user, v.Name, err)
		return v, hostErrorf("could not restart %s", v.Name)
	}
	b.setPower(v, "")
	b.booted(v.Name)
	log.Printf("%s: restarted %s%s", user, v.Name, whose(user, v, "is"))
	return v, nil
}

func (b *Box) cmdTTL(o output, user string, args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: ssh %s ttl <name> <2h|3d|off>", b.name)
	}
	var exp time.Time
	if args[1] != "off" {
		ttl, err := parseTTL(args[1])
		if err != nil {
			return err
		}
		exp = time.Now().Add(ttl)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	v, err := b.owned(user, args[0])
	if err != nil {
		return err
	}
	if err := b.store.SetExpires(v.Name, exp); err != nil {
		return err
	}
	v.Expires = exp
	text := v.Name + " is deleted " + expiresIn(exp, time.Now()) + "\n"
	if exp.IsZero() {
		text = v.Name + " stays until you delete it\n"
	}
	o.print(b.vmJSON(v), text)
	return nil
}

// expiresIn says when a VM with a ttl is deleted, e.g. "in 1h59m".
func expiresIn(exp, now time.Time) string {
	if exp.IsZero() {
		return "-"
	}
	d := exp.Sub(now).Round(time.Minute)
	if d <= 0 {
		return "now"
	}
	return "in " + strings.TrimSuffix(d.String(), "0s")
}

// reap deletes the VMs whose ttl ran out by now.
func (b *Box) reap(now time.Time) {
	vms, err := b.store.List("")
	if err != nil {
		log.Printf("reap: %v", err)
		return
	}
	for _, v := range vms {
		if v.Expires.IsZero() || v.Expires.After(now) {
			continue
		}
		b.mu.Lock()
		// The ttl may have changed meanwhile, or the VM been replaced.
		if cur, err := b.store.Get(v.Name); err == nil && cur.Index == v.Index && !cur.Expires.IsZero() && !cur.Expires.After(now) {
			done := b.change(cur.Name)
			if err := b.hv.Destroy(cur); err != nil {
				log.Printf("%s: expired %s: %v", cur.Owner, cur.Name, err)
			} else if err := b.store.Delete(cur.Name); err != nil {
				log.Printf("%s: expired %s: %v", cur.Owner, cur.Name, err)
			} else {
				log.Printf("%s: removed %s, its ttl ran out", cur.Owner, cur.Name)
			}
			done()
		}
		b.mu.Unlock()
	}
}

// ReapLoop deletes expired VMs and old images, every so often.
func (b *Box) ReapLoop(every time.Duration) {
	for {
		b.reap(time.Now())
		b.pruneImages()
		time.Sleep(every)
	}
}

func (b *Box) cmdRm(o output, user string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: ssh %s rm <name>", b.name)
	}
	v, err := b.remove(user, b.keys.Admin(user), args[0])
	if err != nil {
		return err
	}
	o.print(ownedDone{v.Name, "deleted", v.Owner}, v.Name+" deleted"+whose(user, v, "was")+"\n")
	return nil
}

// remove deletes the VM name of user (any VM for an admin) and its disk.
func (b *Box) remove(user string, admin bool, name string) (VM, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, err := b.manageable(user, admin, name)
	if err != nil {
		return v, err
	}
	defer b.change(v.Name)()
	if err := b.hv.Destroy(v); err != nil {
		log.Printf("%s: rm %s: %v", user, v.Name, err)
		return v, hostErrorf("could not delete the VM")
	}
	log.Printf("%s: removed %s%s", user, v.Name, whose(user, v, "was"))
	return v, b.store.Delete(v.Name)
}

// done is the --json answer of commands that change a VM.
type done struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// ownedDone is done with the VM's owner: an admin's rm and restart may be
// of someone else's.
type ownedDone struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Owner  string `json:"owner"`
}

func (b *Box) cmdLs(o output, user string, args []string) error {
	owner := user
	if len(args) == 1 && args[0] == "-a" {
		owner = ""
	}
	now := time.Now()
	vms, list, err := b.list(owner, now)
	if err != nil {
		return err
	}
	if o.json {
		o.print(list, "")
		return nil
	}
	w := tabwriter.NewWriter(o.w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tIP\tCPU\tRAM\tSTATE\tCPU%\tRAM USED\tDISK USED\tOWNER\tCREATED\tEXPIRES\tIMAGE\tEGRESS\tPUBLIC")
	for i, j := range list {
		image := j.Image
		if image == "" {
			image = "-"
		}
		state := j.State
		if j.WakesAt != "" {
			state += " (wakes " + wakeTime(vms[i].NextJob.Add(-wakeLead), now) + ")"
		}
		cpu := "-"
		if j.CPUPercent > 0 {
			cpu = fmt.Sprintf("%.0f%%", j.CPUPercent)
		}
		public := "-"
		if p := vms[i].PublicPort; p != 0 {
			public = strconv.Itoa(p)
		}
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", j.Name, j.IP, j.CPUs, j.Mem, state,
			cpu, size(j.MemUsed), size(j.DiskUsed), j.Owner,
			vms[i].Created.Local().Format("2006-01-02 15:04"), expiresIn(vms[i].Expires, now), image, j.Egress, public)
	}
	return w.Flush()
}

// list is the VMs user may use, theirs and those they have access to (all
// with ""), with what each uses, as ls and the panel show them.
func (b *Box) list(user string, now time.Time) ([]VM, []vmJSON, error) {
	vms, err := b.store.List("")
	if user != "" {
		vms, err = b.store.Usable(user)
	}
	if err != nil {
		return nil, nil, err
	}
	list := []vmJSON{}
	disks := b.hv.DiskUsage()
	for _, v := range vms {
		j := b.vmJSON(v)
		if j.State == "running" {
			j.CPUPercent = b.cpuPercent(v.Name, now)
			j.MemUsed = b.hv.MemUsage(v.Name)
		}
		j.DiskUsed = disks[v.Name]
		list = append(list, j)
	}
	return vms, list, nil
}

// size is a number of bytes for people, e.g. 700M or 5.1G; "-" for none.
func size(n int64) string {
	switch {
	case n <= 0:
		return "-"
	case n < 1<<30:
		return fmt.Sprintf("%dM", n>>20)
	}
	return fmt.Sprintf("%.1fG", float64(n)/(1<<30))
}

// directTCPIP makes boxe a jump host: `ssh -J boxe test.boxe` and port
// forwards like `ssh -L 8000:test.boxe:8000 boxe` reach the user's own VMs.
func (b *Box) directTCPIP(srv *ssh.Server, conn *gossh.ServerConn, newChan gossh.NewChannel, ctx ssh.Context) {
	var d struct {
		DestAddr string
		DestPort uint32
		OrigAddr string
		OrigPort uint32
	}
	if err := gossh.Unmarshal(newChan.ExtraData(), &d); err != nil {
		newChan.Reject(gossh.ConnectionFailed, "invalid request")
		return
	}
	user, _ := ctx.Value(userKey).(string)
	v, dst, reason, err := b.jump(user, d.DestAddr, d.DestPort)
	if err != nil {
		newChan.Reject(reason, err.Error())
		return
	}
	ch, reqs, err := newChan.Accept()
	if err != nil {
		dst.Close()
		b.busy(v.Name, -1)
		return
	}
	go gossh.DiscardRequests(reqs)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		wg.Wait()
		b.busy(v.Name, -1)
	}()
	go func() {
		defer wg.Done()
		defer ch.Close()
		defer dst.Close()
		io.Copy(ch, dst)
	}()
	go func() {
		defer wg.Done()
		defer ch.Close()
		defer dst.Close()
		io.Copy(dst, ch)
	}()
}

// jump connects user to port of their VM host (<vm>.<suffix>), waking it
// up first; on failure, why, as SSH says it. An open connection keeps the
// VM awake: it is counted, and the caller counts it out (busy -1).
func (b *Box) jump(user, host string, port uint32) (_ VM, _ net.Conn, _ gossh.RejectionReason, err error) {
	name := strings.TrimSuffix(host, "."+b.hv.SSHSuffix)
	v, err := b.usable(user, name)
	if err != nil {
		return v, nil, gossh.Prohibited, err
	}
	b.busy(name, 1)
	defer func() {
		if err != nil {
			b.busy(name, -1)
		}
	}()
	if err := b.wake(user, name); err != nil {
		return VM{}, nil, gossh.ConnectionFailed, err
	}
	dst, err := b.hv.dial("tcp", net.JoinHostPort(v.IP(), strconv.Itoa(int(port))), 3*time.Second)
	if err != nil {
		if b.hv.State(name) == "stopped" {
			err = b.offError(user, v)
		}
		return v, nil, gossh.ConnectionFailed, err
	}
	// Still the same VM once connected: it was not deleted in between, and
	// its address given to someone else's. Not under b.mu: see change.
	if err := b.still(user, v); err != nil {
		dst.Close()
		return v, nil, gossh.Prohibited, err
	}
	return v, dst, 0, nil
}

// still checks that user may use v, and that v is still there.
func (b *Box) still(user string, v VM) error {
	cur, err := b.usable(user, v.Name)
	if err == nil && !cur.same(v) {
		err = fmt.Errorf("%s changed meanwhile: try again", v.Name)
	}
	return err
}

// problems lists what needs an admin, for /healthz: no names or details,
// the endpoint is public.
func (b *Box) problems() []string {
	var p []string
	vms, err := b.store.List("")
	if err != nil {
		p = append(p, "database not readable")
	}
	states := map[string]int{}
	for _, v := range vms {
		states[b.vmState(v.Name)]++
	}
	for _, s := range []string{"failed", "paused", "unresponsive"} {
		if states[s] > 0 {
			p = append(p, fmt.Sprintf("%d VM %s", states[s], s))
		}
	}
	if b.hv.MinFree > 0 {
		if free, err := b.hv.FreeSpace(); err != nil || free < b.hv.MinFree {
			p = append(p, "disk space low")
		}
	}
	if state := b.hv.PoolState(); state != "" {
		p = append(p, "ZFS pool not healthy ("+state+")")
	}
	if b.diskWarn > 0 {
		if _, pct, err := b.hv.diskFree("/"); err == nil && pct >= b.diskWarn {
			p = append(p, fmt.Sprintf("system disk %d%% full", pct))
		}
		if pct := b.hv.poolFull(); pct >= b.diskWarn {
			p = append(p, fmt.Sprintf("pool of the VM disks %d%% full", pct))
		}
	}
	if b.updates != nil {
		if why := b.updates.problem(); why != "" {
			p = append(p, "image update: "+why)
		}
	}
	if since := time.Since(b.keys.LastOK()); since > 24*time.Hour {
		p = append(p, fmt.Sprintf("GitHub keys not refreshed for %s", since.Round(time.Hour)))
	}
	if _, err := os.Stat(b.backupConf); err == nil {
		raw, _ := os.ReadFile(b.backupLast)
		last, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if age := time.Since(time.Unix(last, 0)); err != nil || age > 36*time.Hour {
			p = append(p, "backup older than 36h")
		}
	}
	return p
}
