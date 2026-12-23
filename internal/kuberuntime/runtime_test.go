// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package kuberuntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/gorilla/websocket"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

type testLog struct{ t *testing.T }

func (l testLog) Info(f string, a ...any)  { l.t.Logf("INFO "+f, a...) }
func (l testLog) Warn(f string, a ...any)  { l.t.Logf("WARN "+f, a...) }
func (l testLog) Error(f string, a ...any) { l.t.Logf("ERROR "+f, a...) }

// fakeKube is a Kubernetes API with one namespace. It refuses pods that the
// restricted standard refuses, and a pod runs as soon as it is created.
type fakeKube struct {
	t    *testing.T
	mu   sync.Mutex
	pods map[string]*pod
	logs string
}

func (k *fakeKube) edit(name string, change func(*pod)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	change(k.pods[name])
}

func (k *fakeKube) only() (string, pod) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.pods) != 1 {
		k.t.Fatalf("%d pods exist, want 1", len(k.pods))
	}
	for name, p := range k.pods {
		return name, *p
	}
	return "", pod{}
}

func (k *fakeKube) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.pods)
}

func restrictedProblem(p *pod) string {
	sc := p.Spec.SecurityContext
	if sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot || sc.SeccompProfile == nil || sc.SeccompProfile.Type != "RuntimeDefault" {
		return "pod security context"
	}
	for _, v := range p.Spec.Volumes {
		if v.PersistentVolumeClaim == nil && v.EmptyDir == nil {
			return "volume type"
		}
	}
	for _, c := range p.Spec.Containers {
		s := c.SecurityContext
		if s == nil || s.AllowPrivilegeEscalation == nil || *s.AllowPrivilegeEscalation || s.RunAsUser == nil || *s.RunAsUser == 0 ||
			s.Capabilities == nil || len(s.Capabilities.Drop) != 1 || s.Capabilities.Drop[0] != "ALL" {
			return "container security context"
		}
	}
	return ""
}

func (k *fakeKube) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	refuse := func(code int, message string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": message})
	}
	if strings.HasPrefix(req.URL.Path, "/apis/metrics.k8s.io/") {
		_, _ = io.WriteString(w, `{"containers":[{"usage":{"cpu":"1500m","memory":"512Mi"}}]}`)
		return
	}
	rest := strings.TrimPrefix(req.URL.Path, "/api/v1/namespaces/games/pods")
	name, sub, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "/")
	if sub == "exec" {
		k.exec(w, req)
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if name == "" && req.Method == http.MethodPost {
		p := &pod{}
		if err := json.NewDecoder(req.Body).Decode(p); err != nil {
			refuse(400, err.Error())
			return
		}
		if problem := restrictedProblem(p); problem != "" {
			refuse(403, "violates PodSecurity: "+problem)
			return
		}
		p.Status = podStatus{Phase: "Running", PodIP: "127.0.0.1", ContainerStatuses: []containerStatus{{
			ImageID: "docker.io/itzg/minecraft-server@sha256:feed", State: containerState{Running: &running{StartedAt: time.Now()}}}}}
		k.pods[p.Metadata.Name] = p
		_ = json.NewEncoder(w).Encode(p)
		return
	}
	if name == "" {
		list := podList{}
		for _, p := range k.pods {
			list.Items = append(list.Items, *p)
		}
		_ = json.NewEncoder(w).Encode(list)
		return
	}
	p, ok := k.pods[name]
	if !ok {
		refuse(404, "pods \""+name+"\" not found")
		return
	}
	switch {
	case sub == "log":
		for line := range strings.Lines(k.logs) {
			if req.URL.Query().Get("timestamps") == "true" {
				line = "2026-12-23T10:00:00Z " + line
			}
			_, _ = io.WriteString(w, line)
		}
	case req.Method == http.MethodDelete:
		delete(k.pods, name)
		_ = json.NewEncoder(w).Encode(p)
	default:
		_ = json.NewEncoder(w).Encode(p)
	}
}

func (k *fakeKube) exec(w http.ResponseWriter, req *http.Request) {
	upgrader := websocket.Upgrader{Subprotocols: []string{"v4.channel.k8s.io"}}
	conn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	send := func(channel byte, s string) {
		_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{channel}, s...))
	}
	command := req.URL.Query()["command"]
	send(channelStdout, "ran "+strings.Join(command, " "))
	if command[0] == "false" {
		send(channelStderr, " badly")
		send(channelError, `{"status":"Failure","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"3"}]}}`)
		return
	}
	send(channelError, `{"status":"Success"}`)
}

