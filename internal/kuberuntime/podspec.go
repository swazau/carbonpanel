// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package kuberuntime

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/athNdev/carbon-panel/pkg/runtimeprofile"
	"github.com/distribution/reference"
	"github.com/docker/go-units"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

const (
	containerName  = "main"
	labelManagedBy = "app.kubernetes.io/managed-by"
	labelComponent = "app.kubernetes.io/component"
	labelContainer = "carbon-panel/container"
	managedByValue = "carbon-panel"
	annotationName = "carbon-panel/container-name"
)

// selfPod is what the panel's own pod says about where its containers must run.
type selfPod struct {
	nodeName    string
	podIP       string
	uid, gid    int64
	fsGroup     int64
	seLinux     *seLinuxOptions
	pullSecrets []localObjectRef
	mounts      []claimMount
}

// claimMount is a persistent volume claim as the panel sees it.
type claimMount struct {
	path    string
	claim   string
	subPath string
}

// describeSelf reads the settings every container inherits, and refuses a
// panel pod whose containers could not share its data.
func describeSelf(p *pod, dataDir string, uid, gid int) (selfPod, error) {
	self := selfPod{
		nodeName: p.Spec.NodeName, podIP: p.Status.PodIP, pullSecrets: p.Spec.ImagePullSecrets,
		uid: int64(uid), gid: int64(gid), fsGroup: int64(gid),
	}
	if self.uid == 0 || self.gid == 0 {
		return selfPod{}, errors.New("the panel runs as root; set runAsUser and runAsGroup to the ids the game servers use (1000)")
	}
	if sc := p.Spec.SecurityContext; sc != nil {
		self.seLinux = sc.SELinuxOptions
		if sc.FSGroup != nil {
			self.fsGroup = *sc.FSGroup
		}
	}
	claims := map[string]string{}
	for _, v := range p.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			claims[v.Name] = v.PersistentVolumeClaim.ClaimName
		}
	}
	for _, c := range p.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if claim, ok := claims[m.Name]; ok && !m.ReadOnly {
				self.mounts = append(self.mounts, claimMount{path: path.Clean(m.MountPath), claim: claim, subPath: m.SubPath})
			}
		}
	}
	// The deepest mount owns a path.
	slices.SortStableFunc(self.mounts, func(a, b claimMount) int { return len(b.path) - len(a.path) })
	if _, _, ok := self.locate(dataDir); !ok {
		return selfPod{}, fmt.Errorf("the data directory %s is not on a persistentVolumeClaim, so game server pods could not mount it", dataDir)
	}
	return self, nil
}

// locate maps a path in the panel onto a claim and a path inside its volume.
func (s selfPod) locate(source string) (claim, subPath string, ok bool) {
	source = path.Clean(source)
	for _, m := range s.mounts {
		if source == m.path {
			return m.claim, m.subPath, true
		}
		if rel, found := strings.CutPrefix(source, strings.TrimSuffix(m.path, "/")+"/"); found {
			return m.claim, path.Join(m.subPath, rel), true
		}
	}
	return "", "", false
}

// dockerMounts merges the two ways Docker accepts bind mounts.
func dockerMounts(h *container.HostConfig) ([]mount.Mount, error) {
	mounts := slices.Clone(h.Mounts)
	for _, bind := range h.Binds {
		parts := strings.Split(bind, ":")
		if len(parts) < 2 || len(parts) > 3 {
			return nil, fmt.Errorf("invalid bind mount %q", bind)
		}
		mounts = append(mounts, mount.Mount{
			Type: mount.TypeBind, Source: parts[0], Target: parts[1],
			ReadOnly: len(parts) == 3 && slices.Contains(strings.Split(parts[2], ","), "ro"),
		})
	}
	return mounts, nil
}

