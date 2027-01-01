# Changelog

What changed in each release of boxe. Versions follow
[semantic versioning](https://semver.org); until 1.0, a minor version may
change how boxe is installed or run, and its notes say how to upgrade.

## v0.12.0 (2027-01-01)

Before you upgrade: `boxed` now expects the guest kernel 7.3.11 at
`/var/lib/boxe/kernels/vmlinux-7.3.11-boxe` (README, step 3 of the
installation) and does not start without it. To stay on the old one for
now, set `-kernel /var/lib/boxe/kernels/vmlinux-7.2.8-boxe`.
The first start of this version still turns on every VM, since it is not
known yet which ones were turned off: run `ssh boxe stop <name>` on those.

- **`ssh boxe stop <name>` turns a VM off**, and it stays off until
  `ssh boxe restart <name>`. It takes no RAM, in your quota either.
- **VMs that were off stay off.** Every time `boxed` restarted, as with each
  deploy, it used to turn on all the VMs that were off, also those you had
  powered off from inside. Now it starts only those that crashed or did
  not boot and, after a reboot of the host, those that were on.
- Connecting to a VM that is off says so, and how to turn it on.
- **Guest kernel 7.3.11**, a maintained one: 7.2 gets no more fixes. VMs
  take it when they restart; a VM that sleeps wakes up on its old kernel
  and boots the new one the next time it restarts.
- All dependencies updated, among them `golang.org/x/net`, which had a
  known vulnerability. In new VMs: Chrome 159 and opencode 2.7.0.

## v0.11.0 (2027-01-01)

- **VMs give back the RAM they free.** Memory that programs in a VM return
  to its system goes back to the host, usually within seconds, and
  `RAM USED` drops; before, a VM kept all it had ever touched until it
  slept or restarted. Disk cache in the VM stays, and the RAM limits still
  count what a VM was given. A VM already there needs one
  `ssh boxe restart <name>`; waking up is not enough.
- **A VM that woke up is no longer slow at first.** Memory it had not used
  before it slept took about ten times longer to fill, and `sleep` right
  after a wake took longer. Most VMs also wake up sooner (0.2 s instead of
  0.4 on our host); one that holds a lot of memory takes longer, since all
  of it is read back first (1.2 GB took about a second instead of 0.4).
  The same goes for forks.
- **One slow VM no longer holds up the others.** Web requests, SSH
  connections and `exec` to a VM that is awake, and its integrations, used
  to wait while another VM was restarting, waking up or being deleted.
- **A VM whose kernel crashed shows as `unresponsive`** in `ls`, the panel
  and `/healthz` after about 3 minutes. It used to show as `running`, often
  with a CPU at 100%, because its hypervisor still answered. A VM that does
  not answer is no longer put to sleep either: it would wake up the same.
- The agent, the desktop and the terminal check again who may open them once
  the VM is awake: access withdrawn in the meantime counts.
- A snapshot of a sleeping VM that is not whole is refused instead of
  restored, and a VM that died while going to sleep no longer boots behind
  its own snapshot.

## v0.10.2 (2026-12-11)

- The panel's main buttons move like the site's when you point at them.
- boxed keeps a connection it hands to the front open until the front
  has it. Under load on macOS a new web terminal, VM web page or
  `ssh <vm>.boxe` could be closed at once; no such case was seen on Linux.
  The front's half of the fix needs `deploy.sh --front`, which closes
  open sessions; without it boxed lets go after 5 seconds.

## v0.10.1 (2026-12-11)

Fixes from a review of v0.9.0 and v0.10.0.

- **Copy buttons in the panel's forms no longer send the form.** Copying
  the command of Restart restarted the VM, and so on for every action
  with its command shown.
- **Commands the panel shows quote `` ` `` and `^`.** Since v0.9.0 they
  were left bare like emoji, so a comment such as `` `cmd` `` could run on
  the computer of whoever pasted the command.
- A VM named `all` gets an integration for itself from the panel
  (`vm:all`), not every VM.
- The URL of a webhook no longer comes back in the form after a mistake,
  nor shows in the command after switching from another service.
- Members who may use a VM can wake it from its page, as over SSH.
- Resizing from a page opened before someone else resized the VM changes
  only what the form changed.
- Fields of the panel refuse values starting with `--`; the list of VMs
  keeps updating the rows a filter hides; GitHub's read-only choice
  survives a mistake in the form.

## v0.10.0 (2026-12-11)

- **The panel has an Integrations page.** It lists your integrations
  without their secrets, with what to type in a VM to use each, and adds
  them: any HTTP API, a Slack, Discord or Basecamp webhook, Stripe, Resend,
  GitLab or GitHub, with the URL and header filled in for the known ones.
  The secret goes to boxe as the answer to the command's question (`-` as
  its value), so it is on no command line, page or log line.
- **`ssh boxe integrations attach <name> all`** gives an integration to
  every VM of yours, those you make later too; `detach <name> all` undoes
  it. `integrations --json` has `"all": true` for them. A VM still has at
  most one GitHub integration.
- The page of a VM attaches your integrations to it and detaches them.
- The Integrations page shows your model keys and subscriptions (never
  the keys themselves) and what your VMs used in the last 30 days.

## v0.9.0 (2026-12-11)

- **The panel's list of VMs filters, sorts and groups.** Type to filter
  (`/` to start, Escape to clear) by name, owner, image or comment; show
  only yours, the running, sleeping or public ones; sort by name, age, CPU,
  RAM or disk; group by state or owner. All of it stays in the address.
- **`ssh boxe comment <name> [text]`** says what a VM is for and
  **`ssh boxe emoji <name> [emoji]`** marks it; the panel shows both in the
  list and on the VM's page, and sets them. The owner or an admin can do
  it; without a value they are cleared. `ls --json` has `comment` and
  `emoji`.
- Each VM in the list has buttons for its web page, terminal and agent
  (for who may use it) and to copy its `ssh` command, and a clearer PUBLIC
  mark.
- The page of a VM resizes it, and puts it to sleep or wakes it up, with
  the same commands as over SSH.

## v0.8.1 (2026-12-09)

- **Only WebSocket upgrades reach a VM.** Another upgrade (such as `h2c`)
  let the requests that followed on the same connection reach the VM
  unchecked, with an `X-Box-Email` of the client's choice; it is now
  refused with 400.
- **A request no longer reaches a VM that replaced the one it was for**,
  even when the same owner deleted it and made another with the same name
  in the same second. Every VM now has its own identifier, also used to
  wake it up.
- Answers from VMs have `Vary: Cookie`: after logging in on a public VM the
  browser no longer shows the page it had as a visitor.
- `private` says that share links keep working until `unshare`.
- boxed stops at startup if it cannot update its database, instead of
  failing at every command.
- The panel updates the "public" mark by itself, and shows the `share`
  and `public` commands only to who may use them.

## v0.8.0 (2026-12-09)

- **`ssh boxe public <name> [port]`** opens one port of a VM (8000 by
  default) to anyone at its usual address, `https://<name>.<domain>`,
  without logging in and without a share link, until
  `ssh boxe private <name>`. Only one port of a VM is public at a time; the
  other ports, the terminal, the agent and the desktop still need a login.
  Visitors come without `X-Box-Email`; a member who wants to be known there
  opens `/__boxe/login` on that address. The owner or an admin can do it.
- `ls` has a PUBLIC column, `ls --json` a `public` address, and the panel
  marks public VMs.
- **Fixed:** a header like `X_Box_Email` sent by a visitor reached the VM,
  and some servers (PHP, older Rack) read it as `X-Box-Email`. boxed now
  drops it too. A page answered to a request that asked for a WebSocket
  could carry `Cache-Control: public`; it is now private like every other.

## v0.7.2 (2026-12-04)

- **A VM restarted with `restart` no longer shows as `paused`** or keeps the
  CPU time and traffic of its previous run in `ls` and in the panel.

## v0.7.1 (2026-12-04)

- **Powering off a VM that just started no longer takes 30 seconds.** A
  guest still booting could miss the power button, and `rm`, `restart` or
  `resize` then waited 30 seconds and cut the power. The button is now
  pressed again every 2 seconds until the guest shuts down.
- **`rm` no longer fails with "dataset is busy"** right after a VM's
  power was cut: deleting its disk tries again for a few seconds.

## v0.7.0 (2026-12-04)

- **`ssh boxe resize <name> --cpu N --mem SIZE`** gives a VM other CPUs or
  RAM without copying it: it powers off and boots again with them, keeping
  its disk, name, address, links and settings. It is refused before the VM
  is touched if it would not fit the limits; less RAM or other CPUs are
  always allowed. A sleeping VM boots afresh. An admin can resize anyone's.
- **`cp` takes `--cpu` and `--mem`** for a copy of another size; `fork`
  keeps its source's, and says so if asked for others.
- The README explains that the RAM `ls` shows includes the VM's disk cache.

## v0.6.1 (2026-12-02)

- **Image updates download again.** Since v0.5.0 `boxed` cleaned up Docker's
  untagged images every minute, which also cancels the downloads in
  progress: every image update that took longer than a minute failed
  ("commit failed: rename ... no such file or directory"). Now that cleanup
  runs once a download is done, and with `ssh boxe images prune`.

## v0.6.0 (2026-12-02)

- **Servers come back by themselves after a host reboot.** A VM with
  `keep-awake` on that is asleep when `boxed` starts is woken up, where it
  was. Before, it slept until someone connected to it. So rebooting a host
  is: put the running VMs to sleep, reboot. A VM kept awake that you put
  to sleep by hand also wakes up the next time `boxed` restarts: turn
  `keep-awake` off to keep it asleep.

## v0.5.1 (2026-12-02)

Fixes from a review of v0.4.1 and v0.5.0.

- **A sleep that `boxed` did not finish is finished.** If `boxed` stopped
  after a VM was saved and before its hypervisor ended, the VM stayed
  paused in the host's RAM and showed as `running` until someone connected
  to it. Now `boxed` ends the hypervisor within a minute and the VM shows
  as `sleeping`.
- **A paused VM runs on even if its sleep directory cannot be cleaned.**
  A file there that could not be deleted kept the VM paused at every try.
- **A copy that times out leaves a snapshot being written alone**, as a
  sleep does: the source runs on once its hypervisor answers again.
- **Using a VM over SSH on a host with `boxed -front`, or waking it up,
  gives sleeping its tries back** after five failed attempts. Before, only
  web requests and direct SSH did.
- **Image updates look at the room the images have**, not only at the VM
  disks': the two differ when the datasets have quotas.
- **`-image-update-hours` is checked again right before the download**, so
  a check that began at 4:59 does not start one after 5:00.

## v0.5.0 (2026-12-01)

- **Image updates no longer fill the disk or retry forever.** On a host
  with a full disk, `boxed` downloaded the new boxeuntu every hour, wrote
  more than 1 GB each time, failed, and logged the same line again. Now it
  reads the size of the image first and does not start without room for it
  (about 12 GB on Docker's disk and 8 GB in the pool for today's boxeuntu):
  the host page and `/healthz` say what is missing, and the download starts
  by itself once there is room. A download that fails for another reason is
  tried again after 1, 2, 4 and 8 hours, then not until a newer image is
  published or an admin runs `ssh boxe images update`.
- **Fewer writes for an update.** The newest downloaded image stays in
  Docker, so the next update downloads only the layers that changed (a
  quarter of the image between the last two releases) instead of all of
  it. `-image-update-hours 1-5` keeps automatic downloads to those hours of
  the day.
- **Old Docker images go sooner.** A Docker image older than the newest
  image of its name is removed even while VMs use the image made of it (a
  VM never needs it), except the default's; so is what builds left untagged
  more than a day ago. Image versions are kept as before: the default, the
  one before it, and every one a VM uses.
- **`/healthz` warns about full disks:** when the system disk or the pool
  of the VM disks is 90% full (`-disk-warn`).
- **The hypervisors' output no longer goes to `/var/log/syslog`.** A stuck
  hypervisor wrote 15 GB there in eight minutes and filled the disk of a
  host. To upgrade a host whose rsyslog copies the journal, install
  `scripts/rsyslog-boxe.conf` as `/etc/rsyslog.d/10-boxe.conf` and restart
  rsyslog.

## v0.4.1 (2026-11-30)

- **A VM that cannot go to sleep keeps running.** When saving a VM failed
  or took too long (a host disk that stalls), `boxed` could leave the VM
  paused, answering nobody, and ask it to pause again every minute for
  days. Now it checks what the hypervisor says before and after, resumes the
  VM, and tries again after 5 minutes, then later each time; after 5
  attempts not until someone uses the VM again. A VM found paused is
  resumed within a minute, also after a restart of `boxed`.
- **VMs that do not run say so.** `ssh boxe ls`, the panel and the API show
  `paused` and `unresponsive` (the hypervisor stopped answering:
  `ssh boxe restart <name>` boots the VM afresh), `/healthz` counts them,
  and the web address of such a VM tells it instead of "is not answering on
  port 8000".
- **Cloud Hypervisor v55.0** is tested: VMs put to sleep by v54 wake up
  with it. The README tells how to update it and how to reboot a host
  without rebooting its VMs.
  - On Debian and Ubuntu hosts, install `scripts/needrestart-boxe.conf` as
    `/etc/needrestart/conf.d/boxe.conf`: without it, `apt upgrade` restarts
    every running VM after an update of Cloud Hypervisor.

## v0.4.0 (2026-11-12)

- **A new desktop in the browser.** `https://<vm>--desktop.<domain>` is now
  streamed by [voxl](https://github.com/tembo/voxl) instead of KasmVNC: it
  needs far less bandwidth when pages scroll, follows the size of your
  window, plays the desktop's sound, shares the clipboard both ways (images
  too) and moves files to and from `~/Downloads` (the button at the top
  right). On a phone: tap to click, long press for the right button, two
  fingers to scroll.
- **Agents browse in the desktop's Chrome.** Claude Code, Codex, OpenCode and
  pi in the VM get the MCP tools of [browse](https://github.com/anomalyco/browse)
  (`browse`): they drive the Chrome you see on the desktop, so you watch the
  tabs they open and can take over, for a login for example. The first use
  starts the desktop. browse and its extension come with the image, so it
  works in VMs with limited egress too.
  - Both come with the official image published with this release, which
    every installation downloads within a day and uses for new VMs. Older
    VMs keep KasmVNC and get no browser tools.

## v0.3.0 (2026-11-12)

- **Subscriptions.** Each member can give boxe their own Claude or ChatGPT
  subscription, once, and Claude Code and Codex in all their VMs use it
  (`ssh boxe llm set claude`, `ssh boxe llm set chatgpt`, which tell how).
  OpenCode uses the Claude one through Claude Code, with its Claude Agent
  provider (`opencode auth login claude-agent` once in the VM).
  Like the API keys, the login stays on the host; Shelley and other programs
  keep using the keys. `ssh boxe llm usage` counts the subscriptions' tokens
  apart, without a cost.
  - VMs need the new `boxeuntu` to set Claude Code and Codex up for it, and
    OpenCode 2.2.3 or later for Claude Agent: the image `boxeuntu:20261110`
    and later have both, so VMs made from them are ready. In older VMs
    Codex and OpenCode keep using the API keys, and so does Claude Code if
    there is an Anthropic key.
  - boxed keeps the ChatGPT login refreshed by itself: give it a login made
    for boxe alone, not your usual `~/.codex/auth.json`, which would stop
    working.
- `ssh -t boxe llm set ...` shows its instructions as written, without a
  line broken at the 80th column, and reads an `auth.json` pasted whole.

## v0.2.0 (2026-11-08)

- **Official images.** boxe now publishes boxeuntu, its base image, as
  `ghcr.io/16bitsrl/boxeuntu:<date>`. Every day boxed downloads a newer one
  and makes it the default for new VMs; the host page of the panel shows
  which image new VMs start from and how its updates go. A host whose
  default is an image of its own keeps it.
  - Admins: `ssh boxe images update` checks at once, `ssh boxe images default
    <version>` picks the default by hand (going back, if a new image gives
    trouble: the cleanup keeps the version before the default, and the one
    `-base` names).
  - Upgrading: `scripts/deploy.sh` installs `scripts/build-base.sh` as
    `/usr/local/sbin/boxe-build-base`, which boxed runs to make an image of a
    download. To keep building boxeuntu yourself, set `-image-updates=`.
    Pointing `-base` at another image undoes an update's choice.

## v0.1.2 (2026-11-07)

- boxed now also deletes the Docker images that old image versions were
  built from, once those versions are gone: they filled the host's system
  disk. Admins can run the cleanup at once with `ssh boxe images prune`,
  which says what it removed.

## v0.1.1 (2026-11-07)

- `ssh boxe images` shows the version of each image without its name again
  (`20261107`, not `boxeuntu-20261107`) and the boxe release it was built
  from. Build images with `--build-arg BOXE_SOURCE=$(git describe --tags
  --always)`: `build-base.sh` records it, and the VM finds it in
  `/etc/boxe-image`. Images built before show `-`. `--json` keeps the full
  version and adds `source`.

## v0.1.0 (2026-11-07)

The first versioned release: everything boxe does today.

### New in this release

- **Computer use.** Agents can see and drive a VM's desktop: screenshots,
  clicks, keys, typing (accents and other scripts included), scrolling and
  dragging, with the actions of Anthropic's computer use tool.
  - In the VM, Claude Code, Codex, OpenCode and pi get an MCP tool,
    `computer`, set up for them by `boxeuntu`; Shelley and scripts use the
    `boxe-computer` command.
  - From outside, `ssh boxe computer <vm> <action>` and `computer` over the
    HTTPS API (screenshots come back as `image/png`), for the same people as
    the desktop. A token allowed `computer` is as strong as one allowed `exec`.
  - Coordinates are those of the last screenshot, scaled to fit 1280x800. If
    someone resizes the desktop in the browser, the next action asks for a
    new screenshot instead of clicking in the wrong place.
  - Actions take turns, so two agents never mix their clicks or keys.

### Already there

- VMs: Cloud Hypervisor microVMs on ZFS clones, ready in about a second with
  `ssh boxe new`; `cp`, `fork` (memory included), `restart`, `rm`, time to
  live, images (`boxeuntu`, `laravel`) and their cleanup.
- Access: SSH as the CLI, with keys from GitHub; `ssh <vm>.boxe` through
  `boxed`; HTTPS on `<vm>.<domain>` and `<vm>--<port>.<domain>` behind the
  team's OIDC login; share links; `ssh boxe access` for other members.
- In the browser: the panel (VMs, live charts, console, host page for
  admins), the desktop with Chrome (KasmVNC), the terminal (`<vm>--term`) and
  the Shelley agent (`<vm>--agent`).
- Sleep: idle VMs save their memory and free RAM, wake up on the next
  connection, and wake up for their cron jobs and timers; a RAM limit per
  member and for the host.
- Agents: Shelley, Claude Code, Codex, OpenCode and pi in every VM, set up for
  the LLM gateway with each account's own API keys; `--agent <prompt>` hands
  a new VM a task.
- Integrations: secrets added on the way out by the host, GitHub over git and
  API, restricted egress.
- HTTPS API with tokens, `exec` in a VM.
- `boxed -front` keeps SSH sessions, forwards and WebSockets open while
  `boxed` restarts; `scripts/deploy.sh` with health check and rollback.
