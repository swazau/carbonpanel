// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package kuberuntime runs the panel's containers as Kubernetes pods.
//
// The panel talks to Docker through one SDK client. This package answers the
// part of the Docker Engine API that the panel uses, on a Unix socket in the
// panel's own pod, and turns each call into pod operations. The rest of the panel
// does not know the difference.
//
// Docker keeps a stopped container; Kubernetes has nothing like it. So each
// container is a record on the panel's data volume, and a pod exists only while
// the container runs. When the pod ends, its exit code and last log lines move
// into the record and the pod is deleted.
package kuberuntime

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
)

const (
	syncInterval      = 2 * time.Second
	pollInterval      = 400 * time.Millisecond
	startWait         = 20 * time.Second
	unschedulableWait = time.Minute
	savedLogLines     = 2000
	savedLogBytes     = 4 << 20

	exitKilled      = 137
	exitCannotStart = 125
)

// Host is where the runtime answers. It is Docker's usual address because the
// panel looks for a local daemon there and stores the address with each node.
// The pod needs an emptyDir over /var/run; no real Docker socket is involved.
const Host = "unix:///var/run/docker.sock"

// Logger is the part of the panel's logger this package needs.
type Logger interface {
	Info(format string, args ...any)
	Warn(format string, args ...any)
	Error(format string, args ...any)
}

// Options configures the runtime. Everything else comes from the panel's pod.
type Options struct {
	DataDir     string
	NetworkName string
	Log         Logger
}

// Enabled reports whether docker.host selects this runtime.
func Enabled(host string) bool { return strings.HasPrefix(host, "kubernetes:") }

// Runtime is a running translation from the Docker API to pods.
type Runtime struct {
	kube     *kubeClient
	self     selfPod
	log      Logger
	network  string
	id       string
	stateDir string

	mu         sync.Mutex
	containers map[string]*entry
	execs      map[string]*execRecord
	images     map[string]string // image reference to the digest a pod last ran
	watchers   map[chan events.Message]struct{}

	server *http.Server
	cancel context.CancelFunc
	done   sync.WaitGroup
}

// record is what survives a panel restart.
type record struct {
	ID           string                `json:"id"`
	Name         string                `json:"name"`
	Created      time.Time             `json:"created"`
	Config       *container.Config     `json:"config"`
	HostConfig   *container.HostConfig `json:"hostConfig"`
	Networks     []string              `json:"networks"`
	Running      bool                  `json:"running"`
	Started      bool                  `json:"started"`
	Stopping     bool                  `json:"stopping"`
	PodName      string                `json:"podName"`
	StartedAt    time.Time             `json:"startedAt"`
	FinishedAt   time.Time             `json:"finishedAt"`
	RestartCount int                   `json:"restartCount"`
	ExitCode     int                   `json:"exitCode"`
	OOMKilled    bool                  `json:"oomKilled"`
	Error        string                `json:"error"`
}

// entry is a record and what is known about its pod. op serialises start, stop,
// removal and the handling of an exit; every other field is guarded by Runtime.mu.
type entry struct {
	op       sync.Mutex
	rec      record
	pod      *pod
	ready    bool
	listener []net.Listener
}

// view is a consistent copy of an entry.
type view struct {
	record
	pod   *pod
	ready bool
}

// exit is why a container stopped.
type exit struct {
	code    int
	oom     bool
	message string
	missing bool
}

// Start reads the panel's own pod, resumes known containers and serves the
// Docker API. Close must be called when the panel exits.
func Start(ctx context.Context, opts Options) (*Runtime, error) {
	kube, err := inClusterClient()
	if err != nil {
		return nil, err
	}
	hostname, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	p, err := ownPod(ctx, kube, hostname)
	if err != nil {
		return nil, fmt.Errorf("read the panel's own pod %s/%s: %w", kube.namespace, hostname, err)
	}
	self, err := describeSelf(p, opts.DataDir, os.Getuid(), os.Getgid())
	if err != nil {
		return nil, err
	}
	if label, err := os.ReadFile("/proc/self/attr/current"); err == nil && self.seLinux == nil && seLinuxCategories.Match(label) {
		return nil, errors.New("this node uses SELinux, so every pod would relabel the shared volume and lock the others out; " +
			"set securityContext.seLinuxOptions.level on the panel pod, for example s0:c417,c902")
	}
	r, err := newRuntime(kube, self, opts)
	if err != nil {
		return nil, err
	}
	// The panel routes players to running servers as soon as it can connect.
	r.sync(ctx)
	if err := r.serve(strings.TrimPrefix(Host, "unix://")); err != nil {
		return nil, err
	}
	return r, nil
}