// buildPod translates a Docker container into a pod that the restricted Pod
// Security Standard accepts. Whatever that standard cannot express is refused
// with a reason. The exception is the capabilities the panel always adds for the
// Minecraft image: the pod starts as the game's own user, so it never needs them.
func buildPod(self selfPod, namespace, podName string, rec *record) (*pod, error) {
	c, h := rec.Config, rec.HostConfig
	switch {
	case h.Privileged:
		return nil, errors.New("privileged containers are not available on Kubernetes")
	case h.NetworkMode.IsHost():
		return nil, errors.New("host networking is not available on Kubernetes")
	case len(h.Devices) > 0:
		return nil, errors.New("host devices are not available on Kubernetes")
	}
	for _, name := range h.CapAdd {
		if !slices.Contains(runtimeprofile.MinecraftBootstrapCapabilities(), strings.TrimPrefix(strings.ToUpper(name), "CAP_")) {
			return nil, fmt.Errorf("capability %s is not available on Kubernetes", name)
		}
	}
	uid, gid, err := containerUser(c.User, self)
	if err != nil {
		return nil, err
	}
	image, err := reference.ParseNormalizedNamed(c.Image)
	if err != nil {
		return nil, fmt.Errorf("invalid image %q: %w", c.Image, err)
	}

	yes, no, readOnly := true, false, h.ReadonlyRootfs
	main := podContainer{
		Name: containerName, Image: reference.TagNameOnly(image).String(),
		Command: escapeAll(c.Entrypoint), Args: escapeAll(c.Cmd), WorkingDir: c.WorkingDir,
		TTY: c.Tty, Stdin: c.OpenStdin,
		SecurityContext: &containerSecurity{
			AllowPrivilegeEscalation: &no,
			ReadOnlyRootFilesystem:   &readOnly,
			Capabilities:             &capabilities{Drop: []string{"ALL"}},
			RunAsUser:                &uid,
			RunAsGroup:               &gid,
		},
		Resources:      containerResources(h),
		ReadinessProbe: readinessProbe(c),
	}
	for _, entry := range c.Env {
		name, value, _ := strings.Cut(entry, "=")
		main.Env = append(main.Env, envVar{Name: name, Value: escape(value)})
	}
	spec := podSpec{
		// The panel's volume is usually attached to one node only.
		NodeSelector:                 map[string]string{"kubernetes.io/hostname": self.nodeName},
		Hostname:                     rec.ID[:12],
		RestartPolicy:                podRestartPolicy(h.RestartPolicy),
		AutomountServiceAccountToken: &no,
		EnableServiceLinks:           &no,
		ImagePullSecrets:             self.pullSecrets,
		SecurityContext: &podSecurityContext{
			RunAsNonRoot: &yes, FSGroup: &self.fsGroup, FSGroupChangePolicy: "OnRootMismatch",
			SELinuxOptions: self.seLinux, SeccompProfile: &seccompProfile{Type: "RuntimeDefault"},
		},
	}
	if spec.Volumes, main.VolumeMounts, err = podVolumes(self, h); err != nil {
		return nil, err
	}
	for _, entry := range h.ExtraHosts {
		host, ip, _ := strings.Cut(entry, ":")
		if ip == "host-gateway" {
			ip = self.podIP
		}
		if _, err := netip.ParseAddr(ip); err != nil {
			return nil, fmt.Errorf("invalid extra host %q", entry)
		}
		spec.HostAliases = append(spec.HostAliases, hostAlias{IP: ip, Hostnames: []string{host}})
	}
	spec.Containers = []podContainer{main}

	component := "server"
	if c.Labels["carbon-panel.module.id"] != "" {
		component = "module"
	}
	return &pod{
		APIVersion: "v1", Kind: "Pod",
		Metadata: objectMeta{
			Name: podName, Namespace: namespace,
			Labels:      map[string]string{labelManagedBy: managedByValue, labelComponent: component, labelContainer: rec.ID[:32]},
			Annotations: map[string]string{annotationName: rec.Name},
		},
		Spec: spec,
	}, nil
}

