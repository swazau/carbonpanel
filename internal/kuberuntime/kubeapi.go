// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package kuberuntime

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// The pod fields this package reads or writes. The full Kubernetes API types
// would bring in several modules for a handful of requests.
type (
	objectMeta struct {
		Name              string            `json:"name,omitempty"`
		Namespace         string            `json:"namespace,omitempty"`
		Labels            map[string]string `json:"labels,omitempty"`
		Annotations       map[string]string `json:"annotations,omitempty"`
		DeletionTimestamp *time.Time        `json:"deletionTimestamp,omitempty"`
	}
	pod struct {
		APIVersion string     `json:"apiVersion,omitempty"`
		Kind       string     `json:"kind,omitempty"`
		Metadata   objectMeta `json:"metadata"`
		Spec       podSpec    `json:"spec"`
		Status     podStatus  `json:"status,omitzero"`
	}
	podList struct {
		Items []pod `json:"items"`
	}
	podSpec struct {
		NodeName                     string              `json:"nodeName,omitempty"`
		NodeSelector                 map[string]string   `json:"nodeSelector,omitempty"`
		Hostname                     string              `json:"hostname,omitempty"`
		RestartPolicy                string              `json:"restartPolicy,omitempty"`
		AutomountServiceAccountToken *bool               `json:"automountServiceAccountToken,omitempty"`
		EnableServiceLinks           *bool               `json:"enableServiceLinks,omitempty"`
		SecurityContext              *podSecurityContext `json:"securityContext,omitempty"`
		HostAliases                  []hostAlias         `json:"hostAliases,omitempty"`
		ImagePullSecrets             []localObjectRef    `json:"imagePullSecrets,omitempty"`
		Containers                   []podContainer      `json:"containers"`
		Volumes                      []volume            `json:"volumes,omitempty"`
	}
	podSecurityContext struct {
		RunAsNonRoot        *bool           `json:"runAsNonRoot,omitempty"`
		FSGroup             *int64          `json:"fsGroup,omitempty"`
		FSGroupChangePolicy string          `json:"fsGroupChangePolicy,omitempty"`
		SELinuxOptions      *seLinuxOptions `json:"seLinuxOptions,omitempty"`
		SeccompProfile      *seccompProfile `json:"seccompProfile,omitempty"`
	}
	seLinuxOptions struct {
		Level string `json:"level,omitempty"`
	}
	seccompProfile struct {
		Type string `json:"type"`
	}
	hostAlias struct {
		IP        string   `json:"ip"`
		Hostnames []string `json:"hostnames"`
	}
	localObjectRef struct {
		Name string `json:"name"`
	}
	podContainer struct {
		Name            string             `json:"name"`
		Image           string             `json:"image"`
		Command         []string           `json:"command,omitempty"`
		Args            []string           `json:"args,omitempty"`
		WorkingDir      string             `json:"workingDir,omitempty"`
		Env             []envVar           `json:"env,omitempty"`
		TTY             bool               `json:"tty,omitempty"`
		Stdin           bool               `json:"stdin,omitempty"`
		Resources       resources          `json:"resources,omitzero"`
		VolumeMounts    []volumeMount      `json:"volumeMounts,omitempty"`
		SecurityContext *containerSecurity `json:"securityContext,omitempty"`
		ReadinessProbe  *probe             `json:"readinessProbe,omitempty"`
	}
	envVar struct {
		Name  string `json:"name"`
		Value string `json:"value,omitempty"`
	}
	resources struct {
		Requests map[string]string `json:"requests,omitempty"`
		Limits   map[string]string `json:"limits,omitempty"`
	}
	volumeMount struct {
		Name      string `json:"name"`
		MountPath string `json:"mountPath"`
		SubPath   string `json:"subPath,omitempty"`
		ReadOnly  bool   `json:"readOnly,omitempty"`
	}
	containerSecurity struct {
		AllowPrivilegeEscalation *bool         `json:"allowPrivilegeEscalation,omitempty"`
		ReadOnlyRootFilesystem   *bool         `json:"readOnlyRootFilesystem,omitempty"`
		Capabilities             *capabilities `json:"capabilities,omitempty"`
		RunAsUser                *int64        `json:"runAsUser,omitempty"`
		RunAsGroup               *int64        `json:"runAsGroup,omitempty"`
	}
	capabilities struct {
		Drop []string `json:"drop,omitempty"`
	}
	probe struct {
		Exec             *execAction `json:"exec,omitempty"`
		PeriodSeconds    int32       `json:"periodSeconds,omitempty"`
		TimeoutSeconds   int32       `json:"timeoutSeconds,omitempty"`
		FailureThreshold int32       `json:"failureThreshold,omitempty"`
	}
	execAction struct {
		Command []string `json:"command"`
	}
	volume struct {
		Name                  string          `json:"name"`
		PersistentVolumeClaim *pvcSource      `json:"persistentVolumeClaim,omitempty"`
		EmptyDir              *emptyDirSource `json:"emptyDir,omitempty"`
	}
	pvcSource struct {
		ClaimName string `json:"claimName"`
	}
	emptyDirSource struct {
		Medium    string `json:"medium,omitempty"`
		SizeLimit string `json:"sizeLimit,omitempty"`
	}
	podStatus struct {
		Phase             string            `json:"phase,omitempty"`
		Reason            string            `json:"reason,omitempty"`
		Message           string            `json:"message,omitempty"`
		PodIP             string            `json:"podIP,omitempty"`
		Conditions        []podCondition    `json:"conditions,omitempty"`
		ContainerStatuses []containerStatus `json:"containerStatuses,omitempty"`
	}
	podCondition struct {
		Type    string `json:"type"`
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	containerStatus struct {
		Ready        bool           `json:"ready"`
		RestartCount int            `json:"restartCount"`
		ImageID      string         `json:"imageID,omitempty"`
		State        containerState `json:"state"`
		LastState    containerState `json:"lastState"`
	}
	containerState struct {
		Waiting    *waiting    `json:"waiting,omitempty"`
		Running    *running    `json:"running,omitempty"`
		Terminated *terminated `json:"terminated,omitempty"`
	}
	waiting struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	running struct {
		StartedAt time.Time `json:"startedAt"`
	}
	terminated struct {
		ExitCode int    `json:"exitCode"`
		Reason   string `json:"reason"`
		Message  string `json:"message"`
	}
	podMetrics struct {
		Containers []struct {
			Usage struct {
				CPU    string `json:"cpu"`
				Memory string `json:"memory"`
			} `json:"usage"`
		} `json:"containers"`
	}
)

// apiError is a Kubernetes Status answer.
type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *apiError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("the Kubernetes API answered %d", e.Code)
	}
	return e.Message
}

