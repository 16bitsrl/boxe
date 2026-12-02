package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Official images: the boxe project publishes boxeuntu to a registry
// (-image-updates, e.g. ghcr.io/16bitsrl/boxeuntu, tags <date>[-n]). Every
// day boxed looks there for a version newer than every boxeuntu on the host,
// downloads it, makes an image of it (build-base.sh) and the default for new
// VMs. An installation whose default is an image of its own keeps it: it
// builds its images itself.
//
// A download writes gigabytes to the host's disks. It does not start
// without room for them (spaceFor), a failed one is tried again later each
// time and maxTries times in all (failedDownload), and -image-update-hours
// keeps the loop's downloads to the hours when the writes disturb nobody.

// The default an update or an admin chose, and the -base it was chosen
// over: once an admin points -base somewhere else, -base wins again.
const (
	defaultImageKey = "default_image"
	defaultBaseKey  = "default_image_over"
)

// Updates downloads the official images.
type Updates struct {
	Repo     string // e.g. ghcr.io/16bitsrl/boxeuntu
	Registry string // its base URL; "": https://<host of Repo>
	Script   string // build-base.sh, as installed on the host
	Client   *http.Client
	From, To int // the hours of the day the loop downloads in, e.g. 1 and 5; both 0: any

	now func() time.Time // nil: time.Now

	run    sync.Mutex // one check or download at a time
	mu     sync.Mutex
	status updateStatus
	failed string    // the version whose download failed last
	tries  int       // how many times in a row
	again  time.Time // when the loop tries it again
	retry  time.Time // when the loop looks again, if sooner than usual
	said   string    // what the log last said is in the way, not to say it every hour
}

// maxTries is how many times the loop downloads a version that keeps
// failing: after 1, 2, 4 and 8 hours, then not until an admin asks
// (ssh boxe images update) or a newer version is published.
const maxTries = 5

// Room a download takes, in times the compressed size the registry tells.
// Measured on boxeuntu 20261107 to 20261130 (2.5 GB compressed): Docker
// keeps the compressed layers and unpacks them next to them, 8.1 GB in all
// (3.3 times); the image made of it holds 5.8 GB (2.4 times), 3.8 GB in a
// pool with lz4.
const (
	dockerRoom  = 4
	poolRoom    = 3
	dockerSpare = 2 << 30 // left free on Docker's disk after a download
)

// updateStatus is what the host page shows about the updates.
type updateStatus struct {
	Checked   time.Time // the last check that reached the registry
	Published string    // the newest version there, e.g. boxeuntu-20261110
	Getting   string    // the version being downloaded
	Note      string    // why the updates do nothing here
	Err       string    // the last check or download failed
	Stuck     bool      // Err is about a download, and stays until somebody does something: it shows on /healthz
}

func (u *Updates) Status() updateStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.status
}

func (u *Updates) set(change func(*updateStatus)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	change(&u.status)
}

func (u *Updates) clock() time.Time {
	if u.now != nil {
		return u.now()
	}
	return time.Now()
}

// problem is what keeps the newest image from being downloaded, if it
// takes somebody to solve it; "" if nothing.
func (u *Updates) problem() string {
	if s := u.Status(); s.Stuck {
		return s.Err
	}
	return ""
}

// say logs what is in the way of a download (what) once, not at every check.
func (u *Updates) say(what, msg string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.said != what {
		u.said = what
		log.Printf("images: %s", msg)
	}
}

// updateHours reads -image-update-hours: "1-5" is from 1:00 to 5:00, "22-4"
// goes over midnight, "" is any time.
func updateHours(flag string) (from, to int, err error) {
	if flag == "" {
		return 0, 0, nil
	}
	a, b, ok := strings.Cut(flag, "-")
	from, errA := strconv.Atoi(a)
	to, errB := strconv.Atoi(b)
	if !ok || errA != nil || errB != nil || from < 0 || from > 23 || to < 0 || to > 24 || from == to {
		return 0, 0, fmt.Errorf("-image-update-hours %q: want <from>-<to>, hours of the day, e.g. 1-5", flag)
	}
	return from, to, nil
}

// inHours is whether the loop may download at t.
func (u *Updates) inHours(t time.Time) bool {
	switch h := t.Hour(); {
	case u.From == u.To:
		return true
	case u.From < u.To:
		return u.From <= h && h < u.To
	default:
		return h >= u.From || h < u.To
	}
}

// nextHours is when the hours the loop may download in next begin.
func (u *Updates) nextHours(t time.Time) time.Time {
	start := time.Date(t.Year(), t.Month(), t.Day(), u.From, 0, 0, 0, t.Location())
	if !start.After(t) {
		start = start.AddDate(0, 0, 1)
	}
	return start
}