var seLinuxCategories = regexp.MustCompile(`:s0:c\d+`)

// ownPod waits for the pod's address, which is published shortly after start.
func ownPod(ctx context.Context, kube *kubeClient, name string) (*pod, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		p, err := kube.getPod(ctx, name)
		if err == nil && p.Status.PodIP != "" {
			return p, nil
		}
		var refused *apiError
		if errors.As(err, &refused) && refused.Code < 500 {
			return nil, err
		}
		if err == nil {
			err = errors.New("the pod has no address yet")
		}
		if !sleep(ctx, time.Second) {
			return nil, err
		}
	}
}

func newRuntime(kube *kubeClient, self selfPod, opts Options) (*Runtime, error) {
	claim, sub, _ := self.locate(opts.DataDir)
	sum := sha256.Sum256([]byte(kube.namespace + "\x00" + claim + "\x00" + sub))
	r := &Runtime{
		kube: kube, self: self, log: opts.Log, network: opts.NetworkName,
		id:         "kubernetes-" + hex.EncodeToString(sum[:16]),
		stateDir:   filepath.Join(opts.DataDir, ".kube-runtime"),
		containers: map[string]*entry{}, execs: map[string]*execRecord{},
		images: map[string]string{}, watchers: map[chan events.Message]struct{}{},
	}
	if err := os.MkdirAll(r.stateDir, 0o700); err != nil {
		return nil, err
	}
	return r, r.load()
}

func (r *Runtime) load() error {
	files, err := filepath.Glob(filepath.Join(r.stateDir, "*.json"))
	if err != nil {
		return err
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		e := &entry{}
		if err := json.Unmarshal(raw, &e.rec); err != nil || e.rec.Config == nil || e.rec.HostConfig == nil || len(e.rec.ID) != 64 {
			return fmt.Errorf("container record %s is damaged; move it away to start without it: %w", file, err)
		}
		r.containers[e.rec.ID] = e
		if e.rec.Running {
			if e.listener, err = r.openPorts(e, &e.rec); err != nil {
				r.log.Warn("Ports of %s are not available: %v", e.rec.Name, err)
			}
		}
	}
	return nil
}

func (r *Runtime) serve(socket string) error {
	// A container restart keeps the pod's volumes, and the old socket with them.
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.server = &http.Server{Handler: r.handler(), ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	r.done.Go(func() { _ = r.server.Serve(listener) })
	r.done.Go(func() {
		for sleep(ctx, syncInterval) {
			r.sync(ctx)
		}
	})
	return nil
}

// Describe says where containers will run, for the startup log.
func (r *Runtime) Describe() string {
	level := "none"
	if r.self.seLinux != nil {
		level = r.self.seLinux.Level
	}
	return fmt.Sprintf("namespace %s, node %s, uid %d, SELinux level %s", r.kube.namespace, r.self.nodeName, r.self.uid, level)
}

// Close stops serving. Pods keep running and are picked up at the next start.
func (r *Runtime) Close() {
	r.cancel()
	_ = r.server.Close()
	r.mu.Lock()
	for _, e := range r.containers {
		closeAll(e.listener)
	}
	r.mu.Unlock()
	r.done.Wait()
}

func (r *Runtime) view(e *entry) view {
	r.mu.Lock()
	defer r.mu.Unlock()
	return view{record: e.rec, pod: e.pod, ready: e.ready}
}

// find resolves an id, a name or an unambiguous id prefix, as Docker does.
func (r *Runtime) find(ref string) (*entry, error) {
	ref = strings.TrimPrefix(ref, "/")
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.containers[ref]; ok {
		return e, nil
	}
	var match *entry
	for id, e := range r.containers {
		if e.rec.Name == ref {
			return e, nil
		}
		if len(ref) >= 12 && strings.HasPrefix(id, ref) {
			if match != nil {
				return nil, fail(http.StatusBadRequest, "multiple containers match %s", ref)
			}
			match = e
		}
	}
	if match == nil {
		return nil, fail(http.StatusNotFound, "No such container: %s", ref)
	}
	return match, nil
}

func (r *Runtime) save(rec record) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writeFile(filepath.Join(r.stateDir, rec.ID+".json"), raw)
}