func readAPIError(resp *http.Response) *apiError {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e := &apiError{}
	if json.Unmarshal(raw, e) != nil {
		e.Message = strings.TrimSpace(string(raw))
	}
	e.Code = resp.StatusCode
	return e
}

func isNotFound(err error) bool {
	var e *apiError
	return errors.As(err, &e) && e.Code == http.StatusNotFound
}

type kubeClient struct {
	base      string
	namespace string
	tokenFile string
	tls       *tls.Config
	http      *http.Client
}

// inClusterClient uses the pod's own service account.
func inClusterClient() (*kubeClient, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("not running in a Kubernetes pod: KUBERNETES_SERVICE_HOST is not set")
	}
	ns, err := os.ReadFile(serviceAccountDir + "/namespace")
	if err != nil {
		return nil, fmt.Errorf("read the service account namespace (is automountServiceAccountToken off?): %w", err)
	}
	ca, err := os.ReadFile(serviceAccountDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("read the cluster CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("the cluster CA file holds no certificate")
	}
	return newKubeClient("https://"+net.JoinHostPort(host, port), strings.TrimSpace(string(ns)),
		serviceAccountDir+"/token", &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}), nil
}

func newKubeClient(base, namespace, tokenFile string, tlsConfig *tls.Config) *kubeClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = tlsConfig
	transport.ResponseHeaderTimeout = 30 * time.Second
	return &kubeClient{base: base, namespace: namespace, tokenFile: tokenFile, tls: tlsConfig, http: &http.Client{Transport: transport}}
}

// header reads the token on every request, because the kubelet rotates it.
func (k *kubeClient) header() (http.Header, error) {
	h := http.Header{}
	if k.tokenFile == "" {
		return h, nil
	}
	token, err := os.ReadFile(k.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read the service account token: %w", err)
	}
	h.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	return h, nil
}

func (k *kubeClient) request(ctx context.Context, method, path string, query url.Values, body any) (*http.Response, error) {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.base+path+"?"+query.Encode(), payload)
	if err != nil {
		return nil, err
	}
	if req.Header, err = k.header(); err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("kubernetes API: %w", err)
	}
	if resp.StatusCode >= 300 {
		defer func() { _ = resp.Body.Close() }()
		return nil, readAPIError(resp)
	}
	return resp, nil
}