type harness struct {
	kube    *fakeKube
	runtime *Runtime
	docker  *client.Client
	dataDir string
}

func startRuntime(t *testing.T, kube *fakeKube, dataDir string) *harness {
	t.Helper()
	api := httptest.NewServer(kube)
	t.Cleanup(api.Close)
	self := selfPod{nodeName: "node-1", podIP: "10.0.0.9", uid: 1000, gid: 1000, fsGroup: 1000, seLinux: &seLinuxOptions{Level: "s0:c1,c2"},
		mounts: []claimMount{{path: dataDir, claim: "panel-data"}}}
	r, err := newRuntime(newKubeClient(api.URL, "games", "", nil), self, Options{DataDir: dataDir, NetworkName: "panel-net", Log: testLog{t}})
	if err != nil {
		t.Fatal(err)
	}
	// t.TempDir is too long for a socket path on macOS.
	socketDir, err := os.MkdirTemp("/tmp", "kube")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	if err := r.serve(filepath.Join(socketDir, "docker.sock")); err != nil {
		t.Fatal(err)
	}
	docker, err := client.New(client.WithHost("unix://" + filepath.Join(socketDir, "docker.sock")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	return &harness{kube: kube, runtime: r, docker: docker, dataDir: dataDir}
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := startRuntime(t, &fakeKube{t: t, pods: map[string]*pod{}, logs: "[Server] one\n[Server] two\n"}, t.TempDir())
	t.Cleanup(func() { h.runtime.Close() })
	return h
}

func (h *harness) create(t *testing.T, name string, change func(*container.Config, *container.HostConfig)) (string, error) {
	t.Helper()
	config := &container.Config{Image: "itzg/minecraft-server:java25", Tty: true, Env: []string{"EULA=TRUE", "MOTD=$(HOME)"},
		Labels: map[string]string{"carbon-panel.managed": "true", "carbon-panel.server.id": name}}
	host := &container.HostConfig{
		CapDrop: []string{"ALL"}, CapAdd: []string{"CHOWN", "SETGID", "SETUID"}, ReadonlyRootfs: true,
		Mounts:        []mount.Mount{{Type: mount.TypeBind, Source: filepath.Join(h.dataDir, "servers", name), Target: "/data"}},
		Tmpfs:         map[string]string{"/tmp": "rw,noexec,nosuid,size=64m"},
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyOnFailure, MaximumRetryCount: 5},
		Resources:     container.Resources{Memory: 2 << 30},
	}
	if change != nil {
		change(config, host)
	}
	created, err := h.docker.ContainerCreate(t.Context(), client.ContainerCreateOptions{Name: name, Config: config, HostConfig: host,
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{"panel-net": {}}}})
	return created.ID, err
}

