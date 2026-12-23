// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package kuberuntime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/distribution/reference"
	"github.com/docker/go-units"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/system"
)

// apiVersion is the Docker API level whose response shapes this file follows.
const apiVersion = "1.52"

type httpError struct {
	code    int
	message string
}

func (e *httpError) Error() string { return e.message }

func fail(code int, format string, args ...any) error {
	return &httpError{code: code, message: fmt.Sprintf(format, args...)}
}

var versionPrefix = regexp.MustCompile(`^/v1\.\d+/`)

func (r *Runtime) handler() http.Handler {
	mux := http.NewServeMux()
	route := func(pattern string, h func(http.ResponseWriter, *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, req *http.Request) { answer(w, h(w, req)) })
	}
	// with resolves the container named in the path.
	with := func(h func(http.ResponseWriter, *http.Request, *entry) error) func(http.ResponseWriter, *http.Request) error {
		return func(w http.ResponseWriter, req *http.Request) error {
			e, err := r.find(req.PathValue("id"))
			if err != nil {
				return err
			}
			return h(w, req, e)
		}
	}
	route("GET /_ping", func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Api-Version", apiVersion)
		w.Header().Set("Ostype", "linux")
		_, err := io.WriteString(w, "OK")
		return err
	})
	route("GET /info", r.getInfo)
	route("GET /events", r.getEvents)
	route("GET /system/df", func(w http.ResponseWriter, _ *http.Request) error {
		return reply(w, http.StatusOK, system.DiskUsage{ImageUsage: &image.DiskUsage{}})
	})

	route("GET /containers/json", r.listContainers)
	route("POST /containers/create", r.postCreate)
	route("GET /containers/{id}/json", with(func(w http.ResponseWriter, _ *http.Request, e *entry) error {
		return reply(w, http.StatusOK, r.inspect(r.view(e)))
	}))
	route("POST /containers/{id}/start", with(func(_ http.ResponseWriter, req *http.Request, e *entry) error {
		return r.start(req.Context(), e)
	}))
	route("POST /containers/{id}/stop", with(func(_ http.ResponseWriter, req *http.Request, e *entry) error {
		grace, err := strconv.Atoi(req.URL.Query().Get("t"))
		if err != nil {
			grace = 10
		}
		return r.stop(req.Context(), e, grace)
	}))
	route("POST /containers/{id}/kill", with(func(_ http.ResponseWriter, req *http.Request, e *entry) error {
		err := r.stop(req.Context(), e, 1)
		if errors.Is(err, errNotModified) {
			return fail(http.StatusConflict, "container is not running")
		}
		return err
	}))
	route("DELETE /containers/{id}", with(func(_ http.ResponseWriter, req *http.Request, e *entry) error {
		return r.remove(req.Context(), e, flag(req.URL.Query(), "force"))
	}))
	route("POST /containers/{id}/rename", with(func(_ http.ResponseWriter, req *http.Request, e *entry) error {
		return r.rename(e, req.URL.Query().Get("name"))
	}))
	route("POST /containers/{id}/update", with(func(w http.ResponseWriter, req *http.Request, e *entry) error {
		var body struct{ RestartPolicy container.RestartPolicy }
		if err := decode(req, &body); err != nil {
			return err
		}
		if err := r.setRestartPolicy(e, body.RestartPolicy); err != nil {
			return err
		}
		return reply(w, http.StatusOK, container.UpdateResponse{Warnings: []string{}})
	}))
	route("GET /containers/{id}/logs", with(r.getLogs))
	route("GET /containers/{id}/stats", with(r.getStats))
	route("POST /containers/{id}/exec", with(r.postExec))
	route("POST /exec/{exec}/start", r.startExec)
	route("GET /exec/{exec}/json", r.inspectExec)

	// Kubernetes pulls images when a pod starts, and gives pods one flat network.
	route("GET /images/", r.getImage)
	route("POST /images/create", func(w http.ResponseWriter, _ *http.Request) error {
		return reply(w, http.StatusOK, map[string]string{"status": "Kubernetes pulls the image when the container starts"})
	})
	route("GET /networks", func(w http.ResponseWriter, _ *http.Request) error {
		return reply(w, http.StatusOK, []network.Summary{{Network: network.Network{Name: r.network, ID: r.network, Driver: "kubernetes", Scope: "local"}}})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		answer(w, fail(http.StatusNotImplemented, "%s %s is not available on Kubernetes", req.Method, req.URL.Path))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		req.URL.Path = versionPrefix.ReplaceAllString(req.URL.Path, "/")
		req.URL.RawPath = ""
		mux.ServeHTTP(w, req)
	})
}

