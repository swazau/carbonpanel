# Carbon Panel on Kubernetes

The panel and every game server run as pods that meet the `restricted` Pod
Security Standard: no root, no added capabilities, no Docker socket, no host
network and no host paths.

With `CARBONPANEL_DOCKER_HOST=kubernetes:` the panel answers the Docker API
inside its own pod and turns each call into a pod operation
(`internal/kuberuntime`). A stopped container is a record in the data volume,
under `.kube-runtime`; a pod exists only while its server runs.

## Deploy

```bash
docker build --platform linux/amd64 -f docker/Dockerfile.carbon-panel -t ghcr.io/swazau/carbon-panel:k8s-dev .
docker push ghcr.io/swazau/carbon-panel:k8s-dev
kubectl apply -k deploy/kubernetes
```

Open the panel and create the first account, which becomes the administrator.
Then scan for nodes in the settings and add `unix:///var/run/docker.sock`. The
panel itself serves that address.

Change these for another cluster:

| Setting | File |
|---|---|
| Image and tag | `kustomization.yaml` |
| Panel host name and ingress class | `ingress.yaml` |
| `CARBONPANEL_PROXY_BASE_URL`, the domain for server host names | `deployment.yaml` |
| Minecraft port on the node (32565) | `service.yaml` |
| Client network (10.0.0.0/24) | `network-policy.yaml` |
| Storage class and sizes | `storage.yaml` |

## What the pod must have

- **`seLinuxOptions.level`** on an SELinux node. Without a fixed level each new
  pod relabels the shared volume and locks the others out. The panel refuses to
  start without it, and gives every server the same level.
- **`runAsUser`, `runAsGroup` and `fsGroup`** of the servers' own ids (1000).
- **The data directory on a PersistentVolumeClaim.** Servers mount their
  directory from the same claim, so they run on the panel's node.
- **An emptyDir over `/var/run`** for the runtime's socket.
- **`terminationGracePeriodSeconds`** long enough to stop servers cleanly.

## Differences from Docker

- Players connect through the panel's proxy on one port. Other TCP ports open
  inside the panel pod only, until a Service exposes them. UDP is not forwarded.
- Leave auto-hibernate off. Kubernetes cannot freeze a pod, so the server keeps
  running and the panel logs an error at each attempt. Deep sleep, which stops
  the server, works.
- An image or add-on that needs root, added capabilities or a host path is
  refused when it is created.
- Process limits come from the kubelet, not from the panel.
- CPU and memory figures come from metrics-server and lag by up to a minute.
- The panel's normal shutdown stops its servers, as on Docker. Mark a server as
  detached to keep it running through a panel update.
