package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/cgwalters-forge/runner-bcvk/internal/network"
)

const (
	// configMount is the bcvk mount name of a VM's config directory, so the
	// VM sees it at /run/virtiofs-mnt-runner-config.
	configMount = "runner-config"
	// jitConfigFile holds the just-in-time runner config in that directory.
	jitConfigFile = "github-jitconfig"
	// workDisk is a VM's work disk in its state directory, and its bcvk
	// disk name.
	workDisk = "work"
	// stopGrace is how long bcvk has to stop a VM after SIGTERM.
	stopGrace = time.Minute
	// retryMin and retryMax bound the delay before restarting a failed
	// listener or removing a VM again, which doubles after each failure.
	retryMin = time.Second
	retryMax = 2 * time.Minute
)

// vmName matches the names newVMName makes, so cleanup only ever hands podman
// a name of the launcher's own.
var vmName = regexp.MustCompile(`^bcvk-u1\.[0-9a-z]+-[0-9a-f]{12}$`)

// Launcher runs one listener per scale set and boots a VM for each assigned
// job when the shared budget has room.
type Launcher struct {
	cfg    *Config
	svc    Service
	net    network.Network
	log    *slog.Logger
	bcvk   string
	podman string
	// retryMin and retryMax are the constants of the same name, shorter in
	// tests.
	retryMin time.Duration
	retryMax time.Duration

	// vmCtx outlives SIGTERM, so running VMs can finish.
	vmCtx context.Context
	vms   sync.WaitGroup
	// gaveUp is closed when the shutdown timeout has passed, so a VM that
	// cannot be removed is left for the next start.
	gaveUp chan struct{}

	// mu guards everything below and the fields of each scaleSet and vm.
	mu       sync.Mutex
	freeCPUs int
	freeMiB  int
	// queue holds one entry per assigned job that has no VM yet, oldest
	// first. Only its head may boot.
	queue    []*scaleSet
	sets     []*scaleSet
	stopping bool
	// abandoned is set when a VM that may still be running was left for the
	// next start, so the network stays up.
	abandoned bool
}

// scaleSet is one size's scale set and its listener.
type scaleSet struct {
	l        *Launcher
	size     Size
	name     string
	id       int
	session  Session
	listener *listener.Listener
	// stats are the last the service sent; a poll with no message reuses them.
	stats *scaleset.RunnerScaleSetStatistic
	// vms are booting or running, by name; waiting counts entries in the queue.
	vms      map[string]*vm
	waiting  int
	capacity int
}

type vm struct {
	name string
	set  *scaleSet
	// runnerID is the runner registered for the VM, once there is one.
	runnerID int64
	// busy is set once the VM's runner has started a job, and done once
	// that job has completed or the VM has exited, while the VM may still
	// be powering off or being removed.
	busy bool
	done bool
	stop context.CancelFunc
}

func newLauncher(cfg *Config, svc Service, net network.Network, log *slog.Logger) *Launcher {
	return &Launcher{
		cfg:      cfg,
		svc:      svc,
		net:      net,
		log:      log,
		bcvk:     "bcvk",
		podman:   "podman",
		retryMin: retryMin,
		retryMax: retryMax,
		gaveUp:   make(chan struct{}),
		freeCPUs: cfg.CPUs,
		freeMiB:  cfg.MemoryGiB * 1024,
	}
}