// update changes a record and stores it.
func (r *Runtime) update(e *entry, change func(*record)) error {
	r.mu.Lock()
	change(&e.rec)
	rec := e.rec
	r.mu.Unlock()
	return r.save(rec)
}

func (r *Runtime) create(name string, req container.CreateRequest) (*record, error) {
	if req.Config == nil {
		return nil, fail(http.StatusBadRequest, "config cannot be empty")
	}
	rec := record{ID: randomHex(32), Name: strings.TrimPrefix(name, "/"), Created: time.Now().UTC(), Config: req.Config, HostConfig: req.HostConfig}
	if rec.HostConfig == nil {
		rec.HostConfig = &container.HostConfig{}
	}
	if rec.Name == "" {
		rec.Name = "container-" + rec.ID[:12]
	}
	if req.NetworkingConfig != nil {
		for network := range req.NetworkingConfig.EndpointsConfig {
			rec.Networks = append(rec.Networks, network)
		}
	}
	if len(rec.Networks) == 0 {
		rec.Networks = []string{r.network}
	}
	// Refuse now what could never start.
	if _, err := buildPod(r.self, r.kube.namespace, "check", &rec); err != nil {
		return nil, fail(http.StatusBadRequest, "%v", err)
	}
	r.mu.Lock()
	for id, e := range r.containers {
		if e.rec.Name == rec.Name {
			r.mu.Unlock()
			return nil, fail(http.StatusConflict, "Conflict. The container name %q is already in use by container %q. You have to remove (or rename) that container to be able to reuse that name.", "/"+rec.Name, id)
		}
	}
	r.containers[rec.ID] = &entry{rec: rec}
	r.mu.Unlock()
	if err := r.save(rec); err != nil {
		r.mu.Lock()
		delete(r.containers, rec.ID)
		r.mu.Unlock()
		return nil, err
	}
	r.emit(&rec, events.ActionCreate, nil)
	return &rec, nil
}

var errNotModified = fail(http.StatusNotModified, "")

func (r *Runtime) start(ctx context.Context, e *entry) error {
	podName, err := r.launch(ctx, e)
	if err != nil {
		return err
	}
	// Docker answers once the process runs. An image pull can take minutes, so
	// after a short wait the container simply reports that it is starting.
	deadline := time.Now().Add(startWait)
	for time.Now().Before(deadline) {
		p, err := r.kube.getPod(ctx, podName)
		if err == nil {
			if why := r.observe(e, p); why != nil {
				r.finish(e, podName, *why)
				return fail(http.StatusInternalServerError, "container did not start: %s", why.message)
			}
			if cs := p.mainStatus(); cs != nil && cs.State.Running != nil {
				return nil
			}
		}
		if !sleep(ctx, pollInterval) {
			return nil
		}
	}
	return nil
}

func (r *Runtime) launch(ctx context.Context, e *entry) (string, error) {
	e.op.Lock()
	defer e.op.Unlock()
	rec := r.view(e).record
	if rec.Running {
		return "", errNotModified
	}
	podName := podBaseName(rec.Name) + "-" + randomHex(3)
	p, err := buildPod(r.self, r.kube.namespace, podName, &rec)
	if err != nil {
		return "", fail(http.StatusBadRequest, "%v", err)
	}
	mounts, err := dockerMounts(rec.HostConfig)
	if err != nil {
		return "", err
	}
	for _, m := range mounts {
		// A missing sub-path would be created by the kubelet, owned by root.
		if _, err := os.Stat(m.Source); errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(m.Source, 0o775); err != nil {
				return "", err
			}
		}
	}
	ports, err := r.openPorts(e, &rec)
	if err != nil {
		return "", err
	}
	// Recorded before the pod exists, so an interrupted start cannot leave a pod
	// that nothing knows about.
	before := rec
	err = r.update(e, func(rec *record) {
		rec.Running, rec.Started, rec.Stopping, rec.PodName, rec.StartedAt = true, true, false, podName, time.Now().UTC()
		rec.FinishedAt, rec.RestartCount, rec.ExitCode, rec.OOMKilled, rec.Error = time.Time{}, 0, 0, false, ""
		e.pod, e.ready, e.listener = nil, false, ports
	})
	if err == nil {
		err = r.kube.createPod(context.WithoutCancel(ctx), p)
	}
	if err != nil {
		closeAll(ports)
		_ = r.update(e, func(rec *record) { *rec, e.listener = before, nil })
		return "", err
	}
	_ = os.Remove(r.logFile(rec.ID))
	r.emit(&rec, events.ActionStart, nil)
	return podName, nil
}