func answer(w http.ResponseWriter, err error) {
	if err == nil {
		// Handlers with a body have already written their status.
		if w.Header().Get("Content-Type") == "" && w.Header().Get("Api-Version") == "" {
			w.WriteHeader(http.StatusNoContent)
		}
		return
	}
	code := http.StatusInternalServerError
	var known *httpError
	var refused *apiError
	switch {
	case errors.As(err, &known):
		code = known.code
	case errors.As(err, &refused) && refused.Code >= 400 && refused.Code < 500 && refused.Code != http.StatusNotFound:
		// A Kubernetes 404 is not "no such container", which callers act on.
		code = refused.Code
	}
	if code == http.StatusNotModified {
		w.WriteHeader(code)
		return
	}
	_ = reply(w, code, map[string]string{"message": err.Error()})
}

func reply(w http.ResponseWriter, code int, body any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	return json.NewEncoder(w).Encode(body)
}

func decode(req *http.Request, into any) error {
	if err := json.NewDecoder(io.LimitReader(req.Body, 4<<20)).Decode(into); err != nil && !errors.Is(err, io.EOF) {
		return fail(http.StatusBadRequest, "invalid JSON: %v", err)
	}
	return nil
}

func flag(q url.Values, name string) bool { return q.Get(name) == "1" || q.Get(name) == "true" }

func dockerArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	default:
		return runtime.GOARCH
	}
}

func (r *Runtime) getInfo(w http.ResponseWriter, _ *http.Request) error {
	r.mu.Lock()
	total, active := len(r.containers), 0
	for _, e := range r.containers {
		if e.rec.Running {
			active++
		}
	}
	r.mu.Unlock()
	return reply(w, http.StatusOK, system.Info{
		ID: r.id, Name: r.self.nodeName, Driver: "kubernetes", ServerVersion: "kubernetes", OperatingSystem: "Kubernetes",
		OSType: "linux", Architecture: dockerArch(), NCPU: runtime.NumCPU(), MemTotal: hostMemory(), CgroupVersion: "2",
		Containers: total, ContainersRunning: active, ContainersStopped: total - active,
		MemoryLimit: true, SwapLimit: true, SecurityOptions: []string{"name=seccomp,profile=default"},
	})
}

func hostMemory() int64 {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(raw)) {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "MemTotal:" {
			kb, _ := strconv.ParseInt(fields[1], 10, 64)
			return kb * 1024
		}
	}
	return 0
}

// filters is Docker's {"key":{"value":true}} query parameter.
type filters map[string]map[string]bool

func parseFilters(req *http.Request) (filters, error) {
	f := filters{}
	if raw := req.URL.Query().Get("filters"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &f); err != nil {
			return nil, fail(http.StatusBadRequest, "invalid filters: %v", err)
		}
	}
	return f, nil
}

func (f filters) any(key string, match func(string) bool) bool {
	if len(f[key]) == 0 {
		return true
	}
	for value := range f[key] {
		if match(value) {
			return true
		}
	}
	return false
}

func (f filters) labels(labels map[string]string) bool {
	for want := range f["label"] {
		key, value, exact := strings.Cut(want, "=")
		if got, ok := labels[key]; !ok || (exact && got != value) {
			return false
		}
	}
	return true
}

func (r *Runtime) getEvents(w http.ResponseWriter, req *http.Request) error {
	f, err := parseFilters(req)
	if err != nil {
		return err
	}
	ch := make(chan events.Message, 256)
	r.mu.Lock()
	r.watchers[ch] = struct{}{}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.watchers, ch)
		r.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	flush(w)
	encoder := json.NewEncoder(w)
	for {
		select {
		case <-req.Context().Done():
			return nil
		case msg := <-ch:
			if !f.any("type", func(v string) bool { return v == string(msg.Type) }) || !f.labels(msg.Actor.Attributes) {
				continue
			}
			if encoder.Encode(msg) != nil {
				return nil
			}
			flush(w)
		}
	}
}

func (r *Runtime) postCreate(w http.ResponseWriter, req *http.Request) error {
	var body container.CreateRequest
	if err := decode(req, &body); err != nil {
		return err
	}
	rec, err := r.create(req.URL.Query().Get("name"), body)
	if err != nil {
		return err
	}
	return reply(w, http.StatusCreated, container.CreateResponse{ID: rec.ID, Warnings: []string{}})
}

