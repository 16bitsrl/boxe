// boxed manages the microVMs of a host: an SSH server for commands
// (`ssh boxe new`) and a jump host to the VMs (`ssh <vm>.boxe`).
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"
	"tailscale.com/tsnet"
)

// version is set at build time by scripts/deploy.sh.
var version = "dev"

func main() {
	var (
		stateDir    = flag.String("state", "/var/lib/boxe", "state directory (database, host key, tsnet)")
		usersFile   = flag.String("users", "/etc/boxe/users", "the team, one per line: GitHub username, email at the IdP, \"admin\" for an admin")
		hostKey     = flag.String("vm-key", "/etc/boxe/id_ed25519.pub", "the host's public key, added to every VM")
		base        = flag.String("base", "boxe/images/boxeuntu@base", "snapshot new VMs are cloned from, until a newer official image is downloaded (-image-updates) or an admin picks another (ssh boxe images default)")
		updatesRepo = flag.String("image-updates", "ghcr.io/16bitsrl/boxeuntu", "where the official images are published: boxed downloads a newer one every day and makes it the default, if the default is one of them; empty: never")
		hours       = flag.String("image-update-hours", "", "hours of the day boxed downloads a new official image in, e.g. 1-5 for 1:00 to 5:00 in the host's time zone (22-4 goes over midnight): a download writes several GB to the host's disks; empty: as soon as it is published. ssh boxe images update downloads at once")
		diskWarn    = flag.Int("disk-warn", 90, "/healthz and the host page tell when the system disk or the pool of the VM disks is this full, in percent; 0: never")
		buildBase   = flag.String("build-base", "/usr/local/sbin/boxe-build-base", "scripts/build-base.sh as installed, which makes an image of a downloaded one")
		dataset     = flag.String("dataset", "boxe/vms", "ZFS dataset holding the VM disks")
		kernel      = flag.String("kernel", "/var/lib/boxe/kernels/vmlinux-7.2.8-boxe", "guest kernel")
		tsName      = flag.String("ts-hostname", "boxe", "Tailscale node name, what users ssh to; empty to disable Tailscale")
		listen      = flag.String("listen", "", "extra plain TCP address to listen on, e.g. 127.0.0.1:2222")
		httpAddr    = flag.String("http", ":8080", "HTTP address for the web front end (TLS ends at the proxy in front); empty to disable")
		domain      = flag.String("domain", "", "the VMs are https://<vm>.<domain>; empty: no web front end")
		issuer      = flag.String("oidc-issuer", "", "OIDC issuer for the web login")
		org         = flag.String("oidc-org", "", "Zitadel organization whose users may log in")
		emailDoms   = flag.String("oidc-email-domains", "", "without -oidc-org: comma-separated domains of the verified emails that may log in")
		sshSuffix   = flag.String("ssh-suffix", "boxe", "VMs are <vm>.<suffix> for SSH")
		dns         = flag.String("dns", "1.1.1.1,1.0.0.1", "comma-separated DNS servers that boxed forwards the VMs' queries to")
		oidcFile    = flag.String("oidc", "/etc/boxe/oidc", "file with OIDC_CLIENT_ID= and OIDC_CLIENT_SECRET=")
		showVersion = flag.Bool("version", false, "print the version and exit")
		dumpDB      = flag.String("dump-db", "", "write a consistent copy of the database to this file (for backups), then exit")
		revoke      = flag.String("revoke", "", "end every web session of this email (when someone leaves the team), then exit")
		vmUser      = flag.String("vm-user", "boxe-vm", "unprivileged user the hypervisors run as")
		vmMem       = flag.String("max-vm-mem", "8G", "most RAM a VM may have")
		userMem     = flag.String("max-user-mem", "16G", "most RAM a member's awake VMs may have together")
		userVMs     = flag.Int("max-user-vms", 10, "most VMs a member may have")
		hostMem     = flag.String("max-host-mem", "", "most RAM all awake VMs may have together; idle VMs go to sleep to make room. Empty: the host's RAM less 10% (at least 1G); 0: no limit. More than the host's RAM only with swap or zram on the host")
		minFree     = flag.Int64("min-free-gb", 20, "refuse new VMs when the pool has less free space (GB)")
		sleepDir    = flag.String("sleep-dir", "", "where sleeping VMs keep their memory, e.g. /boxe/sleep (a ZFS dataset); empty: VMs never sleep")
		sleepAfter  = flag.Duration("sleep-after", 0, "put a VM to sleep after this long unused (no SSH or web connection, little CPU and traffic), e.g. 30m; 0: never")
		llmPort     = flag.Int("llm-port", 2998, "port of the LLM gateway on the VMs' network, which adds the members' API keys (ssh boxe llm); 0 to disable")
		powerOffVM  = flag.String("power-off", "", "internal, run by systemd: shut down the VM behind this API socket (hypervisor pid in $MAINPID)")
		front       = flag.Bool("front", false, "run as boxe-front: hold the SSH and web connections of users (-ts-hostname, -listen, -http), so that restarting boxed does not drop them; needs -sockets")
		sockets     = flag.String("sockets", "", "directory of the sockets between boxed -front and boxed, e.g. /run/boxe/front; empty: boxed holds the connections itself")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if *powerOffVM != "" {
		pid, err := strconv.Atoi(os.Getenv("MAINPID"))
		if err != nil {
			return // the hypervisor has ended by itself (it went to sleep)
		}
		if err := powerOff(*powerOffVM, pid, powerOffWait); err != nil {
			log.Fatal(err)
		}
		return
	}
	log.SetFlags(0)
	if *front {
		httpListen := *httpAddr
		if *domain == "" {
			httpListen = ""
		}
		runFront(*sockets, *stateDir, *tsName, *listen, httpListen)
		return
	}

	store, err := openStore(*stateDir + "/boxe.db")
	if err != nil {
		log.Fatal(err)
	}
	if *dumpDB != "" {
		if err := store.Dump(*dumpDB); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *revoke != "" {
		if err := store.Logout(*revoke, time.Now()); err != nil {
			log.Fatal(err)
		}
		log.Printf("web sessions of %s ended", *revoke)
		return
	}
	vmKey, err := os.ReadFile(*hostKey)
	if err != nil {
		log.Fatal(err)
	}
	keys := &Keys{usersFile: *usersFile, store: store}
	keys.Refresh()

	hostCA, err := loadHostKey(*stateDir + "/host_ca_ed25519")
	if err != nil {
		log.Fatal(err)
	}
	u, err := user.Lookup(*vmUser)
	if err != nil {
		log.Fatalf("-vm-user: %v (create it: useradd --system --no-create-home --shell /usr/sbin/nologin %s)", err, *vmUser)
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	var limits Limits
	for _, l := range []struct {
		flag string
		to   *int
	}{{*vmMem, &limits.VMMem}, {*userMem, &limits.UserMem}} {
		if *l.to, err = memMiB(l.flag); err != nil {
			log.Fatal(err)
		}
	}
	limits.UserVMs = *userVMs
	if limits.HostMem, err = hostMemLimit(*hostMem, meminfo("MemTotal")); err != nil {
		log.Fatalf("-max-host-mem: %v", err)
	}
	name := *tsName
	if name == "" {
		name = "boxe"
	}
	webDomain := *domain
	if *httpAddr == "" {
		webDomain = ""
	}
	b := &Box{store: store, keys: keys, limits: limits, name: name, sleepAfter: *sleepAfter,
		backupConf: "/etc/boxe/backup.conf", backupLast: *stateDir + "/backup-last",
		backupStatus: *stateDir + "/backup-status.json", hv: &Hypervisor{
			VMUser: *vmUser, VMUserID: uid, VMGroupID: gid, MinFree: *minFree << 30,
			BaseSnapshot: *base, Dataset: *dataset, Kernel: *kernel,
			HostPubKey: string(vmKey), HostKeyPath: strings.TrimSuffix(*hostKey, ".pub"),
			StateDir: *stateDir, ConfigDir: *stateDir + "/config", SleepDir: *sleepDir, HostCA: hostCA,
			SSHSuffix: *sshSuffix, WebDomain: webDomain,
			Boxed: selfPath(),
		}}
	if *sockets != "" {
		b.front = &frontClient{sock: filepath.Join(*sockets, frontSock)}
	}
	b.diskWarn = *diskWarn
	b.loadDefault()
	if *updatesRepo != "" {
		from, to, err := updateHours(*hours)
		if err != nil {
			log.Fatal(err)
		}
		b.updates = &Updates{Repo: *updatesRepo, Script: *buildBase, Client: &http.Client{Timeout: time.Minute}, From: from, To: to}
	}
	// The VMs' network, as boxe-net.service made br0 (BOXE_SUBNET).
	if err := vmNetFromBridge(); err != nil {
		log.Fatal(err)
	}
	if err := b.hv.checkSetup(exec.LookPath); err != nil {
		log.Fatal(err)
	}

	if *llmPort != 0 {
		llmAddr := net.JoinHostPort(gatewayIP(), strconv.Itoa(*llmPort))
		if ln, err := net.Listen("tcp", llmAddr); err != nil {
			log.Printf("LLM gateway off: %v", err)
		} else {
			b.llm = newGateway(store, llmAddr)
			b.hv.LLMGateway = b.llm.URL()
			srv := &http.Server{Handler: b.llm, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, ConnContext: b.llm.ConnContext}
			go func() {
				log.Printf("LLM gateway stopped: %v", srv.Serve(limitListener(ln, newLimiter(vmConns, 16*vmConns))))
			}()
		}
	}

	go b.RefreshLoop(10 * time.Minute)

	// Bring back VMs after a host reboot.
	vms, err := store.List("")
	if err != nil {
		log.Fatal(err)
	}
	for _, v := range vms {
		if err := b.hv.Start(v); err != nil {
			log.Printf("start %s: %v", v.Name, err)
		}
	}
	// For the VMs, on the gateway: integrations and DNS (integrations.go, dns.go).
	d := &DNS{Suffix: *sshSuffix, Domain: webDomain, Upstream: splitList(*dns), Closed: b.dnsClosed}
	pc, err := net.ListenPacket("udp", gatewayIP()+":53")
	if err != nil {
		log.Fatal(err)
	}
	go func() { log.Fatal(d.ServeUDP(pc)) }()
	for port, serve := range map[string]func(net.Listener) error{"53": d.ServeTCP, "80": b.proxy().Serve} {
		ln, err := net.Listen("tcp", gatewayIP()+":"+port)
		if err != nil {
			log.Fatalf("%v (if a server on this host, like the TLS proxy, listens on port %s of every address, bind it to the host's own addresses)", err, port)
		}
		go func() { log.Fatal(serve(limitListener(ln, newLimiter(vmConns, 16*vmConns)))) }()
	}
	go b.ReapLoop(time.Minute)
	if b.updates != nil {
		go b.UpdateLoop(10*time.Minute, 24*time.Hour)
	}
	go b.SleepLoop(time.Minute)
	if *sleepDir != "" {
		go b.WakeLoop(15 * time.Second)
		go b.wakeKeptAwake()
	}

	var web *Web
	if webDomain != "" {
		if *org == "" && *emailDoms == "" {
			log.Fatal("-domain needs -oidc-org or -oidc-email-domains: who may log in")
		}
		web, err = newWebFromFiles(WebConfig{Domain: *domain, Issuer: *issuer, OrgID: *org, EmailDomains: splitList(*emailDoms)},
			*oidcFile, *stateDir+"/web_secret", store)
		if err != nil {
			log.Fatal(err)
		}
		web.vmLock = &b.mu
		web.health = b.problems
		web.state = b.vmState
		if *sleepDir != "" {
			web.wake = func(name string) error { return b.wake("", name) }
		}
		web.busy = b.busy
		web.ownerEmail = keys.Email
		b.panel(web)
		b.api(web)
		web.shell = func(ctx context.Context, v VM, session string, cols, rows int) (vmTerm, error) {
			return b.openShell(ctx, web, v, session, cols, rows)
		}
		if *sockets == "" {
			go func() { log.Fatal(http.ListenAndServe(*httpAddr, web)) }()
		}
	}
	if *sockets != "" {
		if _, err := serveBackend(b, web, *sockets); err != nil {
			log.Fatal(err)
		}
		log.Printf("boxed %s: %d VMs, connections held by boxed -front", version, len(vms))
		select {}
	}

	srv := b.server()
	signer, err := loadHostKey(*stateDir + "/boxed_host_ed25519")
	if err != nil {
		log.Fatal(err)
	}
	srv.AddHostKey(signer)

	lns := sshListeners(*stateDir, *tsName, *listen)
	for _, ln := range lns[1:] {
		go func() { log.Fatal(srv.Serve(ln)) }()
	}
	log.Printf("boxed %s: %d VMs, listening on %d addresses", version, len(vms), len(lns))
	log.Fatal(srv.Serve(lns[0]))
}

// sshListeners are where users ssh to: the tailnet node tsName (its state
// in stateDir/tsnet), and listen.
func sshListeners(stateDir, tsName, listen string) []net.Listener {
	var lns []net.Listener
	if listen != "" {
		ln, err := net.Listen("tcp", listen)
		if err != nil {
			log.Fatal(err)
		}
		lns = append(lns, ln)
	}
	if tsName != "" {
		ts := &tsnet.Server{
			Hostname: tsName,
			Dir:      stateDir + "/tsnet",
			AuthKey:  readAuthKey(),
			Logf:     func(string, ...any) {},
		}
		ln, err := ts.Listen("tcp", ":22")
		if err != nil {
			log.Fatal(err)
		}
		lns = append(lns, ln)
	}
	if len(lns) == 0 {
		log.Fatal("nothing to listen on")
	}
	return lns
}

// vmConns is how many connections a VM may keep open to each of boxed's
// listeners on the gateway (DNS, integrations, LLM gateway): one VM cannot
// take the host's memory or file descriptors.
const vmConns = 64

// readAuthKey is only needed for the first login of the tsnet node.
func readAuthKey() string {
	b, err := os.ReadFile("/etc/boxe/ts-authkey")
	if err != nil {
		return os.Getenv("TS_AUTHKEY")
	}
	return strings.TrimSpace(string(b))
}

func loadHostKey(path string) (ssh.Signer, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		_, sk, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		block, err := gossh.MarshalPrivateKey(sk, "boxe")
		if err != nil {
			return nil, err
		}
		b = pem.EncodeToMemory(block)
		if err := os.WriteFile(path, b, 0o600); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return gossh.ParsePrivateKey(b)
}

// newWebFromFiles reads the OIDC client and the cookie secret, which is
// created on first start.
func newWebFromFiles(cfg WebConfig, oidcFile, secretFile string, store *Store) (*Web, error) {
	b, err := os.ReadFile(oidcFile)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "OIDC_CLIENT_ID":
			cfg.ClientID = v
		case "OIDC_CLIENT_SECRET":
			cfg.ClientSecret = v
		}
	}
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New(oidcFile + ": missing OIDC_CLIENT_ID or OIDC_CLIENT_SECRET")
	}
	cfg.Secret, err = os.ReadFile(secretFile)
	if errors.Is(err, os.ErrNotExist) {
		cfg.Secret = make([]byte, 32)
		rand.Read(cfg.Secret)
		err = os.WriteFile(secretFile, cfg.Secret, 0o600)
	}
	if err != nil {
		return nil, err
	}
	return NewWeb(cfg, store), nil
}

func splitList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// selfPath is how systemd can run this program again: the path it was
// started with (the stable link, not the versioned file it points to).
func selfPath() string {
	if filepath.IsAbs(os.Args[0]) {
		return os.Args[0]
	}
	return ""
}
