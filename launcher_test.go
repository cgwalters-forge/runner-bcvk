package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/uuid"

	"github.com/cgwalters-forge/runner-bcvk/internal/network"
)

// fakeDirEnv names the directory the fake bcvk and podman share with the test.
const fakeDirEnv = "RUNNER_BCVK_FAKE_DIR"

// TestMain lets the test binary stand in for bcvk and podman, through
// symbolic links with those names.
func TestMain(m *testing.M) {
	switch filepath.Base(os.Args[0]) {
	case "bcvk":
		fakeBcvk(os.Args[1:])
	case "podman":
		fakePodman(os.Args[1:])
	}
	os.Exit(m.Run())
}

// fakeBcvk writes its arguments and the runner config it was given to
// NAME.started, then runs until the test writes an exit code to NAME.exit or
// it gets SIGTERM.
func fakeBcvk(args []string) {
	dir := os.Getenv(fakeDirEnv)
	var name, configDir string
	for i := range len(args) - 1 {
		switch args[i] {
		case "--name":
			name = args[i+1]
		case "--ro-bind":
			configDir, _, _ = strings.Cut(args[i+1], ":")
		}
	}
	jit, err := os.ReadFile(filepath.Join(configDir, jitConfigFile))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake bcvk:", err)
		os.Exit(1)
	}
	record := filepath.Join(dir, name+".started")
	if err := os.WriteFile(record+".tmp", []byte(strings.Join(args, " ")+"\n"+string(jit)), 0o600); err != nil {
		os.Exit(1)
	}
	if err := os.Rename(record+".tmp", record); err != nil {
		os.Exit(1)
	}
	for {
		if b, err := os.ReadFile(filepath.Join(dir, name+".exit")); err == nil {
			code, _ := strconv.Atoi(string(b))
			os.Exit(code)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fakePodman appends its arguments to podman.log. It has every image but one
// whose name contains missingImage, and fails to remove a container while
// the file failRemove exists.
func fakePodman(args []string) {
	dir := os.Getenv(fakeDirEnv)
	f, err := os.OpenFile(filepath.Join(dir, "podman.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(1)
	}
	fmt.Fprintln(f, strings.Join(args, " "))
	switch {
	case len(args) == 3 && args[0] == "image" && args[1] == "exists" && strings.Contains(args[2], missingImage):
		os.Exit(1)
	case args[0] == "rm":
		if _, err := os.Stat(filepath.Join(dir, failRemove)); err == nil {
			fmt.Fprintln(os.Stderr, "fake podman: cannot remove")
			os.Exit(125)
		}
	}
	os.Exit(0)
}

const (
	missingImage = "missing"
	failRemove   = "rm.fail"
)

type readyNetwork struct{}

func (readyNetwork) Ready(context.Context) error { return nil }

func (readyNetwork) Name() string { return "fake-net" }

func (readyNetwork) Close(context.Context) error { return nil }

// recordingNetwork is ready, unless failBoot makes it fail after start-up,
// and records how many work disks are in stateDir at each Ready and how often
// it was closed.
type recordingNetwork struct {
	readyNetwork
	stateDir string
	failBoot bool

	mu     sync.Mutex
	disks  []int
	closed int
}

func (n *recordingNetwork) Ready(context.Context) error {
	disks, _ := filepath.Glob(filepath.Join(n.stateDir, "*", workDisk+".img"))
	n.mu.Lock()
	defer n.mu.Unlock()
	n.disks = append(n.disks, len(disks))
	if n.failBoot && len(n.disks) > 1 {
		return errors.New("rules not loaded")
	}
	return nil
}

func (n *recordingNetwork) state() (disks []int, closed int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.disks), n.closed
}

func (n *recordingNetwork) Close(context.Context) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.closed++
	return nil
}

// fakeService is GitHub with scale sets in one runner group.
type fakeService struct {
	allowsPublic bool
	// busy makes RemoveRunner say that every runner has a job.
	busy bool
	// closeGate, if set, holds every session's Close until it is closed;
	// closing gets a value as each Close starts.
	closeGate chan struct{}
	closing   chan struct{}

	mu       sync.Mutex
	sets     map[string]int
	created  []string
	sessions map[int]*fakeSession
	runners  []string
	// asked counts RemoveRunner calls, removed names the runners removed.
	asked   int
	removed []string
}

func newFakeService() *fakeService {
	return &fakeService{sets: map[string]int{}, sessions: map[int]*fakeSession{}, closing: make(chan struct{}, 10)}
}

func (f *fakeService) RunnerGroup(ctx context.Context, name string) (int, bool, error) {
	return 3, f.allowsPublic, nil
}

func (f *fakeService) GetRunnerScaleSet(ctx context.Context, groupID int, name string) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.sets[name]; ok {
		return &scaleset.RunnerScaleSet{ID: id, Name: name, RunnerGroupID: groupID}, nil
	}
	return nil, nil
}