func (r *Runtime) listContainers(w http.ResponseWriter, req *http.Request) error {
	f, err := parseFilters(req)
	if err != nil {
		return err
	}
	r.mu.Lock()
	entries := make([]*entry, 0, len(r.containers))
	for _, e := range r.containers {
		entries = append(entries, e)
	}
	r.mu.Unlock()
	list := []container.Summary{}
	for _, e := range entries {
		v := r.view(e)
		full := r.inspect(v)
		if (!v.Running && !flag(req.URL.Query(), "all")) || !f.labels(v.Config.Labels) ||
			!f.any("name", func(s string) bool { return strings.Contains(full.Name, s) }) ||
			!f.any("id", func(s string) bool { return strings.HasPrefix(v.ID, s) }) ||
			!f.any("status", func(s string) bool { return s == string(full.State.Status) }) {
			continue
		}
		list = append(list, container.Summary{
			ID: v.ID, Names: []string{full.Name}, Image: v.Config.Image, ImageID: full.Image, Created: v.Created.Unix(),
			Ports: publishedPorts(v), Labels: v.Config.Labels, State: full.State.Status, Status: string(full.State.Status),
			NetworkSettings: &container.NetworkSettingsSummary{Networks: full.NetworkSettings.Networks}, Mounts: full.Mounts,
		})
	}
	return reply(w, http.StatusOK, list)
}

func publishedPorts(v view) []container.PortSummary {
	ports := []container.PortSummary{}
	if !v.Running {
		return ports
	}
	for port, bindings := range v.HostConfig.PortBindings {
		for _, b := range bindings {
			if public, err := strconv.ParseUint(b.HostPort, 10, 16); err == nil {
				ports = append(ports, container.PortSummary{IP: b.HostIP, PrivatePort: port.Num(), PublicPort: uint16(public), Type: string(port.Proto())})
			}
		}
	}
	return ports
}

// state maps a record and its pod onto Docker's container states.
func state(v view) *container.State {
	s := &container.State{Status: container.StateExited, ExitCode: v.ExitCode, OOMKilled: v.OOMKilled, Error: v.Error,
		StartedAt: v.StartedAt.Format(time.RFC3339Nano), FinishedAt: v.FinishedAt.Format(time.RFC3339Nano)}
	if !v.Started {
		s.Status = container.StateCreated
	}
	if !v.Running {
		return s
	}
	s.Status, s.Running = container.StateRunning, true
	var cs *containerStatus
	if v.pod != nil {
		cs = v.pod.mainStatus()
	}
	if cs != nil && cs.State.Running != nil {
		s.StartedAt = cs.State.Running.StartedAt.Format(time.RFC3339Nano)
	} else if cs != nil && cs.LastState.Terminated != nil {
		s.Status, s.Restarting, s.ExitCode = container.StateRestarting, true, cs.LastState.Terminated.ExitCode
	}
	switch {
	case readinessProbe(v.Config) == nil:
		// Without a health check, a pod that is still being set up would look usable.
		if cs == nil || (cs.State.Running == nil && !s.Restarting) {
			s.Health = &container.Health{Status: container.Starting}
		}
	case cs != nil && cs.Ready:
		s.Health = &container.Health{Status: container.Healthy}
	case v.ready:
		s.Health = &container.Health{Status: container.Unhealthy}
	default:
		s.Health = &container.Health{Status: container.Starting}
	}
	return s
}

func (r *Runtime) inspect(v view) container.InspectResponse {
	endpoint := &network.EndpointSettings{NetworkID: r.network}
	if v.Running && v.pod != nil {
		endpoint.IPAddress, _ = netip.ParseAddr(v.pod.Status.PodIP)
	}
	networks := map[string]*network.EndpointSettings{}
	for _, name := range v.Networks {
		networks[name] = endpoint
	}
	points := []container.MountPoint{}
	mounts, _ := dockerMounts(v.HostConfig)
	for _, m := range mounts {
		points = append(points, container.MountPoint{Type: mount.TypeBind, Source: m.Source, Destination: m.Target, RW: !m.ReadOnly})
	}
	id, _ := r.imageID(v.Config.Image)
	return container.InspectResponse{
		ID: v.ID, Name: "/" + v.Name, Created: v.Created.Format(time.RFC3339Nano), State: state(v), Image: id,
		RestartCount: v.RestartCount, Driver: "kubernetes", Platform: "linux", HostConfig: v.HostConfig, Config: v.Config, Mounts: points,
		NetworkSettings: &container.NetworkSettings{Ports: v.HostConfig.PortBindings, Networks: networks},
	}
}

