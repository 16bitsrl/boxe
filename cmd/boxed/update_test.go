package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRegistry publishes tags the way ghcr.io does: an anonymous token
// first, then the list in pages.
type fakeRegistry struct {
	*httptest.Server
	mu    sync.Mutex
	pages [][]string
	down  bool
	size  int64 // of a published image, compressed; 0: 2.5 GB
}

func newFakeRegistry(t *testing.T, pages ...[]string) *fakeRegistry {
	r := &fakeRegistry{pages: pages}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		switch {
		case r.down:
			http.Error(w, "down", http.StatusBadGateway)
		case req.URL.Path == "/token":
			if req.URL.Query().Get("scope") != "repository:16bitsrl/boxeuntu:pull" || req.URL.Query().Get("service") != "ghcr.test" {
				http.Error(w, "bad scope", http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{"token":"anon"}`)
		case req.URL.Path != "/v2/16bitsrl/boxeuntu/tags/list" && !strings.HasPrefix(req.URL.Path, "/v2/16bitsrl/boxeuntu/manifests/"):
			http.NotFound(w, req)
		case req.Header.Get("Authorization") != "Bearer anon":
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="ghcr.test",scope="repository:16bitsrl/boxeuntu:pull"`, r.URL))
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case strings.HasSuffix(req.URL.Path, "/manifests/sha256:amd64"), strings.HasSuffix(req.URL.Path, "/manifests/sha256:arm64"):
			size := r.size
			if size == 0 {
				size = 2500 << 20
			}
			fmt.Fprintf(w, `{"layers":[{"size":%d},{"size":%d}]}`, size/2, size-size/2)
		case strings.Contains(req.URL.Path, "/manifests/"): // one image per architecture, as docker buildx publishes
			fmt.Fprint(w, `{"manifests":[{"digest":"sha256:unknown","platform":{"architecture":"unknown","os":"unknown"}},`+
				`{"digest":"sha256:arm64","platform":{"architecture":"arm64","os":"linux"}},`+
				`{"digest":"sha256:amd64","platform":{"architecture":"amd64","os":"linux"}}]}`)
		default:
			page := 0
			fmt.Sscan(req.URL.Query().Get("page"), &page)
			if page+1 < len(r.pages) {
				w.Header().Set("Link", fmt.Sprintf(`</v2/16bitsrl/boxeuntu/tags/list?n=1000&page=%d>; rel="next"`, page+1))
			}
			fmt.Fprintf(w, `{"name":"16bitsrl/boxeuntu","tags":["%s"]}`, strings.Join(r.pages[page], `","`))
		}
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *fakeRegistry) publish(tag string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pages[len(r.pages)-1] = append(r.pages[len(r.pages)-1], tag)
}

// updatesCLI is a host on boxeuntu 20261107-2, with the official images at
// a fake registry.
func updatesCLI(t *testing.T, r *fakeRegistry) *cli {
	c := newCLI(t, "alice", "dave")
	c.box.keys.admins = map[string]bool{"dave": true}
	c.box.hv.BaseSnapshot = "boxe/images/boxeuntu-20261107-2@base"
	c.host.images = []string{"boxe/images/boxeuntu-20261107-2@base", "boxe/images/laravel-20261107-2@base"}
	c.box.updates = &Updates{Repo: "ghcr.test/16bitsrl/boxeuntu", Registry: r.URL,
		Script: "/usr/local/sbin/boxe-build-base", Client: r.Client()}
	return c
}