func (k *kubeClient) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	resp, err := k.request(ctx, method, path, query, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (k *kubeClient) podPath(name string) string {
	path := "/api/v1/namespaces/" + url.PathEscape(k.namespace) + "/pods"
	if name != "" {
		path += "/" + url.PathEscape(name)
	}
	return path
}

func (k *kubeClient) getPod(ctx context.Context, name string) (*pod, error) {
	p := &pod{}
	if err := k.do(ctx, http.MethodGet, k.podPath(name), nil, nil, p); err != nil {
		return nil, err
	}
	return p, nil
}

func (k *kubeClient) listPods(ctx context.Context, selector string) ([]pod, error) {
	var list podList
	err := k.do(ctx, http.MethodGet, k.podPath(""), url.Values{"labelSelector": {selector}}, nil, &list)
	return list.Items, err
}

func (k *kubeClient) createPod(ctx context.Context, p *pod) error {
	return k.do(ctx, http.MethodPost, k.podPath(""), nil, p, nil)
}

func (k *kubeClient) deletePod(ctx context.Context, name string, grace int) error {
	return k.do(ctx, http.MethodDelete, k.podPath(name), url.Values{"gracePeriodSeconds": {strconv.Itoa(grace)}}, nil, nil)
}

type logOptions struct {
	follow     bool
	timestamps bool
	tail       int // negative means everything
	since      time.Time
}

func (k *kubeClient) podLogs(ctx context.Context, name string, o logOptions) (io.ReadCloser, error) {
	q := url.Values{}
	if o.follow {
		q.Set("follow", "true")
	}
	if o.timestamps {
		q.Set("timestamps", "true")
	}
	if o.tail >= 0 {
		q.Set("tailLines", strconv.Itoa(o.tail))
	}
	if !o.since.IsZero() {
		q.Set("sinceTime", o.since.UTC().Format(time.RFC3339))
	}
	resp, err := k.request(ctx, http.MethodGet, k.podPath(name)+"/log", q, nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func (k *kubeClient) metrics(ctx context.Context, name string) (*podMetrics, error) {
	m := &podMetrics{}
	path := "/apis/metrics.k8s.io/v1beta1/namespaces/" + url.PathEscape(k.namespace) + "/pods/" + url.PathEscape(name)
	if err := k.do(ctx, http.MethodGet, path, nil, nil, m); err != nil {
		return nil, err
	}
	return m, nil
}

// Stream numbers of the v4.channel.k8s.io exec protocol.
const (
	channelStdout = 1
	channelStderr = 2
	channelError  = 3
)

// exec runs a command in the pod and returns its exit code. A non-nil error
// means the command's result is unknown.
func (k *kubeClient) exec(ctx context.Context, name string, command []string, stdout, stderr io.Writer) (int, error) {
	header, err := k.header()
	if err != nil {
		return 0, err
	}
	dialer := websocket.Dialer{
		TLSClientConfig:  k.tls,
		Subprotocols:     []string{"v4.channel.k8s.io"},
		HandshakeTimeout: 15 * time.Second,
	}
	q := url.Values{"container": {containerName}, "stdout": {"true"}, "stderr": {"true"}, "command": command}
	target := "ws" + strings.TrimPrefix(k.base, "http") + k.podPath(name) + "/exec?" + q.Encode()
	conn, resp, err := dialer.DialContext(ctx, target, header)
	if err != nil {
		if resp != nil {
			defer func() { _ = resp.Body.Close() }()
			return 0, readAPIError(resp)
		}
		return 0, fmt.Errorf("open exec stream: %w", err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	for {
		_, frame, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, fmt.Errorf("exec stream ended without a status: %w", err)
		}
		if len(frame) == 0 {
			continue
		}
		switch frame[0] {
		case channelStdout:
			_, err = stdout.Write(frame[1:])
		case channelStderr:
			_, err = stderr.Write(frame[1:])
		case channelError:
			return execExitCode(frame[1:])
		}
		if err != nil {
			return 0, err
		}
	}
}

// execExitCode reads the Status that ends an exec stream.
func execExitCode(raw []byte) (int, error) {
	var status struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Reason  string `json:"reason"`
		Details struct {
			Causes []struct {
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"causes"`
		} `json:"details"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return 0, fmt.Errorf("unreadable exec status: %w", err)
	}
	if status.Status == "Success" {
		return 0, nil
	}
	if status.Reason == "NonZeroExitCode" {
		for _, cause := range status.Details.Causes {
			if code, err := strconv.Atoi(cause.Message); err == nil && cause.Reason == "ExitCode" {
				return code, nil
			}
		}
	}
	return 0, fmt.Errorf("exec failed: %s", status.Message)
}