// imageID is the digest a pod ran, once one has. Until then it is derived from
// the reference, because nothing can inspect an image that no pod has used.
func (r *Runtime) imageID(ref string) (id, repoDigest string) {
	r.mu.Lock()
	seen := r.images[ref]
	r.mu.Unlock()
	if repo, digest, ok := strings.Cut(seen, "@"); ok {
		if named, err := reference.ParseNormalizedNamed(repo); err == nil {
			return digest, reference.FamiliarName(named) + "@" + digest
		}
	}
	sum := sha256.Sum256([]byte(ref))
	return "sha256:" + hex.EncodeToString(sum[:]), ""
}

func (r *Runtime) getImage(w http.ResponseWriter, req *http.Request) error {
	ref, ok := strings.CutSuffix(strings.TrimPrefix(req.URL.Path, "/images/"), "/json")
	if !ok || ref == "" {
		return fail(http.StatusNotImplemented, "%s is not available on Kubernetes", req.URL.Path)
	}
	id, digest := r.imageID(ref)
	answer := image.InspectResponse{ID: id, RepoTags: []string{ref}, Os: "linux", Architecture: runtime.GOARCH}
	if digest != "" {
		answer.RepoDigests = []string{digest}
	}
	return reply(w, http.StatusOK, answer)
}

func (r *Runtime) getStats(w http.ResponseWriter, req *http.Request, e *entry) error {
	v := r.view(e)
	cpus := uint32(runtime.NumCPU())
	var nanocores, memory uint64
	if v.Running {
		// Metrics lag a new pod by up to a minute, so a miss is not an error.
		if m, err := r.kube.metrics(req.Context(), v.PodName); err == nil && len(m.Containers) > 0 {
			nanocores = parseCPU(m.Containers[0].Usage.CPU)
			if n, err := units.RAMInBytes(strings.TrimSuffix(m.Containers[0].Usage.Memory, "i")); err == nil && n > 0 {
				memory = uint64(n)
			}
		}
	}
	stats := container.StatsResponse{Read: time.Now(), OSType: "linux"}
	// One second of usage against one second of every core, from a zero baseline.
	stats.CPUStats.CPUUsage.TotalUsage = nanocores
	stats.CPUStats.SystemUsage = uint64(cpus) * uint64(time.Second)
	stats.CPUStats.OnlineCPUs = cpus
	stats.MemoryStats.Usage = memory
	stats.MemoryStats.Limit = uint64(max(v.HostConfig.Memory, 0))
	return reply(w, http.StatusOK, stats)
}

// parseCPU reads a Kubernetes CPU quantity as nanocores.
func parseCPU(s string) uint64 {
	scale := 1e9
	for suffix, factor := range map[string]float64{"n": 1, "u": 1e3, "m": 1e6} {
		if trimmed, ok := strings.CutSuffix(s, suffix); ok {
			s, scale = trimmed, factor
			break
		}
	}
	value, err := strconv.ParseFloat(s, 64)
	if err != nil || value < 0 {
		return 0
	}
	return uint64(value * scale)
}