// stop ends the pod and keeps its last output.
func (r *Runtime) stop(ctx context.Context, e *entry, grace int) error {
	e.op.Lock()
	defer e.op.Unlock()
	return r.stopLocked(ctx, e, grace)
}

func (r *Runtime) stopLocked(ctx context.Context, e *entry, grace int) error {
	rec := r.view(e).record
	if !rec.Running {
		return errNotModified
	}
	grace = max(grace, 1)
	// The caller giving up must not leave a half-stopped container.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(grace)*time.Second+time.Minute)
	defer cancel()

	// Opened before the deletion, which can take the pod's log with it.
	output := &tailBuffer{}
	copied := make(chan struct{})
	if body, err := r.kube.podLogs(ctx, rec.PodName, logOptions{follow: true, timestamps: true, tail: savedLogLines}); err == nil {
		go func() {
			defer close(copied)
			_, _ = io.Copy(output, body)
			_ = body.Close()
		}()
	} else {
		close(copied)
	}

	// If the panel exits before the pod does, its next start must read this as a
	// stop and not as a crash.
	if err := r.update(e, func(rec *record) { rec.Stopping = true }); err != nil {
		return err
	}
	began := time.Now()
	if err := r.kube.deletePod(ctx, rec.PodName, grace); err != nil && !isNotFound(err) {
		return err
	}
	why := exit{code: -1}
	for {
		p, err := r.kube.getPod(ctx, rec.PodName)
		if isNotFound(err) {
			break
		}
		if err == nil {
			if cs := p.mainStatus(); cs != nil && cs.State.Terminated != nil {
				why = exitOf(cs.State.Terminated)
			}
		}
		if !sleep(ctx, pollInterval) {
			return fail(http.StatusInternalServerError, "pod %s did not stop within %s", rec.PodName, time.Since(began).Round(time.Second))
		}
	}
	if why.code < 0 {
		why.code = 0
		if time.Since(began) >= time.Duration(grace)*time.Second {
			why.code = exitKilled
		}
	}
	select {
	case <-copied:
	case <-time.After(2 * time.Second):
		cancel()
		<-copied
	}
	r.stopped(e, why, output.Bytes())
	return nil
}