// waitDownload waits for the download update started in the background.
func waitDownload(t *testing.T, c *cli) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); c.box.updates.Status().Getting != ""; {
		if time.Now().After(deadline) {
			t.Fatal("the download never ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.box.updates.run.Lock() // the goroutine is done with it
	c.box.updates.run.Unlock()
}

// A newer official boxeuntu is downloaded, made an image and the default
// for new VMs; the host keeps it across restarts, and an admin can go back.
func TestOfficialImageUpdate(t *testing.T) {
	r := newFakeRegistry(t, []string{"20261105", "latest"}, []string{"20261107-2", "20261110", "sha-1a2b3c"})
	c := updatesCLI(t, r)

	if _, errOut, ok := c.run("alice", "images update"); ok || !strings.Contains(errOut, "admin") {
		t.Errorf("a member updated the images: %q", errOut)
	}
	out := c.must("dave", "images update")
	if !strings.Contains(out, "Downloading boxeuntu 20261110") {
		t.Fatalf("images update:\n%s", out)
	}
	waitDownload(t, c)
	for _, cmd := range []string{
		"docker pull -q ghcr.test/16bitsrl/boxeuntu:20261110",
		"docker tag ghcr.test/16bitsrl/boxeuntu:20261110 boxeuntu:20261110",
		"docker rmi ghcr.test/16bitsrl/boxeuntu:20261110",
		"/usr/local/sbin/boxe-build-base boxeuntu:20261110 boxe/images/boxeuntu-20261110",
	} {
		if !c.host.ran(cmd) {
			t.Errorf("did not run %q: %v", cmd, c.host.cmds)
		}
	}
	// It stays in Docker, so that the next one downloads only what changed.
	if c.host.ran("docker rmi boxeuntu:20261110") {
		t.Errorf("removed the downloaded image from Docker: %v", c.host.cmds)
	}
	if out := c.must("alice", "images"); !strings.Contains(out, "boxeuntu  20261110    -  default") {
		t.Errorf("images after the update:\n%s", out)
	}
	var v vmJSON
	c.json("alice", "new a1 --json", &v)
	if v.Image != "boxeuntu-20261110" {
		t.Errorf("a new VM started from %q", v.Image)
	}
	// laravel is built here from boxeuntu: it is not the updates' business.
	c.json("alice", "new a2 --image laravel --json", &v)
	if v.Image != "laravel-20261107-2" {
		t.Errorf("laravel: %q", v.Image)
	}

	pulls := strings.Count(strings.Join(c.host.cmds, "\n"), "docker pull")
	if out := c.must("dave", "images update"); !strings.Contains(out, "Up to date: the newest boxeuntu published is 20261110") {
		t.Errorf("a second update:\n%s", out)
	}
	if strings.Count(strings.Join(c.host.cmds, "\n"), "docker pull") != pulls {
		t.Error("downloaded the same version again")
	}

	// A restart keeps the default; once an admin points -base elsewhere,
	// -base wins.
	again := &Box{store: c.box.store, hv: &Hypervisor{BaseSnapshot: c.box.hv.BaseSnapshot, Exec: c.box.hv.Exec}}
	again.loadDefault()
	if again.hv.Base() != "boxe/images/boxeuntu-20261110@base" {
		t.Errorf("after a restart new VMs start from %s", again.hv.Base())
	}
	moved := &Box{store: c.box.store, hv: &Hypervisor{BaseSnapshot: "boxe/images/boxeuntu-20261111@base", Exec: c.box.hv.Exec}}
	moved.loadDefault()
	if moved.hv.Base() != "boxe/images/boxeuntu-20261111@base" {
		t.Errorf("-base changed, yet new VMs start from %s", moved.hv.Base())
	}
}

// An admin goes back to an older version: the next updates leave it be,
// until a newer one is published.
func TestImageDefaultByHand(t *testing.T) {
	r := newFakeRegistry(t, []string{"20261107-2", "20261110"})
	c := updatesCLI(t, r)
	c.must("dave", "images update")
	waitDownload(t, c)
	// The cleanup keeps the version before, to go back to, and -base.
	c.box.pruneImages()
	if c.host.ran("zfs destroy boxe/images/boxeuntu-20261107-2") {
		t.Fatalf("the cleanup deleted the version to go back to: %v", c.host.cmds)
	}

	if _, errOut, ok := c.run("alice", "images default boxeuntu-20261107-2"); ok || !strings.Contains(errOut, "admin") {
		t.Errorf("a member changed the default: %q", errOut)
	}
	if _, errOut, ok := c.run("dave", "images default nope-20261101"); ok || !strings.Contains(errOut, "ssh boxe images") {
		t.Errorf("an unknown version: %q", errOut)
	}
	if out := c.must("dave", "images default boxeuntu-20261107-2"); !strings.Contains(out, "New VMs start from boxeuntu-20261107-2") {
		t.Errorf("images default:\n%s", out)
	}
	if c.box.hv.Base() != "boxe/images/boxeuntu-20261107-2@base" {
		t.Errorf("default %s", c.box.hv.Base())
	}
	c.must("dave", "images update")
	if c.box.hv.Base() != "boxe/images/boxeuntu-20261107-2@base" {
		t.Errorf("an update undid the admin's choice: %s", c.box.hv.Base())
	}

	r.publish("20261112")
	if _, err := c.box.updateImage(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if c.box.hv.Base() != "boxe/images/boxeuntu-20261112@base" {
		t.Errorf("a newer version did not become the default: %s", c.box.hv.Base())
	}
	// Now 20261110 is the one to go back to; 20261107-2 stays as -base.
	r.publish("20261113")
	if _, err := c.box.updateImage(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	c.box.pruneImages()
	if !c.host.ran("zfs destroy boxe/images/boxeuntu-20261110") {
		t.Errorf("kept a version neither default, -base, the one before nor in use: %v", c.host.cmds)
	}
	for _, kept := range []string{"boxeuntu-20261107-2", "boxeuntu-20261112", "boxeuntu-20261113"} {
		if c.host.ran("zfs destroy boxe/images/" + kept) {
			t.Errorf("deleted %s", kept)
		}
	}
}

// What a killed build left behind (a dataset without @base) is removed
// before the next try, instead of blocking every try after.
func TestImageUpdateAfterKilledBuild(t *testing.T) {
	r := newFakeRegistry(t, []string{"20261110"})
	c := updatesCLI(t, r)
	left := filepath.Join(c.host.devDir, "boxe/images/boxeuntu-20261110")
	os.MkdirAll(filepath.Dir(left), 0o755)
	os.WriteFile(left, nil, 0o644)
	if _, err := c.box.updateImage(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(c.host.cmds, "\n")
	destroy := strings.Index(cmds, "zfs destroy -r boxe/images/boxeuntu-20261110")
	build := strings.Index(cmds, "boxe-build-base boxeuntu:20261110")
	if destroy < 0 || build < destroy {
		t.Errorf("the leftover was not removed before the build:\n%s", cmds)
	}
}

// Before the first image is published, or while it is not public, the
// registry denies the anonymous token: nothing published, not an error.
func TestNothingPublishedYet(t *testing.T) {
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/token" {
			http.Error(w, `{"errors":[{"code":"DENIED"}]}`, http.StatusForbidden)
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+"http://"+req.Host+`/token",service="ghcr.test",scope="repository:16bitsrl/boxeuntu:pull"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer denied.Close()
	c := updatesCLI(t, &fakeRegistry{Server: denied})
	out := c.must("dave", "images update")
	if !strings.Contains(out, "No boxeuntu published yet") {
		t.Errorf("images update:\n%s", out)
	}
	if s := c.box.hostImage(); s.Err != "" || s.Checked == "" {
		t.Errorf("host page: %+v", s)
	}
}

// A host whose default is an image of its own builds its images itself.
func TestOwnImageNotUpdated(t *testing.T) {
	r := newFakeRegistry(t, []string{"20261110"})
	c := updatesCLI(t, r)
	c.box.hv.BaseSnapshot = "boxe/images/ours-20261101@base"
	c.host.images = append(c.host.images, "boxe/images/ours-20261101@base")
	out := c.must("dave", "images update")
	if !strings.Contains(out, "The default image is ours-20261101, not boxeuntu: it is not updated") || c.host.ran("docker pull") {
		t.Errorf("updated a host on its own image:\n%s\n%v", out, c.host.cmds)
	}
}

// A registry out of reach, or a failed download, shows on the host page
// and leaves the default as it was.
func TestImageUpdateFails(t *testing.T) {
	r := newFakeRegistry(t, []string{"20261110"})
	c := updatesCLI(t, r)
	r.mu.Lock()
	r.down = true
	r.mu.Unlock()
	if _, errOut, ok := c.run("dave", "images update"); ok || !strings.Contains(errOut, "could not reach ghcr.test/16bitsrl/boxeuntu") {
		t.Errorf("registry down: %q", errOut)
	}
	if s := c.box.hostImage(); s.Err != "could not reach ghcr.test/16bitsrl/boxeuntu" {
		t.Errorf("host page: %+v", s)
	}
	r.mu.Lock()
	r.down = false
	r.mu.Unlock()

	c.host.mu.Lock()
	c.host.fail = map[string]bool{"docker pull": true}
	c.host.mu.Unlock()
	if _, err := c.box.updateImage(context.Background(), true); err == nil {
		t.Error("a failed download succeeded")
	}
	s := c.box.hostImage()
	if !strings.HasPrefix(s.Err, "could not download 20261110") || s.Version != "20261107-2" || s.Getting != "" {
		t.Errorf("host page after a failed download: %+v", s)
	}
	if c.box.hv.Base() != "boxe/images/boxeuntu-20261107-2@base" {
		t.Errorf("default after a failed download: %s", c.box.hv.Base())
	}
}

// The admin's page of the panel says which image new VMs start from and
// how its updates go.
func TestHostPageImage(t *testing.T) {
	pt := newPanelTest(t)
	r := newFakeRegistry(t, []string{"20261110"})
	b := pt.c.box
	b.hv.BaseSnapshot = "boxe/images/boxeuntu-20261107-2@base"
	pt.c.host.mu.Lock()
	pt.c.host.images = []string{"boxe/images/boxeuntu-20261107-2@base"}
	pt.c.host.sources = map[string]string{"boxe/images/boxeuntu-20261107-2@base": "v0.1.1"}
	pt.c.host.mu.Unlock()
	b.updates = &Updates{Repo: "ghcr.test/16bitsrl/boxeuntu", Registry: r.URL, Script: "/usr/local/sbin/boxe-build-base", Client: r.Client()}

	_, page := pt.browser("admin").page("/host")
	for _, want := range []string{"boxeuntu 20261107-2, from boxe v0.1.1", "not checked yet"} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q in:\n%s", want, page)
		}
	}
	b.updates.set(func(s *updateStatus) { s.Getting = "boxeuntu-20261110" })
	if _, page = pt.browser("admin").page("/host"); !strings.Contains(page, "downloading boxeuntu 20261110") {
		t.Errorf("no download in:\n%s", page)
	}
	b.updates.set(func(s *updateStatus) { s.Getting, s.Checked, s.Published = "", time.Now(), "boxeuntu-20261110" })
	if _, page = pt.browser("admin").page("/host"); !strings.Contains(page, "newest published 20261110") {
		t.Errorf("no check in:\n%s", page)
	}
	b.updates = nil
	if _, page = pt.browser("admin").page("/host"); !strings.Contains(page, "<dt>Updates</dt><dd>off") {
		t.Errorf("updates off:\n%s", page)
	}
}

// fakeClock is the time of day the updates see.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (k *fakeClock) Now() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.now
}

func (k *fakeClock) add(d time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.now = k.now.Add(d)
}

func pulls(c *cli) int {
	c.host.mu.Lock()
	defer c.host.mu.Unlock()
	return strings.Count(strings.Join(c.host.cmds, "\n"), "docker pull")
}

// A host without room for the image does not start the download, which
// would fill its disk and fail: it says what is missing, on the host page
// and /healthz, and downloads once there is room. (boxe1, 2026-11-30: 1.1 GB
// free, a download that wrote 1 GB and failed, every hour.)
func TestImageUpdateNeedsSpace(t *testing.T) {
	r := newFakeRegistry(t, []string{"20261130"})
	c := updatesCLI(t, r)
	c.host.mu.Lock()
	c.host.sysFree = 1100 << 20
	c.host.mu.Unlock()

	for i := 0; i < 3; i++ {
		if wait := c.box.autoUpdate(24 * time.Hour); wait > time.Hour {
			t.Errorf("checks again in %s, not within the hour", wait)
		}
	}
	if pulls(c) != 0 {
		t.Fatalf("started a download without room for it: %v", c.host.cmds)
	}
	want := "not enough disk space for boxeuntu 20261130: it needs 11.8G in /var/lib/docker, 1.1G is free"
	if s := c.box.hostImage(); s.Err != want {
		t.Errorf("host page: %q\nwant      %q", s.Err, want)
	}
	if p := strings.Join(c.box.problems(), "; "); !strings.Contains(p, "image update: "+want) {
		t.Errorf("/healthz: %q", p)
	}
	if _, errOut, ok := c.run("dave", "images update"); ok || !strings.Contains(errOut, want) {
		t.Errorf("images update: %q", errOut)
	}

	// The pool, where the image is made, needs room too.
	c.host.mu.Lock()
	c.host.sysFree, c.host.poolFree = 0, 4<<30
	c.host.mu.Unlock()
	c.box.autoUpdate(24 * time.Hour)
	if s := c.box.hostImage(); !strings.Contains(s.Err, "in the pool of the VM disks, 4.0G is free") || pulls(c) != 0 {
		t.Errorf("a full pool: %q, %d downloads", s.Err, pulls(c))
	}

	c.host.mu.Lock()
	c.host.poolFree = 0
	c.host.mu.Unlock()
	if wait := c.box.autoUpdate(24 * time.Hour); wait != 24*time.Hour || pulls(c) != 1 {
		t.Errorf("with room again: %d downloads, next check in %s", pulls(c), wait)
	}
	if s := c.box.hostImage(); s.Err != "" || s.Version != "20261130" {
		t.Errorf("host page after the download: %+v", s)
	}
	if p := strings.Join(c.box.problems(), "; "); strings.Contains(p, "image update") {
		t.Errorf("/healthz after the download: %q", p)
	}
}

// A download that fails is tried again later each time, 5 times in all,
// then not until a newer image is published or an admin asks. (boxe1,
// 2026-11-30: the same failed download every hour, for as long as it took
// somebody to notice.)
func TestFailedDownloadBacksOff(t *testing.T) {
	r := newFakeRegistry(t, []string{"20261130"})
	c := updatesCLI(t, r)
	clock := &fakeClock{now: time.Date(2026, 11, 30, 16, 40, 0, 0, time.UTC)}
	c.box.updates.now = clock.Now
	c.host.mu.Lock()
	c.host.fail = map[string]bool{"docker pull": true}
	c.host.mu.Unlock()

	// The loop, over four days.
	var at []string
	start := clock.Now()
	for clock.Now().Before(start.Add(96 * time.Hour)) {
		before := pulls(c)
		wait := c.box.autoUpdate(24 * time.Hour)
		if pulls(c) > before {
			at = append(at, clock.Now().Sub(start).String())
		}
		if wait < time.Minute {
			t.Fatalf("the loop spins: next check in %s", wait)
		}
		clock.add(wait)
	}
	if got, want := strings.Join(at, " "), "0s 1h0m0s 3h0m0s 7h0m0s 15h0m0s"; got != want {
		t.Errorf("tried at %s\nwant     %s", got, want)
	}
	s := c.box.hostImage()
	if want := "gave up on 20261130 after 5 tries"; !strings.Contains(s.Err, want) || !strings.Contains(s.Err, "images update") {
		t.Errorf("host page: %q, want %q and how to try again", s.Err, want)
	}
	if p := strings.Join(c.box.problems(), "; "); !strings.Contains(p, "image update: gave up on 20261130") {
		t.Errorf("/healthz: %q", p)
	}

	// An admin asks: one more try, at once.
	before := pulls(c)
	c.must("dave", "images update")
	waitDownload(t, c)
	if pulls(c) != before+1 {
		t.Errorf("images update after giving up: %d downloads", pulls(c)-before)
	}
	// Still failing: the loop is patient again, not back to every hour.
	before = pulls(c)
	c.box.autoUpdate(24 * time.Hour)
	if pulls(c) != before {
		t.Error("tried again right after an admin's failed try")
	}

	// A newer image is another story.
	r.publish("20261201")
	c.host.mu.Lock()
	c.host.fail = map[string]bool{}
	c.host.mu.Unlock()
	clock.add(24 * time.Hour)
	c.box.autoUpdate(24 * time.Hour)
	if s := c.box.hostImage(); s.Err != "" || s.Version != "20261201" {
		t.Errorf("host page after a newer image: %+v", s)
	}
}

// A failure for lack of room says so, whatever Docker's words around it.
func TestDownloadFailsDiskFull(t *testing.T) {
	err := fmt.Errorf(`docker pull -q ghcr.io/16bitsrl/boxeuntu:20261130: exit status 1: failed to extract layer (application/vnd.docker.image.rootfs.diff.tar.gzip sha256:6300) to overlayfs as "extract-269410040-Vn_Q sha256:1d98": write /var/lib/containerd/x: no space left on device`)
	if got := failureReason(err); got != "the disk is full" {
		t.Errorf("reason: %q", got)
	}
	if got := failureReason(fmt.Errorf("docker pull -q x: exit status 1: timeout")); got != "the download failed" {
		t.Errorf("reason: %q", got)
	}
	if got := failureReason(fmt.Errorf("/usr/local/sbin/boxe-build-base a b: exit status 1")); got != "making the image failed" {
		t.Errorf("reason: %q", got)
	}
}

// With -image-update-hours the loop downloads only in those hours of the
// day, when the writes disturb nobody; an admin's update starts at once.
func TestImageUpdateHours(t *testing.T) {
	r := newFakeRegistry(t, []string{"20261130"})
	c := updatesCLI(t, r)
	clock := &fakeClock{now: time.Date(2026, 11, 30, 16, 40, 0, 0, time.UTC)}
	u := c.box.updates
	u.now = clock.Now
	var err error
	if u.From, u.To, err = updateHours("1-5"); err != nil {
		t.Fatal(err)
	}

	wait := c.box.autoUpdate(24 * time.Hour)
	if pulls(c) != 0 {
		t.Fatalf("downloaded at 16:40, outside 1-5: %v", c.host.cmds)
	}
	if want := 8*time.Hour + 20*time.Minute; wait != want {
		t.Errorf("next check in %s, want %s (at 1:00)", wait, want)
	}
	if s := c.box.hostImage(); !strings.Contains(s.Note, "20261130 is published: it is downloaded between 1:00 and 5:00") || s.Err != "" {
		t.Errorf("host page: %+v", s)
	}
	clock.add(wait)
	if wait = c.box.autoUpdate(24 * time.Hour); pulls(c) != 1 || wait != 24*time.Hour {
		t.Errorf("at 1:00: %d downloads, next check in %s", pulls(c), wait)
	}

	// An admin does not wait for the night.
	r.publish("20261201")
	clock.add(10 * time.Hour)
	c.must("dave", "images update")
	waitDownload(t, c)
	if pulls(c) != 2 {
		t.Errorf("images update outside the hours: %d downloads", pulls(c))
	}

	for in, want := range map[string][2]int{"": {0, 0}, "22-4": {22, 4}, "0-24": {0, 24}} {
		if from, to, err := updateHours(in); err != nil || [2]int{from, to} != want {
			t.Errorf("updateHours(%q) = %d, %d, %v", in, from, to, err)
		}
	}
	for _, bad := range []string{"1", "5-25", "a-b", "3-3"} {
		if _, _, err := updateHours(bad); err == nil {
			t.Errorf("updateHours(%q) is fine", bad)
		}
	}
	night := &Updates{From: 22, To: 4}
	for hour, in := range map[int]bool{21: false, 22: true, 0: true, 3: true, 4: false, 12: false} {
		if got := night.inHours(time.Date(2026, 12, 1, hour, 30, 0, 0, time.UTC)); got != in {
			t.Errorf("22-4 at %d:30: %v", hour, got)
		}
	}
}

// Each download leaves the image in Docker for the next one to build on;
// the one before goes with the next cleanup.
func TestOlderDownloadLeavesDocker(t *testing.T) {
	r := newFakeRegistry(t, []string{"20261110"})
	c := updatesCLI(t, r)
	c.host.builds = []string{"boxeuntu:20261107-2"} // -base's: where new VMs go if the default is lost
	c.box.autoUpdate(24 * time.Hour)
	r.publish("20261112")
	c.box.autoUpdate(24 * time.Hour)
	_, builds := c.box.pruneImages()
	if strings.Join(builds, " ") != "boxeuntu:20261110" || strings.Join(c.host.builds, " ") != "boxeuntu:20261107-2 boxeuntu:20261112" {
		t.Errorf("removed %v, left %v", builds, c.host.builds)
	}
}

// A system disk or a pool filling up shows in /healthz before something
// fails for it.
func TestDiskFillingUp(t *testing.T) {
	c := newCLI(t, "alice")
	c.box.diskWarn = 90
	if p := strings.Join(c.box.problems(), "; "); strings.Contains(p, "full") {
		t.Fatalf("disks filling up on a healthy host: %v", p)
	}
	c.host.mu.Lock()
	c.host.sysPct, c.host.poolPct = 98, 91
	c.host.mu.Unlock()
	p := strings.Join(c.box.problems(), "; ")
	for _, want := range []string{"system disk 98% full", "pool of the VM disks 91% full"} {
		if !strings.Contains(p, want) {
			t.Errorf("no %q in %q", want, p)
		}
	}
}

// The images may have less room than the VM disks (a quota): that is where
// the image is made.
func TestImageUpdateNeedsSpaceForImages(t *testing.T) {
	r := newFakeRegistry(t, []string{"20261130"})
	c := updatesCLI(t, r)
	c.host.mu.Lock()
	c.host.imagesFree = 4 << 30
	c.host.mu.Unlock()
	c.box.autoUpdate(24 * time.Hour)
	if s := c.box.hostImage(); !strings.Contains(s.Err, "4.0G is free") || pulls(c) != 0 {
		t.Errorf("no room for images: %q, %d downloads", s.Err, pulls(c))
	}
}

// A check that began within the hours and ends after them does not start
// the download.
func TestImageUpdateHoursEndWhileChecking(t *testing.T) {
	r := newFakeRegistry(t, []string{"20261130"})
	c := updatesCLI(t, r)
	u := c.box.updates
	u.now = func() time.Time {
		if c.host.ran("docker info") { // the free space was looked at: time went by
			return time.Date(2026, 12, 1, 5, 0, 30, 0, time.UTC)
		}
		return time.Date(2026, 12, 1, 4, 59, 50, 0, time.UTC)
	}
	var err error
	if u.From, u.To, err = updateHours("2-5"); err != nil {
		t.Fatal(err)
	}
	c.box.autoUpdate(24 * time.Hour)
	if pulls(c) != 0 {
		t.Errorf("downloaded after 5:00: %v", c.host.cmds)
	}
}

// `docker image prune` also deletes the leases of the pulls in progress, and
// with them what they downloaded so far: run every minute, it made every
// download longer than that fail. So the loop leaves it alone, and what
// builds left untagged goes once a download is done.
func TestPruneLeavesDownloadsAlone(t *testing.T) {
	r := newFakeRegistry(t, []string{"20261110"})
	c := updatesCLI(t, r)
	c.box.pruneImages() // what the loop runs
	if c.host.ran("docker image prune") {
		t.Fatalf("the loop prunes Docker, a download in progress would fail: %v", c.host.cmds)
	}
	c.box.autoUpdate(24 * time.Hour)
	pull, prune := -1, -1
	c.host.mu.Lock()
	for i, cmd := range c.host.cmds {
		if strings.HasPrefix(cmd, "docker pull") {
			pull = i
		}
		if strings.HasPrefix(cmd, "docker image prune -f --filter until=24h") {
			prune = i
		}
	}
	c.host.mu.Unlock()
	if pull < 0 || prune < pull {
		t.Errorf("pull at %d, prune at %d: %v", pull, prune, c.host.cmds)
	}
}
