<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="site/assets/logo-reverse.svg">
    <img src="site/assets/logo.svg" alt="boxe" height="56">
  </picture>
</h1>

**Your box, elevated.**

A small data center for you and your agents, on hardware you already own.
Create a full Linux machine over SSH in about a second; it gets its own HTTPS
address behind your team's login. boxe is a
self-hosted take on [exe.dev](https://exe.dev): one Go daemon (`boxed`) on
one Linux host with KVM and ZFS, and a small companion (`boxed -front`) that
keeps users' connections open while `boxed` restarts.

[boxe.dev](https://boxe.dev) · [Install](#install) · [Security model](#security-model) · [Changelog](CHANGELOG.md)

```
$ ssh boxe new
quick-fox ready in 0.8 s

  ssh quick-fox.boxe

  IP 10.42.0.17, 2 CPU, 2G RAM

$ ssh quick-fox.boxe          # a full Ubuntu VM: sudo, Docker, persistent disk
$ open https://quick-fox.boxe.example.com          # port 8000, behind team login
$ open https://quick-fox--3000.boxe.example.com    # any port 3000-9999
```

"Ready" means the VM's SSH server answers. It is measured by `boxed` from the
moment the command arrives, on our test host: an 8-vCPU VM with nested
virtualization on a Ryzen 9 8945HS. Typical runs take 0.7 to 1.0 s; a cold
cache or a busy host takes up to 2.5 s.

boxe is a small internal tool made public. It runs one host, with no high
availability, and it is not a multi-tenant cloud. Read [Security model](#security-model)
before you trust it with anything.

## How it works

```
             ssh boxe <command>, ssh <vm>.boxe          https://<vm>.boxe.example.com
                       │ (Tailscale)                        │
                       ▼                                    ▼
 host     ┌───────────────── boxe-front ───────────────────── TLS proxy (Caddy, ...)
          │ holds the connections: SSH, jumps, WebSockets │
          └──────────────── unix sockets ─────────────────┘
          ┌──────────────────── boxed ────────────────────┐
          │ SSH commands, who may reach which VM          │  web: OIDC login, proxy to VM ports
          │ VM lifecycle, SQLite                          │
          └───────────────────────────────────────────────┘
             │ ZFS clone (instant)      │ cloud-hypervisor per VM (unprivileged, sandboxed)
             ▼                          ▼
          zvol per VM  ◄────────── microVM ── tap ── br0 10.42.0.0/16 ── NAT ── internet
          config disk (read-only tar: hostname, SSH keys) ─► applied by boxe-init in the VM
```

- **VMs** are [Cloud Hypervisor](https://www.cloudhypervisor.org) microVMs
  booting a shared kernel binary directly (no firmware, no bootloader). Each
  VM boots its own copy of it.
- **Disks** are ZFS clones of a base image snapshot, so creating one is instant.
  The base image, *boxeuntu*, is exe.dev's [exeuntu](https://github.com/boldsoftware/exeuntu)
  plus a thin layer (`image/`).
- **Configuration** (hostname, machine-id, SSH host key and certificate,
  authorized keys) travels as a small read-only second disk. `boxe-init`, the
  VM's PID 1, applies it before systemd starts. The host never mounts a VM's
  disk, so it never parses data a VM wrote.
- **SSH is the CLI.** Users are GitHub usernames in `/etc/boxe/users`, and
  their keys come from `github.com/<user>.keys`. `ssh <vm>.boxe` goes through
  `boxed` as a jump host, only to the user's own VMs. VM host keys are signed
  by `boxed`, so one `@cert-authority` line in `known_hosts` trusts every VM.
- **HTTPS**: a TLS proxy in front sends `<domain>` and `*.<domain>` to `boxed`.
  `boxed` logs users in with OIDC, gives every VM host its own session cookie,
  and proxies to the VM with the user's email in `X-Box-Email`.
- **Deploys keep connections.** `boxed -front` (the `boxe-front` unit) is
  the SSH server users talk to and the web server behind the TLS proxy. It
  decides nothing: `boxed` says whose key it is, runs the commands, checks
  every request and opens every connection to a VM, then hands the open
  connection over (its file descriptor, on a unix socket only root can
  reach), and the front copies the bytes from then on. A deploy restarts
  `boxed` only: `ssh <vm>.boxe` sessions, `-L` forwards and WebSockets (the
  agent, the desktop, apps) go on, and web requests made meanwhile wait a
  moment for it. `ssh boxe` commands, the prompt and other web requests in
  progress end. The front counts the connections it pipes to each VM, for
  sleep. It changes rarely and restarts only on purpose.
- **Network**: VMs reach the internet, the host's public addresses
  included, as anyone out there does: `https://<domain>`, other VMs' and
  their own addresses work from inside. They cannot reach each other
  directly, the host's private addresses (but for `boxed`'s DNS,
  integrations and LLM gateway on the gateway), `boxed`'s web port,
  private networks, the tailnet or cloud metadata. Each tap may only send
  with its own MAC and IP.
- **Sleep**: with `-sleep-after`, a VM nobody uses (no SSH or web connection,
  little CPU and network) goes to sleep: Cloud Hypervisor saves its memory to
  `-sleep-dir` and exits, freeing RAM and CPU. The next `ssh <vm>.boxe` or web
  request wakes it up where it was, in about half a second: the memory it
  was using is read back from disk, about a second per GB. Cron jobs
  and systemd timers still run: before the VM goes to sleep, `boxe-agent`
  tells `boxed` what is scheduled in it, and `boxed` wakes it up a minute
  before the next job and puts it back to sleep a couple of minutes after.
  Only what users added counts (their crontabs and timers, not Ubuntu's
  daily ones), and an idle VM with a job due within 10 minutes stays awake.
  `ls` shows when a sleeping VM wakes up next. `keep-awake` is for servers
  that must answer without the wake-up delay. Only awake
  VMs count against a member's RAM (`-max-user-mem`): waking one up puts
  their other idle VMs to sleep if needed, the longest unused first.
  All awake VMs also share the host's RAM (`-max-host-mem`, by default the
  host's RAM less 10%): a new or waking VM puts to sleep anyone's VM that
  has had no connection and no work for 5 minutes, or is refused.
- **Fork**: `ssh boxe fork` pauses a VM for a moment, saves its disk and
  memory together, and restores the copy from them. `boxe-agent` in the copy
  (over vsock) then applies the copy's own name, keys, MAC and IP address.
- **Agent**: every VM has [Shelley](https://github.com/boldsoftware/shelley)
  at `https://<vm>--agent.<domain>`, for its owner (and the members with access,
  below) only. It uses the API keys
  of its owner's account (below), or models and keys added in Shelley itself.
  `--agent <prompt>`, last on the line of `new`, `cp` or `fork`, starts a
  conversation in the new VM and prints its link.
- **LLM gateway**: each member saves their own Anthropic and OpenAI API keys
  once, with `ssh boxe llm set anthropic`, and all their VMs use them. The
  keys stay on the host: VMs call the gateway (`-llm-port`, on the bridge
  address), which knows the VM by its address, puts the owner's key in the
  request and counts the tokens of the answer, streams included. Login shells
  in the VM get `ANTHROPIC_BASE_URL`/`OPENAI_BASE_URL` and a placeholder
  `*_API_KEY`, so SDKs and Claude Code work as they are. Shelley, Codex,
  OpenCode and pi are set up for it by the image (`boxeuntu configure`, at
  boot and when the owner adds or removes a key), for the providers the owner
  has a key for; a config file the user changed is left alone. A request with a key of its own passes through as it is
  (and is counted). For streamed Chat Completions the gateway asks OpenAI for
  the final chunk with the tokens (`stream_options.include_usage`), unless
  the request says otherwise. `ssh boxe llm usage` shows tokens and estimated cost per
  VM and model; members never see each other's keys or usage. There is no
  shared team key and no limit on spending: each member pays their own
  provider bill.
- **Desktop**: every VM has a desktop with Google Chrome at
  `https://<vm>--desktop.<domain>`, for its owner (and the members with
  access) only, streamed by [voxl](https://github.com/tembo/voxl): it follows
  the size of your window, plays its sound, shares the clipboard both ways
  and moves files (the button at the top right). It starts on first use.
  Agents in the VM use it with `DISPLAY=:1`.
- **Browser use**: agents drive that Chrome with
  [browse](https://github.com/anomalyco/browse), so you see the tabs they
  open and can take over, for example to log in. Claude Code, Codex, OpenCode
  and pi in the VM get its MCP tools (`browse`); the first use starts the
  desktop. browse and its extension come with the image, at the same
  version: nothing is downloaded from the Chrome Web Store.
- **Computer use**: agents can also see and drive the desktop themselves.
  Claude Code, Codex, OpenCode and pi in the VM get an MCP tool, `computer`;
  Shelley and scripts use the `boxe-computer` command (`boxe-computer
  screenshot --out /tmp/screen.png`, `boxe-computer left_click 640 400`).
  From outside, for the same people as the desktop:
  `ssh boxe computer <vm> screenshot > screen.png`, then
  `ssh boxe computer <vm> left_click 640 400`, `... type hello`,
  `... key ctrl+l`. Coordinates are pixels of the last screenshot, which is
  scaled to fit 1280x800 (`--full` for the real size); after the screen
  changes size, take a new one. The desktop starts by itself.
- **Terminal**: `https://<vm>--term.<domain>` is a terminal in the VM in the
  browser (ghostty-web), for its owner and the members with access, with no
  SSH client to set up. It attaches to the VM's `scroll` session (`main`,
  or `?s=<name>` for another), the same one `scroll` opens over SSH: close
  the tab, or let boxed restart, and the shell keeps running; the page
  reconnects to it by itself.
- **Share links**: `ssh boxe share <vm> [port]` prints a link that shows that
  port of the VM to anyone who has it, without logging in. `unshare` makes
  the VM's links stop working; deleting the VM does too.
- **Public address**: `ssh boxe public <vm> [port]` opens one port of the
  VM (8000 by default) to anyone at its usual address, `https://<vm>.<domain>`
  or `https://<vm>--<port>.<domain>`, without logging in, until
  `ssh boxe private <vm>`. Only one port of a VM is public at a time; the
  others, the terminal, the agent and the desktop still need a login. `ls`
  and the panel show it. A member who wants to be known there opens
  `/__boxe/login` on that address. `private` closes only the public
  address: share links keep working until `unshare`.
- **Access**: `ssh boxe access <vm> add <member>` lets another member use a
  VM as its owner does: SSH, `exec`, waking it up, the agent, the desktop
  and `computer`; `add team` lets in every member, `rm` takes access away, `access <vm>`
  shows who has it. The VM shows up in their `ls` and panel. Managing it
  (`rm`, `restart`, `ttl`, `share`, `public`, `egress`, integrations, `cp`) stays the
  owner's. Inside the VM, sshd asks boxed for the keys that may log in
  (`AuthorizedKeysCommand` on the bridge address, the VM known by its
  address), so access given or taken away counts at the next login, and a
  member who leaves the team loses it. VMs made before this feature lack that
  setting: copy them (`cp`) to get it. Copies do not inherit access.
- **Integrations**: API keys stay on the host. A member adds one
  (`ssh boxe "integrations add http stripe --target https://api.stripe.com
  --header 'Authorization: Bearer ...'"`, the whole command in quotes so
  the header reaches boxe in one piece, or `-` instead of a value to read
  it from stdin) and attaches it to their VMs (`integrations attach stripe
  all`: every VM of theirs, those made later too); in those VMs
  `curl http://stripe.int.boxe/v1/customers` goes through `boxed`, which
  adds the header on the way out. `boxed` knows the VM by its address and
  answers 403 to any VM the integration is not attached to. A `github`
  integration (a personal access token, optionally `--read-only`: fetch
  but no push, only GET to the API) serves `git clone
  http://github.int.boxe/OWNER/REPO` and the API at
  `http://github.int.boxe/api/`; a VM has at most one. Copies keep their
  source's integrations. `boxed` is the VMs' DNS server: it answers
  `*.int.<ssh-suffix>` and forwards the rest to `-dns`.
- **Egress**: `ssh boxe egress <vm> integrations` cuts a VM off the
  internet: it reaches only its integrations, and its DNS answers only
  their names. `ssh boxe egress <vm> all` opens it again. Copies keep it.
  The models stay reachable through the LLM gateway, with only tools that
  run in the VM: no web search, web fetch, MCP servers or code run at the
  provider, no search models, no images or documents fetched from a URL,
  and only the messages, chat completions, responses and embeddings
  endpoints.
- **Images**: besides the default image, admins can build others on the host
  (for example `image/laravel/`, with PHP, Composer and Node).
  `ssh boxe images` lists them, with the date of their newest version and
  the boxe release it was built from, and `ssh boxe new --image laravel`
  starts from the newest version.
- **Panel**: `https://<domain>`, behind team login, lists your VMs and those you
  may use (all of them for an admin) with their emoji, comment, links and usage; it filters
  them as you type (`/` to start), shows only yours, the running, sleeping or public ones,
  sorts them by name, age or usage and groups them by owner or state, and keeps all of
  that in the address. It has charts of their CPU, RAM
  and disk over the last hour, 24 hours, 7 or 30 days, and shows your account: the SSH keys
  boxe lets in, how to set up SSH, and logging out everywhere. Members make
  new VMs there and copy theirs. The owner of a VM, and an admin, can read
  its console (and follow it as it prints), set its comment and emoji, resize it, restart it
  or delete it (typing its name), and its owner can put it to sleep and attach their
  integrations to it. The Integrations page lists a member's integrations (never their
  secrets) with what to type in a VM to use each, adds them (an HTTP API, a Slack,
  Discord or Basecamp webhook, Stripe, Resend, GitLab or GitHub), attaches them to one
  VM or to all, and deletes them; it also shows their model keys and subscriptions and
  what their VMs used in the last 30 days. Everything else is done over SSH. Every action shows the `ssh boxe` command that does the
  same, and the panel runs exactly that command. Admins also get a page about the host: what `/healthz`
  would complain about, CPU, RAM and disk, the team with their keys and VMs
  (and since when GitHub fails to give a member's keys, if it does), and the
  last backup run with the space the backups take. Numbers, states and the
  last hour's charts update by themselves every 10 seconds while the page is
  open.

## Commands

```
ssh boxe new [name]                        create a VM (--cpu 2 --mem 2G --ttl 2h --image <name>)
ssh boxe ls [-a]                           your VMs, those you may use, what they use (-a: everyone's)
ssh boxe rm <name>                         delete a VM (an admin: anyone's)
ssh boxe cp <name> [new-name]              copy a VM, even a running one (--cpu, --mem: another size)
ssh boxe fork <name> [new-name]            copy a running VM with its memory
ssh boxe ttl <name> <2h|3d|off>            delete a VM by itself after a while
ssh boxe restart <name>                    power a VM off and on again (an admin: anyone's)
ssh boxe stop <name>                       turn a VM off: it stays off until you restart it (an admin: anyone's)
ssh boxe resize <name> --cpu N --mem SIZE  change a VM's CPUs or RAM: it restarts, its disk stays (an admin: anyone's)
ssh boxe sleep <name>                      put a VM to sleep now
ssh boxe wake <name>                       wake a VM up (connecting does too)
ssh boxe keep-awake <name> on|off          never put this VM to sleep
ssh boxe comment <name> [text]             say what a VM is for, shown in the panel (no text: none)
ssh boxe emoji <name> [emoji]              mark a VM with an emoji in the panel (none: no emoji)
ssh boxe share <name> [port]               a link to the VM for anyone (port 8000)
ssh boxe unshare <name>                    make the VM's links stop working
ssh boxe public <name> [port]              open the VM's address to anyone, no login (port 8000; an admin: anyone's)
ssh boxe private <name>                    make the VM's address need a login again (share links stay)
ssh boxe access <name> [add|rm <member>]   let other members use a VM (or every member: team)
ssh boxe exec <name> <command>             run a command in a VM and print what it printed
ssh boxe computer <name> <action> [args]   drive the VM's desktop: screenshot, left_click, type, key...
ssh boxe egress <name> all|integrations     let the VM reach the internet, or only its integrations
ssh boxe integrations                      your integrations: API secrets your VMs use without seeing them
ssh boxe integrations add http <name> --target <url> [--header 'Name: value']
ssh boxe integrations add github <name> --token <token> [--read-only]
ssh boxe integrations rm <name>
ssh boxe integrations attach|detach <name> <vm|all>
ssh boxe images                            images to start a VM from
ssh boxe images prune                      an admin: delete now the old images no VM uses
ssh boxe images update                     an admin: download now a newer official image, if any
ssh boxe images default <version>          an admin: the image new VMs start from without --image
ssh boxe llm                               your API keys for the models (all your VMs use them)
ssh -t boxe llm set <anthropic|openai>     add or change a key: it is asked for, without showing it
ssh boxe llm set <claude|chatgpt>          your own Claude or ChatGPT subscription, for Claude Code and Codex
ssh boxe llm rm <provider>                 remove a key or a subscription
ssh boxe llm usage [--days 30]             tokens and estimated cost of your VMs, per model
ssh boxe token new [--label x] [--exp 30d] [--cmds ls,new]
                                           a token for the HTTPS API, shown once
ssh boxe token ls                          your tokens (never the tokens themselves)
ssh boxe token rm <id|label>               delete a token
ssh boxe whoami                            your GitHub username, as boxe knows you
ssh boxe ssh-config                        config for ~/.ssh/config
ssh boxe known-hosts                       line for ~/.ssh/known_hosts
```

Add `--json` to a VM command for output a program can read: `ls` and
`images` print a list (`images prune` what it removed), `new`, `cp`, `fork`, `resize`, `ttl`, `keep-awake`, `comment`, `emoji` and `egress` the VM, `integrations` a list,
`share` the link, `public` the address, the others the VM's name and new status, and errors
`{"error": "..."}`.

`ls` shows what each VM uses: CPU over the last minute (100% is one core),
the RAM it takes on the host and the space its disk takes in the pool.
Memory that programs in the VM return to its system goes back to the host,
usually within seconds (a VM started before v0.11.0 does it from its next `restart`; waking up is
not enough). What the VM's own system keeps as disk cache does not: it is
taken on the host all the same. To see what programs use,
run `free -h` in the VM; a VM that needs less RAM than it has can be
given less with `resize`.

`stop` turns a VM off: it keeps its disk, name and address, takes no RAM,
and nothing wakes it up, not even a reboot of the host. `restart` turns it
on again. A VM turned off from inside (`sudo poweroff`) stays off the same
way. A sleeping VM that is stopped forgets its memory.

`resize` powers the VM off and boots it again with the new CPUs and RAM:
programs restart, the disk, name, address and links stay. A sleeping VM
boots afresh, without its memory. A fork keeps its source's CPUs and RAM.

`ssh boxe "cp base task1 --agent fix the login bug, don't touch the API"`:
everything after `--agent` is the prompt, as typed. Quote the whole command
when the prompt has characters your shell would read, like an apostrophe.

`ssh boxe exec <name> <command>` is `ssh <name>.boxe <command>` for programs
and the API: the command runs as `boxedev`, the VM wakes up first if it
sleeps, it may run for 5 minutes, and boxe exits with its exit status. The
rest of the line goes to the VM's shell as typed, `--json` included.

`ssh boxe computer <name> <action> [args]` takes the actions of Anthropic's
computer use tool: `screenshot [--full]`, `zoom X0 Y0 X1 Y1`,
`left_click|right_click|middle_click|double_click|triple_click [X Y] [--mod ctrl+shift]`,
`left_click_drag X0 Y0 X1 Y1`, `mouse_move X Y`, `left_mouse_down`,
`left_mouse_up`, `cursor_position`, `scroll up|down|left|right [N] [X Y]`,
`type TEXT`, `key COMBO... [--repeat N]`, `hold_key COMBO SECONDS` and
`wait SECONDS` (`left-click` works too). A screenshot is a PNG on stdout
(boxe refuses to print it on a terminal); with `--json` every action prints
JSON, the screenshot as base64. Everything after `type` is the text, as
typed, a `--json` at its end included. VMs made from an older image have no
`boxe-computer`: boxe says so and exits with status 3.

`ssh boxe` alone, from a terminal, opens a prompt: type the commands
without `ssh boxe`, with history and tab completion of commands and of your
VM names. `exit` or ctrl-d leaves it. From a script, `ssh boxe` prints the
help instead.

`ssh -t boxe llm set anthropic` asks for the key without showing it (without
`-t` your terminal shows what you paste);
`ssh boxe llm set anthropic < key.txt` reads it from a file. boxe checks it
with the provider before saving it. Costs are estimated from list prices
known to boxe (`?` for other models): the provider's bill is what counts.

Members can also use their own Claude or ChatGPT subscription, for their own
VMs only, as personal use of Claude Code and Codex. The login stays on the
host and the gateway signs the agents' requests in, as with the keys:

- Claude: run `claude setup-token` on your computer, then
  `ssh -t boxe llm set claude` and paste the token. Claude Code in your VMs
  uses the subscription, even with an Anthropic key in the account
  (`boxeuntu configure` sets it in `~/.claude/settings.json`); other
  programs, and Shelley, keep using the key. OpenCode can use it through
  Claude Code: connect its Claude Agent provider once in the VM
  (`opencode auth login claude-agent`, or `/connect` in OpenCode) and pick a
  `claude-agent/...` model.
- ChatGPT: sign in to Codex for boxe alone, in a folder of its own, and give
  boxe that login: `export CODEX_HOME=$(mktemp -d); codex login --device-auth`,
  then `ssh boxe llm set chatgpt < $CODEX_HOME/auth.json`. boxe refreshes
  the login from then on, and a copy elsewhere stops working: never give it
  your usual `~/.codex/auth.json`. Codex in your VMs uses the subscription.

`ssh boxe llm usage` counts what the subscriptions were used for, without a
cost.

Once per computer: `ssh boxe ssh-config >> ~/.ssh/config` and
`ssh boxe known-hosts >> ~/.ssh/known_hosts`.

## HTTPS API

Every command also works over HTTPS: POST the command line, as typed after
`ssh boxe`, to `https://<domain>/exec` with a token.

```
$ ssh boxe token new --label ci --exp 90d --cmds ls,new,exec
$ curl -X POST https://boxe.example.com/exec -H "Authorization: Bearer boxe_..." -d 'new --json'
$ curl -X POST https://boxe.example.com/exec -H "Authorization: Bearer boxe_..." -d 'exec quick-fox uptime'
$ curl -X POST https://boxe.example.com/exec -H "Authorization: Bearer boxe_..." -d 'computer quick-fox screenshot' -o screen.png
```

- The command runs as the token's member, as over SSH, and the answer is
  what it printed (`text/plain`; a screenshot `image/png`). Add `--json`
  for JSON.
- Status: 200 when it worked; 400 when boxe refused it (a mistake, a VM
  that is not yours) and 500 when it failed on the host, with the error as
  the body; 401 without a valid token, 403 when the token may not run that
  command or its member left the team. `exec` and `computer` answer 422
  when the command in the VM failed, and `X-Exit-Status` has its exit
  status.
- Tokens last 30 days unless `--exp` says otherwise (at most 365 days).
  `--cmds` limits what they may run (`computer` can open a terminal on the
  desktop: it is as strong as `exec`). They never make, list or delete
  tokens: that is done over SSH only. boxe keeps only a hash of each token,
  so a lost token cannot be shown again: make another.
- Removing someone from `/etc/boxe/users` stops their tokens at once.
- The API takes no cookies, only the token: pages of VMs cannot use it
  with a member's browser.

## Security model

- **Members trust each other on the web.** Any logged-in member can reach
  any VM over HTTPS; SSH is for the owner and the members they gave access
  to. Apps in VMs get `X-Box-Email` from
  `boxed`, which strips any `X-Box-*` header a client sends. VMs are not
  reachable any other way, so the header can be trusted inside the VM. Apps
  must still protect themselves against CSRF from other VMs' pages.
- **Share links show one port to anyone who has them.** A visitor's
  requests carry no `X-Box-Email`, so an app that trusts the header treats
  them as anonymous. Links are random, work only on their own host and
  port, and stop working with `unshare` or when the VM is deleted; a
  visitor who opened one keeps a cookie for 7 days, checked against the
  link at every request.
- **A public port is open to anyone, as anonymous.** `public` serves one
  port of the VM to whoever opens its address, without the login. These
  requests carry no `X-Box-Email` either (one a visitor sends is dropped),
  so an app that trusts the header treats them as anonymous; members are
  known only after `/__boxe/login` on that address. Other ports, the
  terminal, the agent and the desktop keep the login. Only the owner or an
  admin opens or closes it; a new VM with the same name, or a copy, is not
  public. `private`, like `unshare`, stops new requests: a page already
  loading, or a WebSocket already open, goes on until it ends.
- **Only WebSocket upgrades reach a VM.** After an upgrade boxed no longer
  sees the requests on that connection, so it refuses any other protocol
  (such as `h2c`), whose requests could carry a forged `X-Box-Email`.
- **The terminal, the agent and the desktop are for who may use the VM.**
  They are a shell in the VM, like SSH. boxed serves them only to the member whose
  email is next to the GitHub username of the VM's owner, or of a member
  with access, in `/etc/boxe/users`, and refuses requests that change
  something, and WebSockets, unless they come from their own page, so other
  VMs' pages cannot drive them with that member's session.
- **Access is a shell, with the owner's credentials.** A member with access
  to a VM sees everything in it, and what runs there uses the owner's model
  keys and integrations and counts against the owner's limits. Give it to
  people you would hand your laptop to.
- **The panel's actions come only from the panel.** VM pages are on the
  same site as `https://<domain>`, so the browser sends them the panel's
  cookie too. Creating, copying, restarting or deleting a VM is a POST that
  boxed accepts only from the panel's own origin and with a token bound to
  the session, which VM pages cannot read; the owner, or an admin, must type
  the VM's name to delete it.
- **VM pages stay out of shared caches.** boxed marks every answer from a
  VM `Cache-Control: private` and drops the headers meant for CDNs, so a
  CDN in front (Cloudflare caches `.js` and `.css` by default) never hands
  a page behind the login to someone else. Public ports too: a member's
  page there may differ from a visitor's, so every answer also has
  `Vary: Cookie` and the browser does not show one in place of the other.
- **VMs are untrusted.**
  - Each runs in its own Cloud Hypervisor process. The process runs as an
    unprivileged user with no capabilities, can open only its own disks,
    and has memory and CPU limits. It sees only its own files: not the other
    VMs' config disks (with their SSH keys), control sockets or saved memory,
    nor boxed's database and settings.
  - Session cookies are host-only (`__Host-`), so a VM can neither read nor
    set another host's session.
  - A copied disk is never mounted by the host.
- **Revocation.**
  - Removing a user from `/etc/boxe/users`, or a key from GitHub, closes
    their SSH connections at the next refresh (every 10 minutes).
  - Keys cached when GitHub is down expire after 7 days.
  - Web sessions end 12 hours after the login at the identity provider.
    `/logout` ends them on every VM at once, and `boxed -revoke <email>`
    does it for someone else.
- **API keys stay on the host.** A VM can use its owner's keys through the
  gateway, but cannot read them, and cannot use anyone else's: the gateway
  takes the VM from the request's source address, which the bridge filter
  keeps each VM from forging. Keys are in boxed's database, readable by root
  only, and in its backups. Whoever has a shell in a VM can spend its
  owner's keys, as with a key saved in the VM.
- **Integrations' secrets are in the database**, in plain text, and so in
  the backups (`boxe-backup.sh` saves the database). VMs never see them:
  they only reach targets on public addresses, never the host, the LAN or
  the tailnet. A target without a header, like a Slack webhook, is itself
  the secret: `ssh boxe integrations` shows only its host. The panel adds
  an integration by running the same command with `-` for the secret and
  giving the secret as the answer it asks for, so the secret is on no
  command line, page or log line.
- **Egress `integrations` is enforced on the network**: the VM's tap may
  send only to the gateway (DNS and integrations). Every DNS query of any VM
  goes to `boxed`, whichever server it asked.
- **Copies and backups are crash-consistent**, like a disk after a power cut.
- **Not covered:** the identity provider and the TLS proxy (or the tunnel) are yours to
  secure. A hypervisor escape would still reach the host as the unprivileged
  VM user.

## Install

Tested on Ubuntu 26.04 inside a Proxmox VM with nested virtualization,
also with no public IP behind a Cloudflare Tunnel (see
[Without a public IP](#without-a-public-ip)), and on a bare metal server
(a 2012 Xeon E5-1650: VMs ready in 1.6 to 1.8 s). Bare metal is simpler:
a dedicated server (for example at Hetzner), or a spare PC at home
or in the office with hardware virtualization (VT-x or AMD-V, on in the
BIOS), an SSD and 16 GB of RAM for a few VMs awake at once. Cloud VMs work
only where nested virtualization is offered (GCP, Azure, AWS C8i/M8i/R8i).

1. **Host:** `/dev/kvm`, a ZFS pool (`zpool create boxe /dev/...`, then
   `zfs create boxe/vms`, `zfs create boxe/images` and, for sleep and fork,
   `zfs create boxe/sleep`), Docker (to download or build the image), `nftables`,
   `iptables` and `restic` (for backups). On Ubuntu:
   `apt install zfsutils-linux docker.io nftables iptables restic`.
   Cap ZFS's cache, which otherwise takes up to all the RAM the VMs need,
   e.g. to 2 GB: `echo options zfs zfs_arc_max=2147483648 >
   /etc/modprobe.d/zfs.conf` (and the same number in
   `/sys/module/zfs/parameters/zfs_arc_max` to apply it now). On a host
   that is itself a VM, give it fixed RAM, no ballooning.
2. **Cloud Hypervisor** (v54 or later; tested with v55.0, which needs a
   host kernel 6.8 or later): from its
   [release](https://github.com/cloud-hypervisor/cloud-hypervisor/releases),
   `cloud-hypervisor-static` as `/usr/local/bin/cloud-hypervisor` and
   `ch-remote-static` as `/usr/local/bin/ch-remote` (sleep and fork use it).
3. **Guest kernel:** the stable 7.3.11 from
   [kernel.org](https://kernel.org), with `kernel/config-7.3.11-boxe`.
   It builds in a few minutes:
   ```
   apt install build-essential flex bison bc libelf-dev libssl-dev
   git clone --depth 1 -b v7.3.11 https://git.kernel.org/pub/scm/linux/kernel/git/stable/linux.git
   cp kernel/config-7.3.11-boxe linux/.config
   make -C linux olddefconfig && make -C linux -j$(nproc) vmlinux
   install -D -m644 linux/vmlinux /var/lib/boxe/kernels/vmlinux-7.3.11-boxe
   ```
   That path is `boxed`'s default; a kernel elsewhere needs `-kernel`.
4. **Base image:** `boxed` downloads the official one, boxeuntu
   (`ghcr.io/16bitsrl/boxeuntu`), by itself: 10 minutes after it starts,
   then every day, or at once with `ssh boxe images update` from an admin.
   It makes an image of it with `scripts/build-base.sh`, installed as
   `/usr/local/sbin/boxe-build-base` (`scripts/deploy.sh` installs it).
   To build boxeuntu yourself instead: first `boxeuntu`, the image's tool
   for its coding agents, and `boxe-computer`, their computer tools, with
   Go (on the host, or anywhere and then copied to `image/`):
   `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o image/boxeuntu ./cmd/boxeuntu`
   and `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o image/boxe-computer ./cmd/boxe-computer`.
   Then, in the repository (so `ssh boxe images` shows what it was built from)
   `docker build --build-arg BOXE_SOURCE=$(git describe --tags --always) -t boxeuntu:<date> image/ && sudo scripts/build-base.sh boxeuntu:<date> boxeuntu-<date>`,
   and set `-image-updates=` so that no official one replaces it.
5. **Host setup:**
   - `useradd --system --no-create-home --shell /usr/sbin/nologin boxe-vm`.
   - Install `scripts/net-setup.sh` in `/usr/local/sbin`, with
     `/etc/boxe/net.conf` setting `BOXE_PROXY=<proxy IP>` if the TLS proxy is
     another machine. The VMs' network is `10.42.0.0/16` on `br0`; if that
     is in use on the host or its networks, set another one in the same file,
     e.g. `BOXE_SUBNET=10.77.0.0/16` (IPv4, from /8 to /24; a /24 holds 253
     VMs). `boxed` reads it from `br0`. If you change `BOXE_LLM_PORT`, give
     `boxed` the same `-llm-port`.
   - Generate a key pair for the host to reach VMs:
     `ssh-keygen -t ed25519 -N '' -f /etc/boxe/id_ed25519`.
   - List the team in `/etc/boxe/users` (see `scripts/users.example`): a
     GitHub username per line, then the member's email at the identity
     provider (without it they get no panel, agent or desktop), then
     `admin` for an admin.
   - Install `boxe-net.service`, `boxe-front.service` and `boxed.service`
     from `scripts/` in `/etc/systemd/system`, then
     `systemctl enable --now boxe-net` and
     `systemctl enable boxe-front boxed` (they start at the first deploy).
     Both read the settings below; `boxe-front` uses only what it listens
     on.
   - On Debian and Ubuntu, install `scripts/needrestart-boxe.conf` as
     `/etc/needrestart/conf.d/boxe.conf`: without it, package updates
     (`apt upgrade`) restart every running VM after Cloud Hypervisor was
     updated.
   - Where rsyslog copies the journal to `/var/log/syslog` (Ubuntu does),
     install `scripts/rsyslog-boxe.conf` as `/etc/rsyslog.d/10-boxe.conf`
     and restart rsyslog: the output of the VMs' hypervisors then stays in
     the journal, which limits it. Without it a hypervisor stuck in a loop
     can fill the disk of the host in minutes.
6. **Settings:** `/etc/boxe/boxed.env` (see `scripts/boxed.env.example` and
   `boxed -help`).
   - **Image:** new VMs start from the newest official boxeuntu, which
     `boxed` downloads (step 4; `-image-updates`, empty to turn it off).
     An image of your own: `-base boxe/images/<name>-<date>@base`; a
     default that is not boxeuntu is never replaced by an update.
     A download writes several GB to the host's disks:
     `-image-update-hours 1-5` keeps it to those hours of the day.
   - **Sleep and fork** are off until you set `-sleep-dir /boxe/sleep`;
     add `-sleep-after 30m` to put unused VMs to sleep.
   - **SSH:** `boxed` joins your [Tailscale](https://tailscale.com) tailnet
     by itself as the node `boxe` (`-ts-hostname`), so `ssh boxe` and
     `ssh <vm>.boxe` work from every device on it. Put an auth key in
     `/etc/boxe/ts-authkey` before the first start, or open the login link
     that `journalctl -u boxe-front` shows (the front is the node). Tailscale on the host is not needed.
     Without Tailscale, set `-ts-hostname= -listen :2222` and give members
     a `Host boxe` entry with the host's address and `Port 2222` in
     `~/.ssh/config`.
   - **Web:** `-domain <domain>` and `-oidc-issuer <issuer URL>`, and an
     OIDC client in `/etc/boxe/oidc` (`OIDC_CLIENT_ID=`,
     `OIDC_CLIENT_SECRET=`), with redirect URI
     `https://<domain>/oauth/callback`. Any OIDC provider works with
     `-oidc-email-domains` (verified emails in those domains get in); with
     Zitadel, `-oidc-org` lets in the users of one organization instead.
   - DNS records and a certificate for both `<domain>` and `*.<domain>`,
     on a TLS proxy that forwards them to `boxed`'s `-http` address (default
     `:8080`; `net-setup.sh` only lets the proxy reach it). With Caddy on
     the host, for example (the wildcard needs a DNS challenge):
     ```
     {
         default_bind <the host's public IPs>
     }
     boxe.example.com, *.boxe.example.com {
         tls { dns <provider> ... }
         reverse_proxy 127.0.0.1:8080
     }
     ```
     A proxy on the host must listen on the host's own addresses, not on
     all of them: `boxed` needs port 80 of the VMs' gateway for
     integrations.
     A host with no public IP can use a Cloudflare Tunnel instead (below).
7. **Deploy:** `scripts/deploy.sh <ssh-target>` builds `boxed` (it needs Go
   where you run it), installs it as a new version over SSH with `sudo`, and
   rolls back if it does not come up. `boxed` stops at start, saying why, if
   the kernel, `cloud-hypervisor` or `ch-remote` is missing.
8. **Backups (optional):** copy `scripts/backup.conf.example` to
   `/etc/boxe/backup.conf`, install `boxe-backup.sh` and `boxe-restore.sh` in
   `/usr/local/sbin`, install `boxe-backup.service` and `boxe-backup.timer`,
   and enable the timer.

### Without a public IP

The host only needs to reach out: a PC behind a home router, or a server
in a private network, is enough. SSH goes through Tailscale already. For
the web, a [Cloudflare Tunnel](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/)
takes the place of the TLS proxy: `cloudflared` on the host dials out to
Cloudflare, and nothing listens on the internet.

- **Domain:** make `<domain>` the root of a zone on Cloudflare (VMs at
  `<vm>.example.dev`, the panel at `example.dev`). Cloudflare's free
  certificate covers a zone and one level below it; a subdomain such as
  `boxe.example.com` needs Advanced Certificate Manager for
  `*.boxe.example.com`.
- **Tunnel:** create one with two public hostnames, `<domain>` and
  `*.<domain>`, both to `http://localhost:8080`, and DNS records for both
  (proxied CNAMEs to `<tunnel id>.cfargotunnel.com`). Run it on the host
  with `cloudflared service install <token>`.
- **boxed:** add `-http 127.0.0.1:8080`, and leave `BOXE_PROXY` out of
  `net.conf`.
- **SSH without Tailscale** can go through the same tunnel: a third public
  hostname, `ssh.<domain>` to `ssh://localhost:2222`, `boxed` with
  `-ts-hostname= -listen 127.0.0.1:2222`, and on each member's computer
  [`cloudflared`](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/downloads/)
  and this entry before the one from `ssh boxe ssh-config`:
  ```
  Host boxe
    HostName ssh.<domain>
    ProxyCommand cloudflared access ssh --hostname %h
  ```
- Cloudflare's limits apply to the web: uploads up to 100 MB on the free
  plan, and a request that waits more than 100 seconds for an answer
  fails. WebSockets (the agent, the desktop, apps) are not affected.

## Operations

- **Deploy and roll back:** `scripts/deploy.sh <host>` and
  `scripts/deploy.sh <host> --rollback`. The last five versions stay in
  `/usr/local/lib/boxed/`. A deploy restarts `boxed` only, and installs
  `boxe-front.service` if it is missing or changed, without restarting it.
  `--rollback` restarts `boxed` only; `--rollback --front` restarts the
  front too, on the previous version, for when the front itself broke.
- **The front:** `boxe-front` keeps running the version it started with.
  `scripts/deploy.sh <host> --front` deploys and restarts it too, on the new
  version: that drops every SSH and web connection, so do it when the front
  itself changed (`front.go`, or what `boxed` answers it in `backend.go`),
  and keep those changes compatible with the front already running.
  `systemctl restart boxe-front` on the host does the same with the version
  in place. Connections through `boxed`'s own listeners for VMs (DNS on
  `10.42.0.1:53`, integrations on `:80`, the LLM gateway on `:2998`) are
  cut by any restart of `boxed`: a streamed model answer stops halfway.
- **Updating Cloud Hypervisor:** replace the two programs in
  `/usr/local/bin` (install the new file next to the old one and `mv` it
  over, so running VMs keep theirs). Nothing restarts: a VM takes the new
  version the next time it wakes up or restarts, and VMs put to sleep by
  v54 wake up with v55. Check that one of your VMs does before relying on
  it across other versions: `ssh boxe sleep <name>`, update, connect.
- **Rebooting the host:** put the running VMs to sleep first
  (`ssh boxe sleep <name>`) and they wake up where they were; VMs still
  running are shut down and boot afresh. After the reboot they stay asleep
  until someone connects, but for the ones with `keep-awake` on: boxed
  wakes those up whenever it starts.
- **From one process to two** (an installation from before `boxe-front`):
  deploy once (it installs `boxe-front.service`), then on the host
  `systemctl stop boxed`, install `boxed.service` from `scripts/`,
  `systemctl daemon-reload`, `systemctl enable --now boxe-front`,
  `systemctl start boxed`. The front takes over the Tailscale node with
  its state in `/var/lib/boxe/tsnet`, and the SSH host key: users see the
  same `boxe`. Going back: `systemctl disable --now boxe-front`, put back
  `ExecStart=/usr/local/sbin/boxed $BOXED_FLAGS` (no `-sockets`) and
  `systemctl daemon-reload && systemctl restart boxed`.
- **New base image:** boxed downloads every new official boxeuntu within
  a day and makes it the default for new VMs; the host page of the panel
  shows the image and its updates. If a new one gives trouble, an admin
  goes back with `ssh boxe images default boxeuntu-<date>` (the version
  before stays on the host for that): updates leave that choice be until a
  newer version is published. With an image built here, build it under a
  new name and point `-base` at it (pointing `-base` elsewhere undoes an
  update's or an admin's choice). Images are never rebuilt in place,
  because VMs are clones of them. Existing VMs keep their image; boxed
  deletes the old one once no VM uses it (see Other images).
- **The VM user is `boxedev`** (it was exeuntu's `exedev` until November
  2026). VMs made before keep `exedev` until they are renamed: before
  deploying a `boxed` with `boxedev`, run in each one
  `ssh <name>.boxe 'sudo bash -s -- --keep-old-home' < image/boxe-rename-user.sh`.
  It renames the user without stopping what runs in the VM, and leaves
  `/home/exedev` as a link to the new home. Build a new base image and point
  `-base` at it. Members change `User exedev` to `User boxedev` in their
  `~/.ssh/config` (`ssh boxe ssh-config` prints the new entry).
- **New guest kernel:** install it under a new name and point `-kernel`
  at it. Keep the old file until every VM has restarted on the new one
  (`ssh boxe restart <name>`). A VM that was asleep wakes up on the old
  kernel, and boots the new one when it restarts.
- **Other images:** build them from the base image, as
  `image/laravel/Dockerfile` explains, under names like `<name>-<date>`
  (or `<name>-<date>-2` for a second one that day) next to the base
  image. `ssh boxe new --image <name>` picks the newest. Only admins build
  images: a Dockerfile runs as root on the host. Every minute boxed
  deletes an older version once no VM uses it, and the Docker image it was
  built from (`<name>:<date>`). These stay: the default image, the version
  of its name just before it (to go back to), the image `-base` names, the
  newest version of each name, and a Docker image newer than every version
  of its name, which may still be on its way. So an older base image is
  no longer in Docker even while VMs or other images still use it: to
  build on one again, as laravel is, name the published one
  (`--build-arg BASE=ghcr.io/16bitsrl/boxeuntu:<date>`). `ssh boxe images prune` does it at
  once and says what it removed.
- **Backups:**
  - Every night `boxe-backup.timer` saves the state (database, keys, host
    CA, `/etc/boxe`) and every VM disk as a raw image to any restic
    repository.
  - Images deduplicate from one night to the next, so a second backup of an
    unchanged VM adds a few hundred KB.
  - `boxe-restore.sh <vm>` puts a disk back. Keep the restic password
    somewhere other than the host.
  - On a new host: install it as above (without starting `boxed`), put
    back `/etc/boxe/backup.conf`, then
    `restic restore latest --host boxe --tag state --target /`, move the
    restored `boxe.db` (under `/tmp`) to `/var/lib/boxe/`, run
    `boxe-restore.sh <vm>` for every VM and start `boxed`. VMs keep their
    names, keys and addresses.
- **People:**
  - Add a GitHub username to `/etc/boxe/users`; it takes effect within 10
    minutes, or right away with `systemctl restart boxed`.
  - To remove someone, delete the line and run `boxed -revoke <email>`.
    Their VMs stay until an admin deletes them.
- **Health:** `https://<domain>/healthz` answers `ok`, or 503 with what needs
  attention: failed VMs, low disk, a system disk or a pool 90% full
  (`-disk-warn`), a ZFS pool not healthy, an image update that cannot be
  downloaded, stale GitHub keys, an old backup. Point any uptime monitor at
  it.
- **Image updates and disk space:** a new boxeuntu takes about 4 times its
  compressed size on Docker's disk (some 12 GB free for today's 2.5 GB) and
  3 times in the pool. Without that room `boxed` does not start the
  download, and says what is missing on the host page and in `/healthz`. A
  download that fails is tried again after 1, 2, 4 and 8 hours, then not
  until a newer image is published or an admin runs `ssh boxe images update`.
  The newest downloaded image stays in Docker, so that the next one
  downloads only the layers that changed. Docker images older than the
  newest image of their name are removed, and what builds left untagged
  over a day ago goes after each download and with `ssh boxe images prune`;
  image versions stay as long as a VM uses them.
- **Logs:** `journalctl -u boxed`, `journalctl -u boxe-front` and
  `journalctl -u boxe-vm-<name>` (the VM's console).
- **RAM:** VMs are given the RAM they ask for, as the host has it, up to
  `-max-host-mem`. Setting it above the host's RAM lets more VMs stay
  awake, since most use less than they have, but only with swap or zram on
  the host (never swap on a zvol): without it, a host that runs out kills
  the biggest VM, as a power cut. The VM boots again by itself.
- **After a host reboot:** `boxed` starts again the VMs that were on; those
  turned off (`ssh boxe stop <name>`, or from inside) stay off. Restarting
  `boxed` turns none of them on either. A VM that fails to start shows as
  `failed` in `ssh boxe ls`; `ssh boxe restart <name>` retries it.
- **A VM that cannot go to sleep** (the host's disk stalls or is full)
  keeps running: `boxed` tries again after 5 minutes, then later each time,
  and after 5 attempts not until someone uses the VM again. If a failed
  attempt leaves it paused, `boxed` resumes it within a minute; until then it
  shows as `paused` in `ssh boxe ls`.
- **A VM that stops answering** (its kernel crashed, or its hypervisor is
  stuck) is not put to sleep, and shows as `unresponsive` after about 3
  minutes: `ssh boxe restart <name>` boots it afresh. `boxed` checks this
  only with `-sleep-dir`. `paused` and
  `unresponsive` VMs show in `/healthz`.

## License

Apache License 2.0, see [LICENSE](LICENSE) and [NOTICE](NOTICE). The base
image builds on exeuntu by Bold Software (exe.dev) and ships their Shelley,
both also under the Apache License 2.0. It builds voxl (MIT), whose binary
links x264, under the GNU GPL 2.0: whoever distributes a built image must
also offer its source.