// finish handles a container that ended by itself, or a pod that disappeared.
func (r *Runtime) finish(e *entry, podName string, why exit) {
	e.op.Lock()
	defer e.op.Unlock()
	rec := r.view(e).record
	if !rec.Running || rec.PodName != podName {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if why.missing {
		if _, err := r.kube.getPod(ctx, podName); !isNotFound(err) {
			return
		}
	}
	output := &tailBuffer{}
	if body, err := r.kube.podLogs(ctx, podName, logOptions{timestamps: true, tail: savedLogLines}); err == nil {
		_, _ = io.Copy(output, body)
		_ = body.Close()
	}
	if err := r.kube.deletePod(ctx, podName, 1); err != nil && !isNotFound(err) {
		r.log.Warn("Pod %s of %s was not deleted: %v", podName, rec.Name, err)
	}
	r.stopped(e, why, output.Bytes())
}

func (r *Runtime) stopped(e *entry, why exit, output []byte) {
	now := time.Now().UTC()
	if why.message != "" {
		output = append(output, []byte(now.Format(time.RFC3339Nano)+" "+why.message+"\n")...)
	}
	var rec record
	err := r.update(e, func(stored *record) {
		stored.Running, stored.Stopping, stored.FinishedAt = false, false, now
		stored.ExitCode, stored.OOMKilled, stored.Error = why.code, why.oom, why.message
		closeAll(e.listener)
		e.pod, e.ready, e.listener = nil, false, nil
		rec = *stored
	})
	if err = errors.Join(err, writeFile(r.logFile(rec.ID), output)); err != nil {
		r.log.Error("The stopped state of %s was not saved: %v", rec.Name, err)
	}
	if why.oom {
		r.emit(&rec, events.ActionOOM, nil)
	}
	r.emit(&rec, events.ActionDie, map[string]string{"exitCode": strconv.Itoa(why.code)})
}

func (r *Runtime) remove(ctx context.Context, e *entry, force bool) error {
	e.op.Lock()
	defer e.op.Unlock()
	rec := r.view(e).record
	if rec.Running {
		if !force {
			return fail(http.StatusConflict, "cannot remove container %q: container is running: stop the container before removing or force remove", "/"+rec.Name)
		}
		if err := r.stopLocked(ctx, e, 1); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(r.stateDir, rec.ID+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = os.Remove(r.logFile(rec.ID))
	r.mu.Lock()
	delete(r.containers, rec.ID)
	r.mu.Unlock()
	r.emit(&rec, events.ActionDestroy, nil)
	return nil
}

func (r *Runtime) rename(e *entry, name string) error {
	name = strings.TrimPrefix(name, "/")
	if name == "" {
		return fail(http.StatusBadRequest, "new name cannot be empty")
	}
	if other, err := r.find(name); err == nil && other != e {
		return fail(http.StatusConflict, "Conflict. The container name %q is already in use by container %q.", "/"+name, r.view(other).ID)
	}
	if err := r.update(e, func(rec *record) { rec.Name = name }); err != nil {
		return err
	}
	rec := r.view(e).record
	r.emit(&rec, events.ActionRename, nil)
	return nil
}

func (r *Runtime) setRestartPolicy(e *entry, policy container.RestartPolicy) error {
	return r.update(e, func(rec *record) {
		host := *rec.HostConfig
		host.RestartPolicy = policy
		rec.HostConfig = &host
	})
}

// sync compares running containers with their pods.
func (r *Runtime) sync(ctx context.Context) {
	r.mu.Lock()
	running := map[*entry]record{}
	for _, e := range r.containers {
		if e.rec.Running {
			running[e] = e.rec
		}
	}
	r.mu.Unlock()
	if len(running) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	pods, err := r.kube.listPods(ctx, labelManagedBy+"="+managedByValue)
	if err != nil {
		if ctx.Err() == nil {
			r.log.Warn("Pods could not be listed: %v", err)
		}
		return
	}
	for e, rec := range running {
		name := rec.PodName
		why := &exit{code: exitKilled, message: "the pod was deleted outside the panel", missing: true}
		if rec.Stopping {
			why = &exit{missing: true}
		}
		if i := slices.IndexFunc(pods, func(p pod) bool { return p.Metadata.Name == name }); i >= 0 {
			why = r.observe(e, &pods[i])
		}
		if why != nil {
			r.done.Go(func() { r.finish(e, name, *why) })
		}
	}
}

// observe stores what a pod says and returns a reason when the container is over.
func (r *Runtime) observe(e *entry, p *pod) *exit {
	r.mu.Lock()
	if !e.rec.Running || e.rec.PodName != p.Metadata.Name {
		r.mu.Unlock()
		return nil
	}
	e.pod = p
	cs := p.mainStatus()
	restarted, becameReady := false, false
	if cs != nil {
		restarted, e.rec.RestartCount = cs.RestartCount > e.rec.RestartCount, cs.RestartCount
		becameReady = cs.Ready && !e.ready
		e.ready = e.ready || cs.Ready
		if cs.ImageID != "" {
			r.images[e.rec.Config.Image] = cs.ImageID
		}
	}
	rec := e.rec
	r.mu.Unlock()

	if restarted {
		code := 0
		if cs.LastState.Terminated != nil {
			code = cs.LastState.Terminated.ExitCode
		}
		r.emit(&rec, events.ActionDie, map[string]string{"exitCode": strconv.Itoa(code)})
		r.emit(&rec, events.ActionStart, nil)
	}
	if becameReady {
		r.emit(&rec, events.ActionHealthStatusHealthy, nil)
	}
	if p.Metadata.DeletionTimestamp != nil {
		return nil
	}
	return ended(p, &rec)
}

// ended decides whether a pod will not run its container any more.
func ended(p *pod, rec *record) *exit {
	cs := p.mainStatus()
	if p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed" {
		if cs != nil && cs.State.Terminated != nil {
			why := exitOf(cs.State.Terminated)
			return &why
		}
		return &exit{code: exitKilled, message: strings.TrimSpace(p.Status.Reason + " " + p.Status.Message)}
	}
	for _, condition := range p.Status.Conditions {
		if condition.Type == "PodScheduled" && condition.Status == "False" && time.Since(rec.StartedAt) > unschedulableWait {
			return &exit{code: exitCannotStart, message: "the pod could not be scheduled: " + condition.Message}
		}
	}
	if cs == nil || cs.State.Waiting == nil {
		return nil
	}
	switch cs.State.Waiting.Reason {
	case "ImagePullBackOff", "InvalidImageName", "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
		return &exit{code: exitCannotStart, message: cs.State.Waiting.Reason + ": " + cs.State.Waiting.Message}
	}
	policy := rec.HostConfig.RestartPolicy
	exhausted := policy.IsOnFailure() && policy.MaximumRetryCount > 0 && cs.RestartCount >= policy.MaximumRetryCount
	if last := cs.LastState.Terminated; last != nil && (exhausted || policy.IsNone()) {
		why := exitOf(last)
		return &why
	}
	return nil
}

func exitOf(t *terminated) exit {
	return exit{code: t.ExitCode, oom: t.Reason == "OOMKilled", message: t.Message}
}

func (p *pod) mainStatus() *containerStatus {
	if len(p.Status.ContainerStatuses) == 0 {
		return nil
	}
	return &p.Status.ContainerStatuses[0]
}

// openPorts listens on the ports Docker would publish and forwards them to the
// pod. TCP only: the panel publishes UDP for Bedrock add-ons, which need more
// than a byte copy.
func (r *Runtime) openPorts(e *entry, rec *record) ([]net.Listener, error) {
	var open []net.Listener
	for port, bindings := range rec.HostConfig.PortBindings {
		for _, b := range bindings {
			if b.HostPort == "" {
				continue
			}
			if port.Proto() != "tcp" {
				r.log.Warn("Port %s of %s is not published: only TCP is forwarded on Kubernetes", port, rec.Name)
				continue
			}
			host := ""
			if b.HostIP.IsValid() {
				host = b.HostIP.String()
			}
			l, err := net.Listen("tcp", net.JoinHostPort(host, b.HostPort))
			if err != nil {
				closeAll(open)
				return nil, fail(http.StatusInternalServerError, "port is already allocated: %v", err)
			}
			open = append(open, l)
			go r.forward(l, e, strconv.Itoa(int(port.Num())))
		}
	}
	return open, nil
}

func (r *Runtime) forward(l net.Listener, e *entry, port string) {
	for {
		in, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = in.Close() }()
			v := r.view(e)
			if v.pod == nil || v.pod.Status.PodIP == "" {
				return
			}
			out, err := net.DialTimeout("tcp", net.JoinHostPort(v.pod.Status.PodIP, port), 5*time.Second)
			if err != nil {
				return
			}
			defer func() { _ = out.Close() }()
			finished := make(chan struct{})
			go func() {
				_, _ = io.Copy(out, in)
				_ = out.(*net.TCPConn).CloseWrite()
				close(finished)
			}()
			_, _ = io.Copy(in, out)
			_ = in.(*net.TCPConn).CloseWrite()
			<-finished
		}()
	}
}