// hold is why the loop does not download version now ("": it may), and
// sets when it looks again.
func (u *Updates) hold(version string, now time.Time) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.failed == version {
		if u.tries >= maxTries {
			return u.status.Err // gave up: the host page keeps saying it
		}
		if now.Before(u.again) {
			u.retry = u.again
			return u.status.Err
		}
	}
	if !u.inHours(now) {
		u.retry = u.nextHours(now)
		u.status.Note = fmt.Sprintf("%s is published: it is downloaded between %d:00 and %d:00", shortVersion(version), u.From, u.To)
		return u.status.Note
	}
	return ""
}

// failedDownload counts a failed download of version and says, in the log
// and on the host page, when the next try is or that there is none.
func (u *Updates) failedDownload(version string, err error) {
	why := failureReason(err)
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.failed != version {
		u.failed, u.tries = version, 0
	}
	u.tries++
	short := shortVersion(version)
	if u.tries >= maxTries {
		u.status.Err = fmt.Sprintf("gave up on %s after %d tries: %s (ssh boxe images update tries again)", short, u.tries, why)
	} else {
		wait := time.Hour << (u.tries - 1)
		u.again = u.clock().Add(wait)
		u.retry = u.again
		u.status.Err = fmt.Sprintf("could not download %s: %s (try %d of %d, the next in %s)", short, why, u.tries, maxTries,
			strings.TrimSuffix(wait.String(), "0m0s"))
	}
	u.status.Stuck = true
	// Docker's words once, then a line a try.
	if u.tries == 1 {
		log.Printf("images: %s: %v", version, err)
	}
	log.Printf("images: %s", u.status.Err)
}

// failureReason is why a download failed, in a few words for the host page:
// the log has the command and what it printed.
func failureReason(err error) string {
	switch msg := err.Error(); {
	case strings.Contains(msg, "no space left on device"):
		return "the disk is full"
	case strings.HasPrefix(msg, "docker pull"):
		return "the download failed"
	}
	return "making the image failed"
}

// Name is the image the updates are for, e.g. boxeuntu.
func (u *Updates) Name() string { return path.Base(u.Repo) }

// errNotPublished: the registry has no such image, or not a public one.
var errNotPublished = errors.New("not published")

var tagVersion = regexp.MustCompile(`^[0-9]{8}(-[0-9]+)?$`)