// Run checks the runner group, the network and the image, removes leftovers,
// opens each scale set's session, and serves jobs until ctx is cancelled; an
// error before then refuses to start. A listener that fails later is
// restarted on its own. Once ctx is cancelled, Run stops taking jobs and waits
// for running VMs, up to the shutdown timeout.
func (l *Launcher) Run(ctx context.Context) (err error) {
	groupID, allowsPublic, err := l.svc.RunnerGroup(ctx, l.cfg.RunnerGroup)
	if err != nil {
		return err
	}
	if allowsPublic {
		return fmt.Errorf("runner group %q allows public repositories; refusing to start", l.cfg.RunnerGroup)
	}
	if err := l.net.Ready(ctx); err != nil {
		return fmt.Errorf("network isolation is not ready: %w", err)
	}
	defer func() {
		l.mu.Lock()
		abandoned := l.abandoned
		l.mu.Unlock()
		if abandoned {
			l.log.Error("leaving the network up for VMs that could not be removed")
			return
		}
		if cerr := l.net.Close(context.WithoutCancel(ctx)); cerr != nil {
			err = errors.Join(err, fmt.Errorf("closing the network: %w", cerr))
		}
	}()
	if err := l.checkImage(ctx); err != nil {
		return err
	}
	if err := l.removeLeftovers(ctx); err != nil {
		return err
	}
	sessions := make([]Session, 0, len(l.cfg.sizes))
	for _, size := range l.cfg.sizes {
		s, session, err := l.scaleSet(ctx, groupID, size)
		if err != nil {
			for _, session := range sessions {
				session.Close(context.WithoutCancel(ctx))
			}
			return err
		}
		l.sets = append(l.sets, s)
		sessions = append(sessions, session)
	}
	l.vmCtx = context.WithoutCancel(ctx)

	// Nothing may boot once the sessions start closing, so the listeners
	// stop only after the launcher has stopped taking jobs.
	listenCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(ctx, func() {
		l.stopTaking()
		cancel()
	})()
	var wg sync.WaitGroup
	for i, s := range l.sets {
		wg.Go(func() { s.listen(listenCtx, sessions[i]) })
	}
	wg.Wait()
	l.waitForVMs()
	return nil
}

// checkImage refuses to start without the image: bcvk runs podman with
// --pull=never, so every boot would fail after registering a runner.
func (l *Launcher) checkImage(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, l.podman, "image", "exists", l.cfg.Image).CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return fmt.Errorf("image %s is not in this user's container storage, and bcvk does not pull it: run \"podman pull %s\" as this user", l.cfg.Image, l.cfg.Image)
	default:
		return fmt.Errorf("checking for image %s: podman image exists: %w: %s", l.cfg.Image, err, out)
	}
}

// scaleSet reuses a size's scale set or creates it, and opens its first
// message session.
func (l *Launcher) scaleSet(ctx context.Context, groupID int, size Size) (*scaleSet, Session, error) {
	name := l.cfg.ScaleSetName(size.Name)
	found, err := l.svc.GetRunnerScaleSet(ctx, groupID, name)
	if err != nil {
		return nil, nil, fmt.Errorf("looking up scale set %s: %w", name, err)
	}
	if found == nil {
		found, err = l.svc.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
			Name:          name,
			RunnerGroupID: groupID,
			Labels:        []scaleset.Label{{Name: name}},
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			return nil, nil, fmt.Errorf("creating scale set %s: %w", name, err)
		}
		l.log.Info("created scale set", "name", name, "id", found.ID)
	}
	session, err := l.svc.Session(ctx, found.ID, l.cfg.Prefix)
	if err != nil {
		return nil, nil, fmt.Errorf("scale set %s: opening a message session: %w", name, err)
	}
	return &scaleSet{l: l, size: size, name: name, id: found.ID, vms: map[string]*vm{}}, session, nil
}

// removeLeftovers removes what an earlier run left in the state directory:
// VMs, by name, then their config directories and disks. It leaves anything
// not named like a VM, in case state_dir is set to a shared directory.
func (l *Launcher) removeLeftovers(ctx context.Context) error {
	if err := os.MkdirAll(l.cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("creating the state directory: %w", err)
	}
	entries, err := os.ReadDir(l.cfg.StateDir)
	if err != nil {
		return fmt.Errorf("reading the state directory: %w", err)
	}
	for _, e := range entries {
		if !vmName.MatchString(e.Name()) {
			continue
		}
		if err := l.removeContainer(ctx, e.Name()); err != nil {
			l.mu.Lock()
			l.abandoned = true
			l.mu.Unlock()
			return fmt.Errorf("removing leftover VM %s: %w", e.Name(), err)
		}
		if err := os.RemoveAll(filepath.Join(l.cfg.StateDir, e.Name())); err != nil {
			return fmt.Errorf("removing leftovers: %w", err)
		}
		l.log.Info("removed leftovers", "name", e.Name())
	}
	return nil
}