func (f *fakeService) CreateRunnerScaleSet(ctx context.Context, s *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(s.Labels) != 1 || s.Labels[0].Name != s.Name || s.RunnerGroupID != 3 {
		return nil, fmt.Errorf("unexpected scale set %+v", s)
	}
	id := 100 + len(f.sets)
	f.sets[s.Name] = id
	f.created = append(f.created, s.Name)
	return &scaleset.RunnerScaleSet{ID: id, Name: s.Name}, nil
}

func (f *fakeService) GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runners = append(f.runners, setting.Name)
	return &scaleset.RunnerScaleSetJitRunnerConfig{
		Runner:           &scaleset.RunnerReference{ID: len(f.runners), Name: setting.Name},
		EncodedJITConfig: "jit-for-" + setting.Name,
	}, nil
}

func (f *fakeService) RemoveRunner(ctx context.Context, runnerID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	if runnerID < 1 || int(runnerID) > len(f.runners) {
		return fmt.Errorf("runner %d: %w", runnerID, scaleset.RunnerNotFoundError)
	}
	if f.busy {
		return fmt.Errorf("runner %d: %w", runnerID, scaleset.JobStillRunningError)
	}
	f.removed = append(f.removed, f.runners[runnerID-1])
	return nil
}

func (f *fakeService) Session(ctx context.Context, scaleSetID int, owner string) (Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &fakeSession{svc: f, msgs: make(chan delivery)}
	f.sessions[scaleSetID] = s
	return s, nil
}

// session waits for the named scale set's session.
func (f *fakeService) session(t *testing.T, name string) *fakeSession {
	t.Helper()
	return f.sessionAfter(t, name, nil)
}

// sessionAfter waits for a session of the named scale set other than old.
func (f *fakeService) sessionAfter(t *testing.T, name string, old *fakeSession) *fakeSession {
	t.Helper()
	var s *fakeSession
	waitFor(t, "session of "+name, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		s = f.sessions[f.sets[name]]
		return s != nil && s != old
	})
	return s
}

type delivery struct {
	msg *scaleset.RunnerScaleSetMessage
	// err, if set, fails the poll instead.
	err error
	// done is closed by the next poll, so once the message has been handled.
	done chan struct{}
}

// fakeSession hands out the messages a test sends, one per poll.
type fakeSession struct {
	svc  *fakeService
	msgs chan delivery
	// last is only used by the listener's goroutine.
	last *delivery

	mu       sync.Mutex
	capacity int
	acquired []int64
	closed   bool
}

func (s *fakeSession) GetMessage(ctx context.Context, lastMessageID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error) {
	s.mu.Lock()
	s.capacity = maxCapacity
	s.mu.Unlock()
	if s.last != nil {
		close(s.last.done)
		s.last = nil
	}
	select {
	case d := <-s.msgs:
		if d.err != nil {
			close(d.done)
			return nil, d.err
		}
		s.last = &d
		return d.msg, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *fakeSession) DeleteMessage(ctx context.Context, messageID int) error { return nil }

func (s *fakeSession) AcquireJobs(ctx context.Context, ids []int64) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acquired = append(s.acquired, ids...)
	return ids, nil
}