func (r *Runtime) getLogs(w http.ResponseWriter, req *http.Request, e *entry) error {
	q := req.URL.Query()
	o := logOptions{follow: flag(q, "follow"), timestamps: flag(q, "timestamps"), tail: -1}
	if n, err := strconv.Atoi(q.Get("tail")); err == nil {
		o.tail = n
	}
	v := r.view(e)
	contentType, out := "application/vnd.docker.raw-stream", io.Writer(flushWriter{w})
	if !v.Config.Tty {
		contentType, out = "application/vnd.docker.multiplexed-stream", &frameWriter{w: flushWriter{w}, stream: 1}
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	flush(w)
	if !v.Running {
		return r.savedLogs(out, v.ID, o)
	}
	ctx := req.Context()
	for {
		body, err := r.kube.podLogs(ctx, v.PodName, o)
		if err == nil {
			_, err = io.Copy(out, body)
			_ = body.Close()
			if err != nil {
				return nil // The reader went away.
			}
			// The kubelet ends a stream when the container restarts.
			o.tail, o.since = -1, time.Now()
		}
		if !o.follow || !sleep(ctx, time.Second) {
			return nil
		}
		if now := r.view(e); !now.Running || now.PodName != v.PodName {
			return nil
		}
	}
}

// savedLogs replays the output kept when the pod ended.
func (r *Runtime) savedLogs(out io.Writer, id string, o logOptions) error {
	raw, err := os.ReadFile(r.logFile(id))
	if err != nil {
		return nil
	}
	lines := bytes.SplitAfter(raw, []byte("\n"))
	if n := len(lines); n > 0 && len(lines[n-1]) == 0 {
		lines = lines[:n-1]
	}
	if o.tail >= 0 && len(lines) > o.tail {
		lines = lines[len(lines)-o.tail:]
	}
	for _, line := range lines {
		if !o.timestamps {
			if _, rest, ok := bytes.Cut(line, []byte(" ")); ok {
				line = rest
			}
		}
		if _, err := out.Write(line); err != nil {
			return nil
		}
	}
	return nil
}

type execRecord struct {
	id        string
	container string
	podName   string
	command   []string
	running   bool
	exitCode  *int
}

func (r *Runtime) postExec(w http.ResponseWriter, req *http.Request, e *entry) error {
	var body container.ExecCreateRequest
	if err := decode(req, &body); err != nil {
		return err
	}
	if len(body.Cmd) == 0 {
		return fail(http.StatusBadRequest, "no exec command specified")
	}
	v := r.view(e)
	if !v.Running || v.pod == nil {
		return fail(http.StatusConflict, "container %s is not running", v.ID)
	}
	x := &execRecord{id: randomHex(32), container: v.ID, podName: v.PodName, command: body.Cmd}
	r.mu.Lock()
	r.execs[x.id] = x
	r.mu.Unlock()
	time.AfterFunc(10*time.Minute, func() {
		r.mu.Lock()
		delete(r.execs, x.id)
		r.mu.Unlock()
	})
	return reply(w, http.StatusCreated, container.ExecCreateResponse{ID: x.id})
}

func (r *Runtime) findExec(req *http.Request) (*execRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if x, ok := r.execs[req.PathValue("exec")]; ok {
		return x, nil
	}
	return nil, fail(http.StatusNotFound, "No such exec instance: %s", req.PathValue("exec"))
}

// startExec streams a command's output over the hijacked connection. Its input
// is not forwarded, because the panel never sends any.
func (r *Runtime) startExec(w http.ResponseWriter, req *http.Request) error {
	x, err := r.findExec(req)
	if err != nil {
		return err
	}
	var body container.ExecStartRequest
	if err := decode(req, &body); err != nil {
		return err
	}
	if body.Detach || body.Tty || !strings.EqualFold(req.Header.Get("Upgrade"), "tcp") {
		return fail(http.StatusNotImplemented, "only attached exec without a terminal is available on Kubernetes")
	}
	r.mu.Lock()
	again := x.running || x.exitCode != nil
	x.running = true
	r.mu.Unlock()
	if again {
		return fail(http.StatusConflict, "exec %s has already run", x.id)
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return fail(http.StatusInternalServerError, "connection cannot be hijacked")
	}
	conn, buffered, err := hijacker.Hijack()
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	// This tells the mux wrapper that the response is out of its hands.
	w.Header().Set("Content-Type", "hijacked")
	_, _ = io.WriteString(conn, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func(input *bufio.Reader) {
		_, _ = io.Copy(io.Discard, input)
		cancel()
	}(buffered.Reader)

	stdout := &frameWriter{w: conn, stream: 1}
	stderr := &frameWriter{w: conn, stream: 2}
	code, err := r.kube.exec(ctx, x.podName, x.command, stdout, stderr)
	if err != nil {
		code = 126
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
	}
	r.mu.Lock()
	x.running, x.exitCode = false, &code
	r.mu.Unlock()
	return nil
}

func (r *Runtime) inspectExec(w http.ResponseWriter, req *http.Request) error {
	x, err := r.findExec(req)
	if err != nil {
		return err
	}
	r.mu.Lock()
	answer := container.ExecInspectResponse{ID: x.id, Running: x.running, ExitCode: x.exitCode, ContainerID: x.container}
	r.mu.Unlock()
	return reply(w, http.StatusOK, answer)
}

// frameWriter writes Docker's multiplexed stream format.
type frameWriter struct {
	w      io.Writer
	stream byte
	mu     sync.Mutex
}

func (f *frameWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	frame := make([]byte, 8, 8+len(p))
	frame[0] = f.stream
	binary.BigEndian.PutUint32(frame[4:], uint32(len(p)))
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.w.Write(append(frame, p...)); err != nil {
		return 0, err
	}
	return len(p), nil
}

type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	flush(f.w)
	return n, err
}

func flush(w http.ResponseWriter) { _ = http.NewResponseController(w).Flush() }