// removeContainer removes a VM's podman container, if there is one.
func (l *Launcher) removeContainer(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, stopGrace)
	defer cancel()
	out, err := exec.CommandContext(ctx, l.podman, "rm", "--force", "--ignore", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("podman rm: %w: %s", err, out)
	}
	return nil
}

// listen runs the scale set's listener on session until ctx is cancelled.
// After a failure, such as GitHub being unreachable, it opens a new session
// and runs a new listener, waiting longer after each failure up to retryMax
// and never giving up. VMs are left alone meanwhile.
func (s *scaleSet) listen(ctx context.Context, session Session) {
	l := s.l
	delay := l.retryMin
	for {
		started := time.Now()
		err := s.run(ctx, session)
		if ctx.Err() != nil {
			return
		}
		// A listener that ran for a while failed afresh.
		if time.Since(started) > l.retryMax {
			delay = l.retryMin
		}
		for {
			l.log.Error("listener failed, restarting it", "scale_set", s.name, "error", err, "after", delay)
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			delay = min(2*delay, l.retryMax)
			session, err = l.svc.Session(ctx, s.id, l.cfg.Prefix)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return
			}
			err = fmt.Errorf("opening a message session: %w", err)
		}
	}
}

// run runs a listener on session until it fails or ctx is cancelled, then
// closes the session.
func (s *scaleSet) run(ctx context.Context, session Session) error {
	l := s.l
	defer session.Close(context.WithoutCancel(ctx))
	var listenerLog *slog.Logger
	if l.log.Enabled(ctx, slog.LevelDebug) {
		listenerLog = l.log.With("scale_set", s.name)
	}
	lis, err := listener.New(session, listener.Config{ScaleSetID: s.id, Logger: listenerLog})
	if err != nil {
		return err
	}
	l.mu.Lock()
	s.session = session
	s.listener = lis
	l.updateCapacity()
	l.mu.Unlock()
	return lis.Run(ctx, s)
}

// Scale acquires offered jobs and queues a boot for each assigned job without
// a VM. It is idempotent, so a redelivered message changes nothing.
func (s *scaleSet) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	if msg != nil && len(msg.JobAvailableMessages) > 0 {
		ids := make([]int64, 0, len(msg.JobAvailableMessages))
		for _, job := range msg.JobAvailableMessages {
			ids = append(ids, job.RunnerRequestID)
		}
		if _, err := s.session.AcquireJobs(ctx, ids); err != nil {
			return fmt.Errorf("acquiring jobs: %w", err)
		}
	}
	l := s.l
	l.mu.Lock()
	defer l.mu.Unlock()
	if msg != nil {
		for _, job := range msg.JobStartedMessages {
			if v := s.vms[job.RunnerName]; v != nil {
				v.busy = true
			}
		}
		for _, job := range msg.JobCompletedMessages {
			if v := s.vms[job.RunnerName]; v != nil {
				v.done = true
			}
		}
		if msg.Statistics != nil {
			s.stats = msg.Statistics
		}
	}
	if s.stats == nil || l.stopping {
		return nil
	}
	want := s.stats.TotalAssignedJobs
	// A VM whose job has completed, or that has exited, keeps its space
	// until it is removed, but no longer stands for an assigned job.
	have := s.waiting
	for _, v := range s.vms {
		if !v.done {
			have++
		}
	}
	for ; have < want; have++ {
		l.queue = append(l.queue, s)
		s.waiting++
	}
	// A job cancelled before its VM boots leaves the queue, newest first.
	// One whose VM is booting is left to the idle timeout.
	for i := len(l.queue) - 1; i >= 0 && have > want; i-- {
		if l.queue[i] == s {
			l.queue = slices.Delete(l.queue, i, i+1)
			s.waiting--
			have--
		}
	}
	l.dispatch()
	return nil
}