func (s *fakeSession) Session() scaleset.RunnerScaleSetSession {
	return scaleset.RunnerScaleSetSession{SessionID: uuid.New(), Statistics: &scaleset.RunnerScaleSetStatistic{}}
}

func (s *fakeSession) Close(ctx context.Context) error {
	if s.svc.closeGate != nil {
		s.svc.closing <- struct{}{}
		<-s.svc.closeGate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func (s *fakeSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// send delivers a message, nil for a poll that timed out, and waits until the
// launcher has handled it.
func (s *fakeSession) send(t *testing.T, msg *scaleset.RunnerScaleSetMessage) {
	t.Helper()
	s.deliver(t, delivery{msg: msg, done: make(chan struct{})})
}

// fail makes the next poll fail with err.
func (s *fakeSession) fail(t *testing.T, err error) {
	t.Helper()
	s.deliver(t, delivery{err: err, done: make(chan struct{})})
}

func (s *fakeSession) deliver(t *testing.T, d delivery) {
	t.Helper()
	select {
	case s.msgs <- d:
	case <-time.After(10 * time.Second):
		t.Fatal("the listener is not polling")
	}
	select {
	case <-d.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the launcher did not handle the message")
	}
}

// sentCapacity is the capacity sent with the last poll.
func (s *fakeSession) sentCapacity() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capacity
}

// assigned is a message with the service's count of assigned jobs.
func assigned(id, jobs int) *scaleset.RunnerScaleSetMessage {
	return &scaleset.RunnerScaleSetMessage{MessageID: id, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: jobs}}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

const (
	large  = "test.bcvk-u1.large"
	xlarge = "test.bcvk-u1.xlarge"
)

type harness struct {
	l    *Launcher
	svc  *fakeService
	fake string
	seen map[string]bool
	done chan error
	stop context.CancelFunc
}

// startLauncher runs a launcher with sizes u1.large and u1.xlarge and a budget
// of 4 CPUs and 16 GiB, room for two large VMs or one xlarge.
func startLauncher(t *testing.T, svc *fakeService, net network.Network, change func(c *Config)) *harness {
	t.Helper()
	m := validConfig()
	m["prefix"] = "test"
	m["cpus"] = 4
	m["memory_gib"] = 16
	m["state_dir"] = filepath.Join(t.TempDir(), "state")
	m["work_disk_gib"] = 1
	m["shutdown_timeout"] = "50ms"
	b, _ := json.Marshal(m)
	c, err := parseConfig(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if change != nil {
		change(c)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for _, tool := range []string{"bcvk", "podman"} {
		if err := os.Symlink(exe, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	fake := t.TempDir()
	t.Setenv(fakeDirEnv, fake)
	// Under -race, each fake would otherwise wait a second before exiting.
	t.Setenv("GORACE", "atexit_sleep_ms=0")

	l := newLauncher(c, svc, net, slog.New(slog.NewTextHandler(io.Discard, nil)))
	l.bcvk = filepath.Join(bin, "bcvk")
	l.podman = filepath.Join(bin, "podman")
	l.retryMin, l.retryMax = 10*time.Millisecond, 40*time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	h := &harness{l: l, svc: svc, fake: fake, seen: map[string]bool{}, done: make(chan error, 1), stop: stop}
	go func() { h.done <- l.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case <-h.done:
		case <-time.After(10 * time.Second):
			t.Error("the launcher did not stop")
		}
	})
	return h
}

// started waits for the next VM to boot and returns its name and bcvk's record
// of its arguments and runner config.
func (h *harness) started(t *testing.T) (name, record string) {
	t.Helper()
	waitFor(t, "a VM to boot", func() bool {
		matches, _ := filepath.Glob(filepath.Join(h.fake, "*.started"))
		for _, m := range matches {
			if n := strings.TrimSuffix(filepath.Base(m), ".started"); !h.seen[n] {
				h.seen[n] = true
				name = n
				return true
			}
		}
		return false
	})
	b, err := os.ReadFile(filepath.Join(h.fake, name+".started"))
	if err != nil {
		t.Fatal(err)
	}
	return name, string(b)
}

// exit makes a VM's bcvk exit and waits until the launcher has freed its space.
func (h *harness) exit(t *testing.T, name string, code int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(h.fake, name+".exit"), []byte(strconv.Itoa(code)), 0o600); err != nil {
		t.Fatal(err)
	}
	h.waitGone(t, name)
}

func (h *harness) waitGone(t *testing.T, name string) {
	t.Helper()
	waitFor(t, name+" to be released", func() bool { return !slices.Contains(h.vms(), name) })
}

// vms lists the VMs the launcher counts as booting or running.
func (h *harness) vms() []string {
	h.l.mu.Lock()
	defer h.l.mu.Unlock()
	var names []string
	for _, s := range h.l.sets {
		for n := range s.vms {
			names = append(names, n)
		}
	}
	return names
}

// state is, for each scale set, its VMs, its waiting jobs and its capacity.
func (h *harness) state() map[string][3]int {
	h.l.mu.Lock()
	defer h.l.mu.Unlock()
	m := map[string][3]int{}
	for _, s := range h.l.sets {
		m[s.name] = [3]int{len(s.vms), s.waiting, s.capacity}
	}
	return m
}

func (h *harness) wantState(t *testing.T, want map[string][3]int) {
	t.Helper()
	if got := h.state(); !maps.Equal(got, want) {
		t.Fatalf("got VMs, waiting jobs and capacity %v, want %v", got, want)
	}
}

func (h *harness) podmanLog(t *testing.T) string {
	b, err := os.ReadFile(filepath.Join(h.fake, "podman.log"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

func TestTwoSizesCompete(t *testing.T) {
	svc := newFakeService()
	h := startLauncher(t, svc, readyNetwork{}, nil)
	l, x := svc.session(t, large), svc.session(t, xlarge)
	waitFor(t, "the first capacity", func() bool { return h.state()[large][2] == 2 })
	h.wantState(t, map[string][3]int{large: {0, 0, 2}, xlarge: {0, 0, 1}})

	l.send(t, assigned(1, 1))
	a, record := h.started(t)
	for _, want := range []string{"--itype u1.large", "--network fake-net", ":runner-config", "\njit-for-" + a} {
		if !strings.Contains(record, want) {
			t.Errorf("bcvk got %q, want it to contain %q", record, want)
		}
	}
	if args, _, _ := strings.Cut(record, "\n"); strings.Contains(args, "jit-for-") {
		t.Errorf("the runner config is on bcvk's command line: %q", args)
	}
	h.wantState(t, map[string][3]int{large: {1, 0, 2}, xlarge: {0, 0, 0}})
	if got := l.sentCapacity(); got != 2 {
		t.Errorf("sent capacity %d, want 2", got)
	}

	// Both sizes were given a job for the same space: the one that came
	// first boots, the other waits.
	x.send(t, assigned(1, 1))
	h.wantState(t, map[string][3]int{large: {1, 0, 1}, xlarge: {0, 1, 1}})

	// A large job that would fit still waits behind the earlier xlarge one.
	l.send(t, assigned(2, 2))
	h.wantState(t, map[string][3]int{large: {1, 1, 2}, xlarge: {0, 1, 1}})

	h.exit(t, a, 0)
	if b, _ := h.started(t); !strings.HasPrefix(b, "bcvk-u1.xlarge-") {
		t.Errorf("booted %s, want the xlarge VM", b)
	}
	h.wantState(t, map[string][3]int{large: {0, 1, 1}, xlarge: {1, 0, 1}})

	// The waiting large job is cancelled.
	l.send(t, assigned(3, 0))
	h.wantState(t, map[string][3]int{large: {0, 0, 0}, xlarge: {1, 0, 1}})
}

func TestVMDiesBeforeJob(t *testing.T) {
	svc := newFakeService()
	h := startLauncher(t, svc, readyNetwork{}, nil)
	l := svc.session(t, large)
	l.send(t, assigned(1, 1))
	a, _ := h.started(t)
	h.exit(t, a, 1)
	h.wantState(t, map[string][3]int{large: {0, 0, 2}, xlarge: {0, 0, 1}})
	if _, err := os.Stat(filepath.Join(h.l.cfg.StateDir, a)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the VM's config and disk are still there: %v", err)
	}
	if log := h.podmanLog(t); !strings.Contains(log, "rm --force --ignore "+a+"\n") {
		t.Errorf("podman log %q does not remove %s", log, a)
	}

	// The job is still assigned, so the next poll boots another VM.
	l.send(t, nil)
	if b, _ := h.started(t); b == a {
		t.Errorf("booted %s again", a)
	}
}

func TestJobArrivesWhileVMFinishes(t *testing.T) {
	svc := newFakeService()
	h := startLauncher(t, svc, readyNetwork{}, nil)
	l := svc.session(t, large)
	l.send(t, assigned(1, 2))
	a, _ := h.started(t)
	h.started(t)

	// a's job completes as a new one is assigned: the new job waits for
	// a's space rather than being taken for a's.
	msg := assigned(2, 2)
	msg.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: a}}
	l.send(t, msg)
	h.wantState(t, map[string][3]int{large: {2, 1, 3}, xlarge: {0, 0, 0}})
	h.exit(t, a, 0)
	h.started(t)
	h.wantState(t, map[string][3]int{large: {2, 0, 2}, xlarge: {0, 0, 0}})
}

func TestRedeliveredMessage(t *testing.T) {
	svc := newFakeService()
	h := startLauncher(t, svc, readyNetwork{}, nil)
	l := svc.session(t, large)
	msg := assigned(1, 1)
	msg.JobAvailableMessages = []*scaleset.JobAvailable{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 7}}}
	l.send(t, msg)
	l.send(t, msg)
	h.started(t)
	h.wantState(t, map[string][3]int{large: {1, 0, 2}, xlarge: {0, 0, 0}})
	l.mu.Lock()
	defer l.mu.Unlock()
	if !slices.Equal(l.acquired, []int64{7, 7}) {
		t.Errorf("acquired %v, want job 7 each time", l.acquired)
	}
}

func TestJobCancelledWhileBooting(t *testing.T) {
	const idle = 300 * time.Millisecond
	svc := newFakeService()
	h := startLauncher(t, svc, readyNetwork{}, func(c *Config) { c.IdleTimeout.Duration = idle })
	l := svc.session(t, large)
	l.send(t, assigned(1, 2))
	vms := h.vms()
	if len(vms) != 2 {
		t.Fatalf("booting %v, want two VMs", vms)
	}
	a, b := vms[0], vms[1]

	// a takes a job while both boot; b's is cancelled, so b gets none and is
	// stopped.
	msg := assigned(2, 1)
	msg.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: a}}
	l.send(t, msg)
	h.waitGone(t, b)
	time.Sleep(2 * idle)
	h.wantState(t, map[string][3]int{large: {1, 0, 2}, xlarge: {0, 0, 0}})
	if !slices.Equal(h.vms(), []string{a}) {
		t.Errorf("running %v, want only %s", h.vms(), a)
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if !slices.Equal(svc.removed, []string{b}) {
		t.Errorf("unregistered runners %v, want only %s", svc.removed, b)
	}
}

func TestIdleVMTookJob(t *testing.T) {
	const idle = 100 * time.Millisecond
	svc := newFakeService()
	// GitHub knows the runner has a job, though no message has said so.
	svc.busy = true
	h := startLauncher(t, svc, readyNetwork{}, func(c *Config) { c.IdleTimeout.Duration = idle })
	l := svc.session(t, large)
	l.send(t, assigned(1, 1))
	a, _ := h.started(t)
	waitFor(t, "the idle check", func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return svc.asked > 0
	})
	time.Sleep(2 * idle)
	if !slices.Equal(h.vms(), []string{a}) {
		t.Errorf("running %v, want %s", h.vms(), a)
	}
}