func closeAll(listeners []net.Listener) {
	for _, l := range listeners {
		_ = l.Close()
	}
}

func (r *Runtime) emit(rec *record, action events.Action, extra map[string]string) {
	attributes := map[string]string{"name": rec.Name, "image": rec.Config.Image}
	for k, v := range rec.Config.Labels {
		attributes[k] = v
	}
	for k, v := range extra {
		attributes[k] = v
	}
	now := time.Now()
	msg := events.Message{Type: events.ContainerEventType, Action: action, Scope: "local",
		Actor: events.Actor{ID: rec.ID, Attributes: attributes}, Time: now.Unix(), TimeNano: now.UnixNano()}
	r.mu.Lock()
	defer r.mu.Unlock()
	for ch := range r.watchers {
		select {
		case ch <- msg:
		default: // The panel's periodic sweep covers a dropped event.
		}
	}
}

func (r *Runtime) logFile(id string) string { return filepath.Join(r.stateDir, id+".log") }

// tailBuffer keeps the last savedLogBytes written to it.
type tailBuffer struct{ buf bytes.Buffer }

func (b *tailBuffer) Write(p []byte) (int, error) {
	n, err := b.buf.Write(p)
	if extra := b.buf.Len() - savedLogBytes; extra > 0 {
		b.buf.Next(extra)
	}
	return n, err
}

func (b *tailBuffer) Bytes() []byte { return b.buf.Bytes() }

func writeFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

var notInPodName = regexp.MustCompile(`[^a-z0-9-]+`)

// podBaseName leaves room for the suffix in a 63-character name.
func podBaseName(name string) string {
	name = strings.Trim(notInPodName.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(name) > 56 {
		name = strings.TrimRight(name[:56], "-")
	}
	if name == "" {
		return "container"
	}
	return name
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