// dispatch boots VMs from the head of the queue while they fit, then updates
// each scale set's capacity. Called with mu held.
func (l *Launcher) dispatch() {
	for len(l.queue) > 0 && !l.stopping {
		s := l.queue[0]
		if s.size.CPUs > l.freeCPUs || s.size.MemoryMiB > l.freeMiB {
			break
		}
		l.queue = l.queue[1:]
		s.waiting--
		l.freeCPUs -= s.size.CPUs
		l.freeMiB -= s.size.MemoryMiB
		ctx, stop := context.WithTimeout(l.vmCtx, l.cfg.MaxLifetime.Duration)
		v := &vm{name: newVMName(s.size), set: s, stop: stop}
		s.vms[v.name] = v
		l.vms.Add(1)
		go l.runVM(ctx, v)
	}
	l.updateCapacity()
}

// updateCapacity sets each scale set's capacity to its VMs and waiting jobs,
// plus how many more fit in the space no waiting job has claimed. The
// listener sends it with the next poll. Called with mu held.
func (l *Launcher) updateCapacity() {
	cpus, mib := l.freeCPUs, l.freeMiB
	for _, s := range l.queue {
		cpus -= s.size.CPUs
		mib -= s.size.MemoryMiB
	}
	for _, s := range l.sets {
		fit := max(0, min(cpus/s.size.CPUs, mib/s.size.MemoryMiB))
		if l.stopping {
			fit = 0
		}
		s.capacity = len(s.vms) + s.waiting + fit
		if s.listener != nil {
			s.listener.SetMaxRunners(s.capacity)
		}
	}
}

func newVMName(size Size) string {
	b := make([]byte, 6)
	rand.Read(b)
	return "bcvk-" + size.Name + "-" + hex.EncodeToString(b)
}

// runVM boots a VM and frees its space once the VM process has exited and
// the VM has been removed.
func (l *Launcher) runVM(ctx context.Context, v *vm) {
	defer l.vms.Done()
	log := l.log.With("vm", v.name)
	if err := l.boot(ctx, v, log); err != nil {
		log.Error("VM failed", "error", err)
	} else {
		log.Info("VM exited")
	}
	l.mu.Lock()
	v.done = true
	l.mu.Unlock()
	l.remove(v, log)
	l.release(v)
}

// remove removes a VM's container, then its directory in the state directory,
// and tries again until both are gone: until then the VM may still be
// running, so it keeps its space, and its directory lets the next start find
// it. After the shutdown timeout it gives up and leaves both to the next
// start.
func (l *Launcher) remove(v *vm, log *slog.Logger) {
	for delay := l.retryMin; ; delay = min(2*delay, l.retryMax) {
		err := l.removeContainer(l.vmCtx, v.name)
		if err == nil {
			if err = os.RemoveAll(filepath.Join(l.cfg.StateDir, v.name)); err == nil {
				return
			}
		}
		log.Error("removing the VM failed, keeping its space", "error", err, "retry_after", delay)
		select {
		case <-time.After(delay):
		case <-l.gaveUp:
			log.Error("leaving the VM for the next start to remove")
			l.mu.Lock()
			l.abandoned = true
			l.mu.Unlock()
			return
		}
	}
}

// release frees a VM's space and boots what now fits.
func (l *Launcher) release(v *vm) {
	v.stop()
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(v.set.vms, v.name)
	l.freeCPUs += v.set.size.CPUs
	l.freeMiB += v.set.size.MemoryMiB
	l.dispatch()
}