func TestListenerRecovers(t *testing.T) {
	svc := newFakeService()
	h := startLauncher(t, svc, readyNetwork{}, nil)
	l, x := svc.session(t, large), svc.session(t, xlarge)
	l.send(t, assigned(1, 1))
	a, _ := h.started(t)
	msg := assigned(2, 1)
	msg.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: a}}
	l.send(t, msg)

	// The session fails, as when GitHub is unreachable: a new one replaces
	// it, and the busy VM and the other scale set are left alone.
	l.fail(t, errors.New("GitHub is unreachable"))
	l2 := svc.sessionAfter(t, large, l)
	if !l.isClosed() {
		t.Error("the failed session was not closed")
	}
	l2.send(t, assigned(3, 1))
	if !slices.Equal(h.vms(), []string{a}) {
		t.Errorf("running %v, want %s", h.vms(), a)
	}
	h.wantState(t, map[string][3]int{large: {1, 0, 2}, xlarge: {0, 0, 0}})
	if got := l2.sentCapacity(); got != 2 {
		t.Errorf("sent capacity %d, want 2", got)
	}
	if svc.session(t, xlarge) != x {
		t.Error("the other scale set's session was replaced")
	}
	select {
	case err := <-h.done:
		t.Fatalf("Run returned %v", err)
	default:
	}
	h.exit(t, a, 0)
}