func podVolumes(self selfPod, h *container.HostConfig) ([]volume, []volumeMount, error) {
	mounts, err := dockerMounts(h)
	if err != nil {
		return nil, nil, err
	}
	var volumes []volume
	var targets []volumeMount
	names := map[string]string{}
	for _, m := range mounts {
		if m.Type != mount.TypeBind && m.Type != "" {
			return nil, nil, fmt.Errorf("%s mounts are not available on Kubernetes; use a directory under the panel's data directory", m.Type)
		}
		claim, subPath, ok := self.locate(m.Source)
		if !ok {
			return nil, nil, fmt.Errorf("%s is not on a volume of the panel pod, so it cannot be mounted at %s", m.Source, m.Target)
		}
		if subPath == "" {
			return nil, nil, fmt.Errorf("refusing to mount the whole volume behind %s into a container", m.Source)
		}
		if names[claim] == "" {
			names[claim] = "claim-" + strconv.Itoa(len(names))
			volumes = append(volumes, volume{Name: names[claim], PersistentVolumeClaim: &pvcSource{ClaimName: claim}})
		}
		targets = append(targets, volumeMount{Name: names[claim], MountPath: m.Target, SubPath: subPath, ReadOnly: m.ReadOnly})
	}
	for i, target := range slices.Sorted(maps.Keys(h.Tmpfs)) {
		name := "tmpfs-" + strconv.Itoa(i)
		dir := &emptyDirSource{Medium: "Memory"}
		if size := tmpfsSize(h.Tmpfs[target]); size > 0 {
			dir.SizeLimit = strconv.FormatInt(size, 10)
		}
		volumes = append(volumes, volume{Name: name, EmptyDir: dir})
		targets = append(targets, volumeMount{Name: name, MountPath: target})
	}
	return volumes, targets, nil
}

func containerUser(user string, self selfPod) (uid, gid int64, err error) {
	uid, gid = self.uid, self.gid
	u, g, _ := strings.Cut(user, ":")
	if u != "" {
		if uid, err = strconv.ParseInt(u, 10, 64); err != nil {
			return 0, 0, fmt.Errorf("user %q must be numeric on Kubernetes", user)
		}
	}
	if g != "" {
		if gid, err = strconv.ParseInt(g, 10, 64); err != nil {
			return 0, 0, fmt.Errorf("group in %q must be numeric on Kubernetes", user)
		}
	}
	if uid <= 0 {
		return 0, 0, errors.New("containers cannot run as root on Kubernetes")
	}
	return uid, gid, nil
}

func containerResources(h *container.HostConfig) resources {
	r := resources{Requests: map[string]string{"cpu": "100m"}, Limits: map[string]string{}}
	if h.Memory > 0 {
		// Request the whole limit: a Java heap grows to its limit and stays there.
		r.Limits["memory"] = strconv.FormatInt(h.Memory, 10)
		r.Requests["memory"] = r.Limits["memory"]
	}
	if h.NanoCPUs > 0 {
		r.Limits["cpu"] = strconv.FormatInt(max(h.NanoCPUs/1e6, 1), 10) + "m"
		if h.NanoCPUs < 100*1e6 {
			r.Requests["cpu"] = r.Limits["cpu"]
		}
	}
	return r
}

// readinessProbe replaces the image's HEALTHCHECK, which Kubernetes ignores.
func readinessProbe(c *container.Config) *probe {
	var command []string
	if hc := c.Healthcheck; hc != nil && len(hc.Test) > 1 {
		switch hc.Test[0] {
		case "CMD":
			command = hc.Test[1:]
		case "CMD-SHELL":
			command = []string{"/bin/sh", "-c", hc.Test[1]}
		}
	} else if hc == nil && runtimeprofile.IsMinecraftImage(c.Image) {
		command = []string{"mc-health"}
	}
	if command == nil {
		return nil
	}
	return &probe{Exec: &execAction{Command: command}, PeriodSeconds: 10, TimeoutSeconds: 5, FailureThreshold: 6}
}

func podRestartPolicy(p container.RestartPolicy) string {
	switch p.Name {
	case container.RestartPolicyAlways, container.RestartPolicyUnlessStopped:
		return "Always"
	case container.RestartPolicyOnFailure:
		return "OnFailure"
	default:
		return "Never"
	}
}

func tmpfsSize(options string) int64 {
	for option := range strings.SplitSeq(options, ",") {
		if raw, ok := strings.CutPrefix(option, "size="); ok {
			if n, err := units.RAMInBytes(raw); err == nil {
				return n
			}
		}
	}
	return 0
}

// escape stops Kubernetes from expanding $(NAME), which Docker passes as is.
func escape(s string) string { return strings.ReplaceAll(s, "$(", "$$(") }

func escapeAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = escape(s)
	}
	return out
}