// boot writes the VM's config and work disk, checks the network, and runs
// bcvk until the VM exits. runVM removes the container and the files.
func (l *Launcher) boot(ctx context.Context, v *vm, log *slog.Logger) error {
	jit, err := l.svc.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: v.name}, v.set.id)
	if err != nil {
		return fmt.Errorf("generating a just-in-time runner config: %w", err)
	}
	if jit.Runner == nil {
		return errors.New("the just-in-time runner config names no runner")
	}
	l.mu.Lock()
	v.runnerID = int64(jit.Runner.ID)
	l.mu.Unlock()
	dir := filepath.Join(l.cfg.StateDir, v.name)
	configDir := filepath.Join(dir, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(configDir, jitConfigFile), []byte(jit.EncodedJITConfig), 0o400); err != nil {
		return fmt.Errorf("writing the runner config: %w", err)
	}
	disk := filepath.Join(dir, workDisk+".img")
	if err := createDisk(disk, int64(l.cfg.WorkDiskGiB)<<30); err != nil {
		return err
	}

	exited := make(chan struct{})
	defer close(exited)
	go l.stopIfIdle(ctx, v, exited, log)

	if err := l.net.Ready(ctx); err != nil {
		return fmt.Errorf("network isolation is not ready, not booting: %w", err)
	}
	cmd := exec.CommandContext(ctx, l.bcvk, "ephemeral", "run", "--rm",
		"--name", v.name,
		"--itype", v.set.size.Name,
		"--network", l.net.Name(),
		"--ro-bind", configDir+":"+configMount,
		"--mount-disk-file", disk+":"+workDisk,
		l.cfg.Image)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace
	log.Info("booting VM", "size", v.set.size.Name)
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("bcvk: %w", err)
	}
	return nil
}

// createDisk makes an empty sparse disk image.
func createDisk(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("creating the work disk: %w", err)
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		return fmt.Errorf("sizing the work disk: %w", err)
	}
	return f.Close()
}

// stopIfIdle stops a VM whose runner has no job after the idle timeout. It
// first unregisters the runner, which GitHub refuses if the runner has just
// taken a job, so no job can reach a VM that is being stopped. If GitHub
// cannot be asked, it asks again after another idle timeout.
func (l *Launcher) stopIfIdle(ctx context.Context, v *vm, exited <-chan struct{}, log *slog.Logger) {
	for {
		select {
		case <-time.After(l.cfg.IdleTimeout.Duration):
		case <-exited:
			return
		case <-ctx.Done():
			return
		}
		// After SIGTERM no listener reports started jobs, so leave the VM
		// to finish whatever it may have taken.
		l.mu.Lock()
		keep, runnerID := v.busy || l.stopping, v.runnerID
		l.mu.Unlock()
		if keep {
			return
		}
		err := l.svc.RemoveRunner(ctx, runnerID)
		switch {
		case err == nil || errors.Is(err, scaleset.RunnerNotFoundError):
			log.Info("stopping VM that got no job")
			v.stop()
			return
		case errors.Is(err, scaleset.JobStillRunningError):
			return
		case ctx.Err() != nil:
			return
		}
		log.Warn("could not unregister the runner of an idle VM, keeping the VM for now", "error", err)
	}
}

// stopTaking drops waiting jobs and offers no more capacity, so no VM boots
// afterwards.
func (l *Launcher) stopTaking() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopping = true
	for _, s := range l.queue {
		s.waiting--
	}
	l.queue = nil
	l.updateCapacity()
}

// waitForVMs waits for running VMs, stopping those still running after the
// shutdown timeout.
func (l *Launcher) waitForVMs() {
	done := make(chan struct{})
	go func() {
		l.vms.Wait()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-time.After(l.cfg.ShutdownTimeout.Duration):
	}
	l.log.Warn("stopping VMs still running after the shutdown timeout")
	close(l.gaveUp)
	l.mu.Lock()
	for _, s := range l.sets {
		for _, v := range s.vms {
			v.stop()
		}
	}
	l.mu.Unlock()
	<-done
}