// published lists the versions in the registry, oldest first, as image
// versions (boxeuntu-20261110).
func (u *Updates) published(ctx context.Context) ([]string, error) {
	base, err := u.api()
	if err != nil {
		return nil, err
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	next := base + "/tags/list?n=1000"
	var token string
	var versions []string
	for pages := 0; next != "" && pages < 100; pages++ {
		resp, err := u.get(ctx, next, &token)
		if err != nil {
			return nil, err
		}
		var body struct {
			Tags []string `json:"tags"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body)
		link := resp.Header.Get("Link")
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", u.Repo, err)
		}
		for _, t := range body.Tags {
			if tagVersion.MatchString(t) {
				versions = append(versions, u.Name()+"-"+t)
			}
		}
		next = ""
		if ref, _, ok := strings.Cut(link, ">"); ok && strings.Contains(link, `rel="next"`) {
			if r, err := url.Parse(strings.TrimPrefix(strings.TrimSpace(ref), "<")); err == nil {
				next = baseURL.ResolveReference(r).String()
			}
		}
	}
	sort.Slice(versions, func(i, j int) bool { return versionLess(versions[i], versions[j]) })
	return versions, nil
}

// api is the registry's address for the repository: https://ghcr.io/v2/16bitsrl/boxeuntu.
func (u *Updates) api() (string, error) {
	host, repo, ok := strings.Cut(u.Repo, "/")
	if !ok {
		return "", fmt.Errorf("-image-updates %q: want <registry>/<repository>", u.Repo)
	}
	base := u.Registry
	if base == "" {
		base = "https://" + host
	}
	return base + "/v2/" + repo, nil
}

// manifestTypes are the descriptions of an image the registry may answer
// with: one image, or one for each architecture.
const manifestTypes = "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json, " +
	"application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json"

// size is how much there is to download of a published version: its
// layers, compressed.
func (u *Updates) size(ctx context.Context, version string) (int64, error) {
	base, err := u.api()
	if err != nil {
		return 0, err
	}
	var token string
	ref := shortVersion(version)
	for depth := 0; depth < 2; depth++ {
		resp, err := u.get(ctx, base+"/manifests/"+ref, &token)
		if err != nil {
			return 0, err
		}
		var m struct {
			Layers    []struct{ Size int64 }
			Manifests []struct {
				Digest   string
				Platform struct{ Architecture, OS string }
			}
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&m)
		resp.Body.Close()
		if err != nil {
			return 0, fmt.Errorf("%s:%s: %w", u.Repo, ref, err)
		}
		ref = ""
		for _, im := range m.Manifests {
			if im.Platform.OS == "linux" && im.Platform.Architecture == runtime.GOARCH {
				ref = im.Digest
			}
		}
		if ref != "" {
			continue // the image for this host's architecture
		}
		var size int64
		for _, l := range m.Layers {
			size += l.Size
		}
		if size > 0 {
			return size, nil
		}
		break
	}
	return 0, fmt.Errorf("%s:%s: no image for linux/%s", u.Repo, shortVersion(version), runtime.GOARCH)
}

// spaceFor is what the host lacks to download an image of size bytes,
// compressed, and make an image of it; "" if it has the room. Docker
// unpacks it on its disk, build-base.sh exports that into the pool.
func (b *Box) spaceFor(size int64) string {
	h := b.hv
	dir := "/var/lib/docker"
	if out, err := h.exec(10*time.Second, "docker", "info", "-f", "{{.DockerRootDir}}"); err == nil && strings.HasPrefix(string(out), "/") {
		dir = strings.TrimSpace(string(out))
	}
	free, _, err := h.diskFree(dir)
	if err != nil {
		log.Printf("images: %v", err)
		return "could not tell the free space in " + dir
	}
	// With containerd's image store (Docker 29) the layers are there.
	if f, _, err := h.diskFree("/var/lib/containerd"); err == nil && f < free {
		free = f
	}
	if need := dockerRoom*size + dockerSpare; free < need {
		return fmt.Sprintf("it needs %s in %s, %s is free", sizeOf(need), dir, sizeOf(free))
	}
	free, err = h.FreeSpace()
	if err != nil {
		log.Printf("images: %v", err)
		return "could not tell the free space in the pool of the VM disks"
	}
	need := poolRoom*size + h.MinFree
	if free < need {
		return fmt.Sprintf("it needs %s in the pool of the VM disks, %s is free", sizeOf(need), sizeOf(free))
	}
	// The image is made next to the others, which may have less room than
	// the VM disks (a quota).
	if free, err = h.freeIn(h.imageParent()); err != nil {
		log.Printf("images: %v", err)
		return "could not tell the free space in " + h.imageParent()
	}
	if free < need {
		return fmt.Sprintf("it needs %s in %s, %s is free", sizeOf(need), h.imageParent(), sizeOf(free))
	}
	return ""
}

// get fetches from the registry, with the anonymous token it asks for.
func (u *Updates) get(ctx context.Context, target string, token *string) (*http.Response, error) {
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", manifestTypes)
		if *token != "" {
			req.Header.Set("Authorization", "Bearer "+*token)
		}
		resp, err := u.Client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && try == 0 {
			challenge := resp.Header.Get("WWW-Authenticate")
			resp.Body.Close()
			if *token, err = u.token(ctx, challenge); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
				return nil, errNotPublished
			}
			return nil, fmt.Errorf("%s: %s", u.Repo, resp.Status)
		}
		return resp, nil
	}
}

var authParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

// token answers a Bearer challenge (WWW-Authenticate) without credentials:
// public images need none.
func (u *Updates) token(ctx context.Context, challenge string) (string, error) {
	scheme, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", fmt.Errorf("%s: the registry wants %q", u.Repo, scheme)
	}
	p := map[string]string{}
	for _, m := range authParam.FindAllStringSubmatch(params, -1) {
		p[m[1]] = m[2]
	}
	realm, err := url.Parse(p["realm"])
	if err != nil || realm.Host == "" {
		return "", fmt.Errorf("%s: no token service", u.Repo)
	}
	q := realm.Query()
	for _, k := range []string{"service", "scope"} {
		if p[k] != "" {
			q.Set(k, p[k])
		}
	}
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := u.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		return "", errNotPublished // ghcr.io, for a package that is missing or private
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: token: %s", u.Repo, resp.Status)
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil {
		return "", fmt.Errorf("%s: token: %w", u.Repo, err)
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	return t.Token, nil
}

// loadDefault puts back the default an update or an admin chose, unless an
// admin has pointed -base somewhere else since, or its image is gone.
func (b *Box) loadDefault() {
	snap, err := b.store.Setting(defaultImageKey)
	if err != nil || snap == "" {
		return
	}
	if over, _ := b.store.Setting(defaultBaseKey); over != b.hv.BaseSnapshot {
		log.Printf("images: -base changed, new VMs start from it again")
		b.store.SetSetting(defaultImageKey, "")
		return
	}
	versions, err := b.hv.imageVersions()
	if err != nil {
		log.Printf("images: %v; new VMs start from -base", err)
		return
	}
	for _, v := range versions {
		if b.hv.snapshot(v) == snap {
			b.hv.SetBase(snap)
			return
		}
	}
	log.Printf("images: the default %s is gone, new VMs start from -base", snap)
}

// setDefault makes snapshot the default image, across restarts.
func (b *Box) setDefault(snapshot string) error {
	b.mu.Lock() // against a cleanup deciding what to keep, and a new VM
	defer b.mu.Unlock()
	if err := b.store.SetSetting(defaultBaseKey, b.hv.BaseSnapshot); err != nil {
		return err
	}
	if err := b.store.SetSetting(defaultImageKey, snapshot); err != nil {
		return err
	}
	b.hv.SetBase(snapshot)
	return nil
}

// UpdateLoop checks for a new official image every so often, and sooner
// when something is waiting: a failed download for its next try, a new
// image for its hours or for room on the disks.
func (b *Box) UpdateLoop(first, every time.Duration) {
	time.Sleep(first)
	for {
		time.Sleep(b.autoUpdate(every))
	}
}

// autoUpdate is one round of the loop; it returns how long until the next.
func (b *Box) autoUpdate(every time.Duration) time.Duration {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	msg, err := b.update(ctx, true, true)
	cancel()
	u := b.updates
	u.mu.Lock()
	defer u.mu.Unlock()
	switch {
	case strings.HasPrefix(msg, "Already"): // an admin's download may still be running, and fail
		return min(every, time.Hour)
	case !u.retry.IsZero():
		return min(every, max(u.retry.Sub(u.clock()), time.Minute))
	case err != nil && !u.status.Stuck: // the registry did not answer
		return min(every, time.Hour)
	}
	return every
}

// updateImage looks for an official image newer than the host's and
// downloads it: before returning with wait, else in the background. It
// says what it found or did.
func (b *Box) updateImage(ctx context.Context, wait bool) (string, error) {
	return b.update(ctx, wait, false)
}

// update is updateImage for an admin, or for the loop (auto), which waits
// for its hours and between the tries of a download that fails.
func (b *Box) update(ctx context.Context, wait, auto bool) (string, error) {
	u := b.updates
	if !u.run.TryLock() {
		if g := u.Status().Getting; g != "" {
			return fmt.Sprintf("Already downloading %s.\n", g), nil
		}
		return "Already checking for a new image.\n", nil
	}
	unlock := true
	defer func() {
		if unlock {
			u.run.Unlock()
		}
	}()
	unreachable := func(err error) (string, error) {
		log.Printf("images: updates: %v", err)
		u.set(func(s *updateStatus) {
			if !s.Stuck { // a download that failed says more
				s.Err = "could not reach " + u.Repo
			}
		})
		return "", hostErrorf("could not reach %s", u.Repo)
	}
	versions, err := u.published(ctx)
	if errors.Is(err, errNotPublished) {
		versions, err = nil, nil
	}
	if err != nil {
		return unreachable(err)
	}
	newest := ""
	if len(versions) > 0 {
		newest = versions[len(versions)-1]
	}
	def := path.Base(strings.TrimSuffix(b.hv.Base(), "@base"))
	note := ""
	if n, _, _ := imageOf(def); n != u.Name() {
		note = fmt.Sprintf("the default image is %s, not %s: it is not updated", def, u.Name())
	}
	now := u.clock()
	u.mu.Lock()
	u.status.Checked, u.status.Published, u.status.Note = now, newest, note
	u.retry = time.Time{}
	if u.failed != newest || newest == "" || note != "" { // else the download that failed still stands
		u.status.Err, u.status.Stuck, u.failed, u.tries = "", false, "", 0
	}
	u.mu.Unlock()
	if newest == "" {
		return fmt.Sprintf("No %s published yet at %s (or not public).\n", u.Name(), u.Repo), nil
	}
	if note != "" {
		return strings.ToUpper(note[:1]) + note[1:] + ".\n", nil
	}
	local, err := b.hv.imageVersions()
	if err != nil {
		log.Printf("images: %v", err)
		return "", hostErrorf("could not list the images")
	}
	for _, v := range local {
		if n, _, _ := imageOf(v); n == u.Name() && !versionLess(v, newest) {
			u.set(func(s *updateStatus) { s.Err, s.Stuck = "", false })
			return fmt.Sprintf("Up to date: the newest %s published is %s.\n", u.Name(), shortVersion(newest)), nil
		}
	}

	if auto {
		if why := u.hold(newest, now); why != "" {
			return strings.ToUpper(why[:1]) + why[1:] + ".\n", nil
		}
	}
	size, err := u.size(ctx, newest)
	if err != nil {
		return unreachable(err)
	}
	if lacks := b.spaceFor(size); lacks != "" {
		msg := fmt.Sprintf("not enough disk space for %s %s: %s", u.Name(), shortVersion(newest), lacks)
		u.mu.Lock()
		u.status.Err, u.status.Stuck = msg, true
		u.failed, u.tries = "", 0 // nothing was written: it starts as soon as there is room
		u.retry = now.Add(time.Hour)
		u.mu.Unlock()
		u.say("no room for "+newest, msg+" (checking every hour)")
		return "", hostErrorf("%s", msg)
	}
	// Looking took time, on a host that is slow: the hours may be over.
	if auto {
		if why := u.hold(newest, u.clock()); why != "" {
			return strings.ToUpper(why[:1]) + why[1:] + ".\n", nil
		}
	}

	u.set(func(s *updateStatus) { s.Getting = newest })
	get := func() error {
		err := b.getImage(newest)
		u.set(func(s *updateStatus) { s.Getting = "" })
		if err != nil {
			u.failedDownload(newest, err)
			return hostErrorf("%s", u.Status().Err)
		}
		u.mu.Lock()
		u.status.Err, u.status.Stuck, u.failed, u.tries, u.said = "", false, "", 0, ""
		u.mu.Unlock()
		return nil
	}
	if wait {
		if err := get(); err != nil {
			return "", err
		}
		return fmt.Sprintf("Downloaded %s %s: new VMs start from it.\n", u.Name(), shortVersion(newest)), nil
	}
	unlock = false
	go func() {
		defer u.run.Unlock()
		get()
	}()
	return fmt.Sprintf("Downloading %s %s: once it is ready, new VMs start from it (ssh %s images shows it).\n",
		u.Name(), shortVersion(newest), b.name), nil
}

// getImage downloads a published version, makes an image of it and the
// default for new VMs.
func (b *Box) getImage(version string) error {
	u, h := b.updates, b.hv
	tag := shortVersion(version)
	remote, local := u.Repo+":"+tag, u.Name()+":"+tag
	if _, err := h.exec(time.Hour, "docker", "pull", "-q", remote); err != nil {
		return err
	}
	// Under the name an admin's build has, which pruneBuilds cleans up.
	if err := h.run("docker", "tag", remote, local); err != nil {
		return err
	}
	if err := h.run("docker", "rmi", remote); err != nil {
		log.Printf("images: %v", err)
	}
	ds := h.imageParent() + "/" + version
	// What a try stopped half way left: a dataset without @base, which is
	// no image (it is not one of imageVersions, or we would not be here).
	if _, err := h.exec(10*time.Second, "zfs", "list", "-H", "-o", "name", ds); err == nil {
		log.Printf("images: removing %s, left by a download that did not finish", ds)
		if err := h.run("zfs", "destroy", "-r", ds); err != nil {
			return err
		}
	}
	if err := h.script(2*time.Hour, u.Script, local, ds); err != nil {
		return err
	}
	// It stays in Docker: the next version downloads only the layers that
	// changed (a quarter of boxeuntu, from 20261112 to 20261130), and images
	// are built FROM it. pruneBuilds removes it once a newer one is here.
	if err := b.setDefault(ds + "@base"); err != nil {
		return err
	}
	log.Printf("images: downloaded %s, new VMs start from it", version)
	h.pruneUntagged() // the pull is over
	return nil
}

// script runs a host script that cleans up after itself when stopped: at
// its deadline it and its children get SIGTERM, and time to clean up.
func (h *Hypervisor) script(d time.Duration, name string, args ...string) error {
	if h.Exec != nil {
		_, err := h.Exec(d, name, args...)
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var out capped
	c := exec.CommandContext(ctx, name, args...)
	c.Stdout, c.Stderr = &out, &out
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGTERM) }
	c.WaitDelay = 5 * time.Minute
	if err := c.Run(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out.b)))
	}
	return nil
}

// shortVersion is a version without its image's name: 20261110-2.
// sizeOf is size, for a number of bytes that is never unknown.
func sizeOf(n int64) string {
	if n <= 0 {
		return "0"
	}
	return size(n)
}

func shortVersion(version string) string {
	name, date, _ := imageOf(version)
	if date == "" {
		return version
	}
	return strings.TrimPrefix(version, name+"-")
}