func TestRemoveRetries(t *testing.T) {
	svc := newFakeService()
	h := startLauncher(t, svc, readyNetwork{}, nil)
	l := svc.session(t, large)
	l.send(t, assigned(1, 1))
	a, _ := h.started(t)
	fail := filepath.Join(h.fake, failRemove)
	if err := os.WriteFile(fail, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.fake, a+".exit"), []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The VM may still be running, so it keeps its space and its directory.
	rm := "rm --force --ignore " + a + "\n"
	waitFor(t, "removal to be retried", func() bool { return strings.Count(h.podmanLog(t), rm) >= 2 })
	h.wantState(t, map[string][3]int{large: {1, 0, 2}, xlarge: {0, 0, 0}})
	if _, err := os.Stat(filepath.Join(h.l.cfg.StateDir, a)); err != nil {
		t.Errorf("the VM's directory is gone: %v", err)
	}

	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	h.waitGone(t, a)
	h.wantState(t, map[string][3]int{large: {0, 0, 2}, xlarge: {0, 0, 1}})
	if _, err := os.Stat(filepath.Join(h.l.cfg.StateDir, a)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the VM's directory is still there: %v", err)
	}
}

func TestRestartWithLeftovers(t *testing.T) {
	svc := newFakeService()
	svc.sets[large] = 7
	const leftover = "bcvk-u1.large-0123456789ab"
	h := startLauncher(t, svc, readyNetwork{}, func(c *Config) {
		config := filepath.Join(c.StateDir, leftover, "config")
		if err := os.MkdirAll(config, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{filepath.Join(config, jitConfigFile), filepath.Join(c.StateDir, leftover, "work.img"), filepath.Join(c.StateDir, "unknown")} {
			if err := os.WriteFile(f, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	})
	svc.session(t, large)
	svc.session(t, xlarge)
	if entries, err := os.ReadDir(h.l.cfg.StateDir); err != nil || len(entries) != 1 || entries[0].Name() != "unknown" {
		t.Errorf("state directory holds %v (%v), want only the file that is not the launcher's", entries, err)
	}
	if got, want := h.podmanLog(t), "image exists "+h.l.cfg.Image+"\nrm --force --ignore "+leftover+"\n"; got != want {
		t.Errorf("podman log %q, want %q", got, want)
	}
	if !slices.Equal(svc.created, []string{xlarge}) {
		t.Errorf("created %v, want only %s", svc.created, xlarge)
	}
}

func TestShutdownWaitsForVMs(t *testing.T) {
	svc := newFakeService()
	net := &recordingNetwork{}
	h := startLauncher(t, svc, net, func(c *Config) {
		c.ShutdownTimeout.Duration = time.Hour
		net.stateDir = c.StateDir
	})
	l := svc.session(t, large)
	l.send(t, assigned(1, 1))
	a, _ := h.started(t)
	h.stop()
	select {
	case err := <-h.done:
		t.Fatalf("Run returned %v while a VM was running", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.WriteFile(filepath.Join(h.fake, a+".exit"), []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-h.done; err != nil {
		t.Errorf("Run returned %v", err)
	}
	h.done <- nil
	// Ready ran at start-up and once the VM's disk existed, and the network
	// was closed once, after the VM.
	if disks, closed := net.state(); !slices.Equal(disks, []int{0, 1}) || closed != 1 {
		t.Errorf("work disks at each Ready %v and closed %d times, want [0 1] and once", disks, closed)
	}
}

func TestNetworkNotReadyAtBoot(t *testing.T) {
	svc := newFakeService()
	net := &recordingNetwork{failBoot: true}
	h := startLauncher(t, svc, net, func(c *Config) { net.stateDir = c.StateDir })
	l := svc.session(t, large)
	l.send(t, assigned(1, 1))
	waitFor(t, "the boot to be refused", func() bool {
		disks, _ := net.state()
		return len(disks) == 2 && len(h.vms()) == 0
	})
	if started, _ := filepath.Glob(filepath.Join(h.fake, "*.started")); len(started) != 0 {
		t.Errorf("booted %v without network isolation", started)
	}
}

func TestShutdownLeavesUnremovableVM(t *testing.T) {
	svc := newFakeService()
	net := &recordingNetwork{}
	h := startLauncher(t, svc, net, func(c *Config) { net.stateDir = c.StateDir })
	l := svc.session(t, large)
	l.send(t, assigned(1, 1))
	a, _ := h.started(t)
	if err := os.WriteFile(filepath.Join(h.fake, failRemove), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// After the shutdown timeout the VM is stopped, but cannot be removed:
	// it is left for the next start, and the network stays up for it.
	h.stop()
	if err := <-h.done; err != nil {
		t.Errorf("Run returned %v", err)
	}
	h.done <- nil
	if _, closed := net.state(); closed != 0 {
		t.Errorf("closed the network %d times, want never", closed)
	}
	if _, err := os.Stat(filepath.Join(h.l.cfg.StateDir, a)); err != nil {
		t.Errorf("the VM's directory is gone: %v", err)
	}
}

func TestNoBootAfterSIGTERM(t *testing.T) {
	svc := newFakeService()
	svc.closeGate = make(chan struct{})
	h := startLauncher(t, svc, readyNetwork{}, func(c *Config) { c.ShutdownTimeout.Duration = time.Hour })
	l := svc.session(t, large)
	l.send(t, assigned(1, 3))
	a, _ := h.started(t)
	b, _ := h.started(t)
	h.wantState(t, map[string][3]int{large: {2, 1, 3}, xlarge: {0, 0, 0}})

	// A VM exits while the sessions close: the waiting job must not boot.
	h.stop()
	<-svc.closing
	h.exit(t, a, 0)
	time.Sleep(100 * time.Millisecond)
	if started, _ := filepath.Glob(filepath.Join(h.fake, "*.started")); len(started) != 2 {
		t.Errorf("booted %d VMs, want 2", len(started))
	}
	close(svc.closeGate)
	h.exit(t, b, 0)
}

func TestRefusesToStart(t *testing.T) {
	tests := []struct {
		name   string
		public bool
		net    network.Network
		image  string
		err    string
	}{
		{name: "public runner group", public: true, net: readyNetwork{}, err: "allows public repositories"},
		{name: "no network isolation", net: network.Unimplemented{}, err: network.ErrNotImplemented.Error()},
		{name: "missing image", net: readyNetwork{}, image: "example/" + missingImage, err: `run "podman pull example/` + missingImage + `"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := newFakeService()
			svc.allowsPublic = tt.public
			h := startLauncher(t, svc, tt.net, func(c *Config) {
				if tt.image != "" {
					c.Image = tt.image
				}
			})
			err := <-h.done
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Errorf("got %v, want an error containing %q", err, tt.err)
			}
			h.done <- err
			if len(svc.created) != 0 || len(svc.sessions) != 0 {
				t.Errorf("created %v and %d sessions, want none", svc.created, len(svc.sessions))
			}
		})
	}
}