func (h *harness) mustRun(t *testing.T, name string) string {
	t.Helper()
	id, err := h.create(t, name, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.docker.ContainerStart(t.Context(), id, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	return id
}

func (h *harness) state(t *testing.T, ref string) *container.State {
	t.Helper()
	got, err := h.docker.ContainerInspect(t.Context(), ref, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return got.Container.State
}

func (h *harness) waitFor(t *testing.T, ref string, want container.ContainerState) *container.State {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		s := h.state(t, ref)
		if s.Status == want {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("state is %s, want %s", s.Status, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (h *harness) logs(t *testing.T, id string, o client.ContainerLogsOptions) string {
	t.Helper()
	o.ShowStdout = true
	body, err := h.docker.ContainerLogs(t.Context(), id, o)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = body.Close() }()
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestLifecycleThroughTheDockerClient(t *testing.T) {
	h := newHarness(t)
	id, err := h.create(t, "alpha", nil)
	if err != nil {
		t.Fatal(err)
	}
	if s := h.state(t, id); s.Status != container.StateCreated || h.kube.count() != 0 {
		t.Fatalf("after create: state %s with %d pods, want created and none", s.Status, h.kube.count())
	}
	if _, err := h.docker.ContainerStart(t.Context(), id, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.docker.ContainerStart(t.Context(), id, client.ContainerStartOptions{}); err != nil || h.kube.count() != 1 {
		t.Fatalf("a second start: %v with %d pods, want no error and one pod", err, h.kube.count())
	}
	got, err := h.docker.ContainerInspect(t.Context(), "alpha", client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ip := got.Container.NetworkSettings.Networks["panel-net"].IPAddress; ip != netip.MustParseAddr("127.0.0.1") {
		t.Errorf("address = %v, want the pod's", ip)
	}
	if health := got.Container.State.Health; health == nil || health.Status != container.Starting {
		t.Errorf("health before the pod is ready = %+v, want starting", health)
	}
	name, _ := h.kube.only()
	h.kube.edit(name, func(p *pod) { p.Status.ContainerStatuses[0].Ready = true })
	h.runtime.sync(t.Context())
	if health := h.state(t, id).Health; health.Status != container.Healthy {
		t.Errorf("health = %s, want healthy", health.Status)
	}
	h.kube.edit(name, func(p *pod) { p.Status.ContainerStatuses[0].Ready = false })
	h.runtime.sync(t.Context())
	if health := h.state(t, id).Health; health.Status != container.Unhealthy {
		t.Errorf("health after losing readiness = %s, want unhealthy", health.Status)
	}
	if out := h.logs(t, id, client.ContainerLogsOptions{}); out != "[Server] one\n[Server] two\n" {
		t.Errorf("live logs = %q", out)
	}
	if _, err := h.docker.ContainerRemove(t.Context(), id, client.ContainerRemoveOptions{}); !errdefs.IsConflict(err) {
		t.Errorf("removing a running container = %v, want a conflict", err)
	}

	grace := 5
	if _, err := h.docker.ContainerStop(t.Context(), id, client.ContainerStopOptions{Timeout: &grace}); err != nil {
		t.Fatal(err)
	}
	if s := h.state(t, id); s.Status != container.StateExited || s.ExitCode != 0 || h.kube.count() != 0 {
		t.Fatalf("after stop: %s code %d with %d pods, want exited, 0 and none", s.Status, s.ExitCode, h.kube.count())
	}
	if out := h.logs(t, id, client.ContainerLogsOptions{Tail: "1"}); out != "[Server] two\n" {
		t.Errorf("logs of a stopped container = %q, want the last line", out)
	}
	if out := h.logs(t, id, client.ContainerLogsOptions{Tail: "1", Timestamps: true}); out != "2026-12-23T10:00:00Z [Server] two\n" {
		t.Errorf("logs with timestamps = %q", out)
	}
	if _, err := h.docker.ContainerRemove(t.Context(), id, client.ContainerRemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.docker.ContainerInspect(t.Context(), id, client.ContainerInspectOptions{}); !errdefs.IsNotFound(err) {
		t.Errorf("inspect after remove = %v, want not found", err)
	}
	if left, _ := filepath.Glob(filepath.Join(h.dataDir, ".kube-runtime", "*")); len(left) != 0 {
		t.Errorf("files left behind: %v", left)
	}
}

func TestPodShape(t *testing.T) {
	h := newHarness(t)
	h.mustRun(t, "alpha")
	_, p := h.kube.only()
	main := p.Spec.Containers[0]
	if main.Image != "docker.io/itzg/minecraft-server:java25" {
		t.Errorf("image = %s", main.Image)
	}
	if want := (volumeMount{Name: "claim-0", MountPath: "/data", SubPath: "servers/alpha"}); main.VolumeMounts[0] != want {
		t.Errorf("data mount = %+v, want %+v", main.VolumeMounts[0], want)
	}
	if p.Spec.SecurityContext.SELinuxOptions.Level != "s0:c1,c2" || p.Spec.NodeSelector["kubernetes.io/hostname"] != "node-1" {
		t.Error("the pod does not inherit the panel's SELinux level and node")
	}
	if *p.Spec.AutomountServiceAccountToken {
		t.Error("the game container can read a service account token")
	}
	if main.Env[1] != (envVar{Name: "MOTD", Value: "$$(HOME)"}) {
		t.Errorf("env = %+v, want $( escaped", main.Env[1])
	}
	if main.Resources.Limits["memory"] != "2147483648" || p.Spec.RestartPolicy != "OnFailure" || main.ReadinessProbe == nil {
		t.Errorf("limits %v, restart policy %s, probe %v", main.Resources.Limits, p.Spec.RestartPolicy, main.ReadinessProbe)
	}
	if v := p.Spec.Volumes[1].EmptyDir; v == nil || v.SizeLimit != "67108864" {
		t.Errorf("tmpfs = %+v, want 64 MiB", v)
	}
}

func TestCreateRefusesWhatRestrictedForbids(t *testing.T) {
	h := newHarness(t)
	for name, change := range map[string]func(*container.Config, *container.HostConfig){
		"privileged":      func(_ *container.Config, c *container.HostConfig) { c.Privileged = true },
		"host-network":    func(_ *container.Config, c *container.HostConfig) { c.NetworkMode = "host" },
		"capability":      func(_ *container.Config, c *container.HostConfig) { c.CapAdd = []string{"NET_ADMIN"} },
		"device":          func(_ *container.Config, c *container.HostConfig) { c.Devices = []container.DeviceMapping{{}} },
		"root":            func(c *container.Config, _ *container.HostConfig) { c.User = "0:0" },
		"named-user":      func(c *container.Config, _ *container.HostConfig) { c.User = "minecraft" },
		"host-path":       func(_ *container.Config, c *container.HostConfig) { c.Mounts[0].Source = "/etc" },
		"path-traversal":  func(_ *container.Config, c *container.HostConfig) { c.Mounts[0].Source += "/../../../etc" },
		"whole-volume":    func(_ *container.Config, c *container.HostConfig) { c.Mounts[0].Source = h.dataDir },
		"sibling-of-data": func(_ *container.Config, c *container.HostConfig) { c.Mounts[0].Source = h.dataDir + "-other/x" },
		"bind-string":     func(_ *container.Config, c *container.HostConfig) { c.Binds = []string{"/var/run/docker.sock:/s"} },
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := h.create(t, name, change); !errdefs.IsInvalidArgument(err) {
				t.Fatalf("create = %v, want invalid argument", err)
			}
		})
	}
	if list, _ := h.docker.ContainerList(t.Context(), client.ContainerListOptions{All: true}); len(list.Items) != 0 {
		t.Errorf("%d refused containers were recorded", len(list.Items))
	}
}

func TestExecReportsOutputAndExitCode(t *testing.T) {
	h := newHarness(t)
	id := h.mustRun(t, "alpha")
	for _, tc := range []struct {
		command []string
		output  string
		code    int
	}{
		{[]string{"rcon-cli", "say hi"}, "ran rcon-cli say hi", 0},
		{[]string{"false"}, "ran false badly", 3},
	} {
		created, err := h.docker.ExecCreate(t.Context(), id, client.ExecCreateOptions{AttachStdin: true, AttachStdout: true, AttachStderr: true, Cmd: tc.command})
		if err != nil {
			t.Fatal(err)
		}
		attached, err := h.docker.ExecAttach(t.Context(), created.ID, client.ExecAttachOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, err := stdcopy.StdCopy(&out, &out, attached.Reader); err != nil {
			t.Fatal(err)
		}
		attached.Close()
		result, err := h.docker.ExecInspect(t.Context(), created.ID, client.ExecInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if out.String() != tc.output || result.ExitCode != tc.code || result.Running {
			t.Errorf("%v: output %q code %d running %t, want %q %d false", tc.command, out.String(), result.ExitCode, result.Running, tc.output, tc.code)
		}
	}
}

func TestExitsThatThePanelDidNotAskFor(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*fakeKube, string)
		code   int
		oom    bool
		log    string
	}{
		"clean exit": {func(k *fakeKube, n string) {
			k.edit(n, func(p *pod) {
				p.Status.Phase, p.Status.ContainerStatuses[0].State = "Succeeded", containerState{Terminated: &terminated{}}
			})
		}, 0, false, "[Server] two"},
		"out of memory": {func(k *fakeKube, n string) {
			k.edit(n, func(p *pod) {
				p.Status.Phase, p.Status.ContainerStatuses[0].State = "Failed", containerState{Terminated: &terminated{ExitCode: 137, Reason: "OOMKilled"}}
			})
		}, 137, true, "[Server] two"},
		"retries used up": {func(k *fakeKube, n string) {
			k.edit(n, func(p *pod) {
				p.Status.ContainerStatuses[0] = containerStatus{RestartCount: 5, State: containerState{Waiting: &waiting{Reason: "CrashLoopBackOff"}},
					LastState: containerState{Terminated: &terminated{ExitCode: 1}}}
			})
		}, 1, false, "[Server] two"},
		"image cannot be pulled": {func(k *fakeKube, n string) {
			k.edit(n, func(p *pod) {
				p.Status.ContainerStatuses[0].State = containerState{Waiting: &waiting{Reason: "ImagePullBackOff", Message: "no such tag"}}
			})
		}, 125, false, "ImagePullBackOff: no such tag"},
		"pod deleted by someone else": {func(k *fakeKube, n string) {
			k.mu.Lock()
			delete(k.pods, n)
			k.mu.Unlock()
		}, 137, false, "deleted outside the panel"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			id := h.mustRun(t, "alpha")
			pod, _ := h.kube.only()
			tc.change(h.kube, pod)
			s := h.waitFor(t, id, container.StateExited)
			if s.ExitCode != tc.code || s.OOMKilled != tc.oom {
				t.Errorf("exit code %d, OOM %t; want %d, %t", s.ExitCode, s.OOMKilled, tc.code, tc.oom)
			}
			if h.kube.count() != 0 {
				t.Error("the finished pod was left behind")
			}
			if out := h.logs(t, id, client.ContainerLogsOptions{}); !strings.Contains(out, tc.log) {
				t.Errorf("saved logs %q do not contain %q", out, tc.log)
			}
			if _, err := h.docker.ContainerStart(t.Context(), id, client.ContainerStartOptions{}); err != nil {
				t.Errorf("start after the exit: %v", err)
			}
		})
	}
}

func TestCrashLoopIsRestarting(t *testing.T) {
	h := newHarness(t)
	id := h.mustRun(t, "alpha")
	name, _ := h.kube.only()
	h.kube.edit(name, func(p *pod) {
		p.Status.ContainerStatuses[0] = containerStatus{RestartCount: 1, State: containerState{Waiting: &waiting{Reason: "CrashLoopBackOff"}},
			LastState: containerState{Terminated: &terminated{ExitCode: 1}}}
	})
	h.waitFor(t, id, container.StateRestarting)
	// Deep sleep turns restarts off before it stops a server.
	policy := container.RestartPolicy{Name: container.RestartPolicyDisabled}
	if _, err := h.docker.ContainerUpdate(t.Context(), id, client.ContainerUpdateOptions{RestartPolicy: &policy}); err != nil {
		t.Fatal(err)
	}
	h.waitFor(t, id, container.StateExited)
}

func TestRunningContainersSurviveAPanelRestart(t *testing.T) {
	h := newHarness(t)
	id := h.mustRun(t, "alpha")
	pod, _ := h.kube.only()
	h.runtime.Close()
	again := startRuntime(t, h.kube, h.dataDir)
	defer again.runtime.Close()
	again.runtime.sync(t.Context())
	if s := again.state(t, id); !s.Running {
		t.Fatalf("state after restart = %s, want running", s.Status)
	}
	if now, _ := again.kube.only(); now != pod {
		t.Errorf("the pod was replaced: %s, then %s", pod, now)
	}
	// newHarness closes the first runtime again; that must be harmless.
}

func TestAStopCutShortByAPanelExitIsNotACrash(t *testing.T) {
	h := newHarness(t)
	id := h.mustRun(t, "alpha")
	e, err := h.runtime.find(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.runtime.update(e, func(rec *record) { rec.Stopping = true }); err != nil {
		t.Fatal(err)
	}
	h.runtime.Close()
	name, _ := h.kube.only()
	h.kube.mu.Lock()
	delete(h.kube.pods, name)
	h.kube.mu.Unlock()
	again := startRuntime(t, h.kube, h.dataDir)
	defer again.runtime.Close()
	if s := again.waitFor(t, id, container.StateExited); s.ExitCode != 0 || s.Error != "" {
		t.Errorf("exit code %d, error %q; want a clean stop", s.ExitCode, s.Error)
	}
}

func TestNamesListAndEvents(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	watch := h.docker.Events(ctx, client.EventsListOptions{Filters: make(client.Filters).Add("type", "container").Add("label", "carbon-panel.server.id=alpha")})
	h.mustRun(t, "beta")
	id := h.mustRun(t, "alpha")

	if _, err := h.create(t, "alpha", nil); !errdefs.IsConflict(err) || !strings.Contains(err.Error(), fmt.Sprintf("already in use by container %q", id)) {
		t.Errorf("duplicate name = %v, want a conflict that names %s", err, id)
	}
	list, err := h.docker.ContainerList(t.Context(), client.ContainerListOptions{Filters: make(client.Filters).Add("label", "carbon-panel.server.id=alpha")})
	if err != nil || len(list.Items) != 1 || list.Items[0].ID != id || list.Items[0].Names[0] != "/alpha" {
		t.Errorf("filtered list = %+v, %v", list.Items, err)
	}
	if _, err := h.docker.ContainerRename(t.Context(), id, client.ContainerRenameOptions{NewName: "alpha-old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.create(t, "alpha", nil); err != nil {
		t.Errorf("the old name is not free after a rename: %v", err)
	}
	if _, err := h.docker.ContainerRemove(t.Context(), id, client.ContainerRemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []events.Action{"create", "start", "rename", "create", "die", "destroy"} {
		select {
		case msg := <-watch.Messages:
			if msg.Action != want {
				t.Fatalf("event %s, want %s", msg.Action, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %s event", want)
		}
	}
}

func TestStatsMatchTheMetricsAPI(t *testing.T) {
	h := newHarness(t)
	id := h.mustRun(t, "alpha")
	got, err := h.docker.ContainerStats(t.Context(), id, client.ContainerStatsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = got.Body.Close() }()
	var s container.StatsResponse
	if err := json.NewDecoder(got.Body).Decode(&s); err != nil {
		t.Fatal(err)
	}
	// The panel's own formula.
	percent := float64(s.CPUStats.CPUUsage.TotalUsage) / float64(s.CPUStats.SystemUsage) * float64(s.CPUStats.OnlineCPUs) * 100
	if percent < 149.9 || percent > 150.1 || s.MemoryStats.Usage != 512<<20 || s.MemoryStats.Limit != 2<<30 {
		t.Errorf("cpu %.1f%%, memory %d of %d; want 150%%, 512 MiB of 2 GiB", percent, s.MemoryStats.Usage, s.MemoryStats.Limit)
	}
}

func TestPublishedPortReachesThePod(t *testing.T) {
	h := newHarness(t)
	game, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = game.Close() }()
	go func() {
		for {
			conn, err := game.Accept()
			if err != nil {
				return
			}
			raw, _ := io.ReadAll(conn)
			_, _ = conn.Write(append([]byte("echo "), raw...))
			_ = conn.Close()
		}
	}()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	public := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	inside, _ := network.PortFrom(uint16(game.Addr().(*net.TCPAddr).Port), network.TCP)
	publish := func(_ *container.Config, c *container.HostConfig) {
		c.PortBindings = network.PortMap{inside: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: fmt.Sprint(public)}}}
	}
	id, err := h.create(t, "alpha", publish)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.docker.ContainerStart(t.Context(), id, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	address := fmt.Sprintf("127.0.0.1:%d", public)
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = conn.Write([]byte("ping"))
	_ = conn.(*net.TCPConn).CloseWrite()
	raw, _ := io.ReadAll(conn)
	_ = conn.Close()
	if string(raw) != "echo ping" {
		t.Errorf("answer through the published port = %q", raw)
	}
	other, err := h.create(t, "beta", publish)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.docker.ContainerStart(t.Context(), other, client.ContainerStartOptions{}); err == nil || !strings.Contains(err.Error(), "port is already allocated") {
		t.Errorf("second container on the same port = %v", err)
	}
	if _, err := h.docker.ContainerKill(t.Context(), id, client.ContainerKillOptions{}); err != nil {
		t.Fatal(err)
	}
	if conn, err := net.Dial("tcp", address); err == nil {
		_ = conn.Close()
		t.Error("the port is still open after the container stopped")
	}
}

func TestDescribeSelf(t *testing.T) {
	panel := func() *pod {
		return &pod{Spec: podSpec{NodeName: "node-1",
			Containers: []podContainer{{VolumeMounts: []volumeMount{{Name: "data", MountPath: "/app/data", SubPath: "panel"}, {Name: "worlds", MountPath: "/app/data/servers"}}}},
			Volumes: []volume{{Name: "data", PersistentVolumeClaim: &pvcSource{ClaimName: "a"}},
				{Name: "worlds", PersistentVolumeClaim: &pvcSource{ClaimName: "b"}}}}}
	}
	self, err := describeSelf(panel(), "/app/data", 1000, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for source, want := range map[string][2]string{
		"/app/data/x":         {"a", "panel/x"},
		"/app/data/servers/x": {"b", "x"},
	} {
		if claim, sub, ok := self.locate(source); !ok || claim != want[0] || sub != want[1] {
			t.Errorf("locate(%s) = %s %s %t, want %v", source, claim, sub, ok, want)
		}
	}
	if _, err := describeSelf(panel(), "/app/data", 0, 0); err == nil {
		t.Error("a root panel was accepted")
	}
	volatile := panel()
	volatile.Spec.Volumes = []volume{{Name: "data", EmptyDir: &emptyDirSource{}}}
	if _, err := describeSelf(volatile, "/app/data", 1000, 1000); err == nil {
		t.Error("a data directory without a claim was accepted")
	}
}
