# Configuring

To override KMM defaults, create or edit the `kmm-operator-manager-config` ConfigMap in the operator namespace.
Changes to `allowedNamespaces` take effect on the next Module admission request without a pod restart.
For other settings, restart the controller after updating the ConfigMap.

```shell
kubectl delete pod -n "$namespace" -l app.kubernetes.io/component=kmm
```

The value of `$namespace` depends on your [installation method](install.md).

## Example
```yaml
apiVersion: v1
data:
  controller_config.yaml: |
    worker:
      firmwareHostPath: /example/different/firmware/path
kind: ConfigMap
metadata:
  name: kmm-operator-manager-config
  namespace: kmm-operator-system
```

### Note
If you want to configure `KMM Hub`, then create the `ConfigMap` with the name `kmm-operator-hub-manager-config` instead
in the KMM-hub controller's namespace.


## Reference

#### `allowedNamespaces`

Use this optional list to restrict where users can create or update a `Module`. For example, to allow
only the `drivers` and `hardware-team` namespaces, add this setting under `controller_config.yaml`.

```yaml
allowedNamespaces:
  - drivers
  - hardware-team
```

Use exact namespace names. Choose namespaces where you trust users with Module write access to manage
drivers on nodes. The list does not grant any Kubernetes permissions. Restrict who can change or delete
the operator ConfigMap, since anyone with that access can remove the restriction.

The Module webhook reads the ConfigMap in the operator namespace on each create or update. If the ConfigMap
or field is absent, or the list is empty, all namespaces are allowed. If the webhook cannot read or parse
the configuration, it rejects writes until the problem is fixed.

When a namespace is outside a nonempty list, the webhook blocks all Module creates and updates there,
including updates that remove finalizers. Finish deleting any Modules you want to remove before excluding
their namespace. If a Module is stuck in `Terminating`, add its namespace back until deletion finishes.

On managed clusters, include the namespace where the hub creates Modules on the spoke.

#### `healthProbeBindAddress`

Defines the address on which the operator should listen for kubelet health probes.  
Default value: `:8081`.

#### `job.gcDelay`

Defines the duration for which successful build pods should be preserved before they are deleted.  
Refer to the Go [`ParseDuration`](https://pkg.go.dev/time#ParseDuration) function documentation to understand valid
values for this setting.  
Default value: `0s`.

#### `leaderElection.enabled`

Determines whether [leader election](https://kubernetes.io/docs/concepts/architecture/leases/) is used to ensure that
only one replica of the KMM operator is running at any time.  
Default value: `true`.

#### `leaderElection.resourceID`

Determines the name of the resource that leader election will use for holding the leader lock.  
Default value: `kmm.sigs.x-k8s.io` for KMM and `kmm-hub.sigs.x-k8s.io` for KMM-hub.

#### `metrics.bindAddress`

Determines the bind address for the metrics server.
Set this to "0" to disable the metrics server.  
Default value: `0.0.0.0:8443`.

#### `metrics.enableAuthnAuthz`

Determines if metrics should be authenticated (via `TokenReviews`) and authorized (via `SubjectAccessReviews`) with the
kube-apiserver.  
For the authentication and authorization the controller needs a ClusterRole with the following rules:

  - `apiGroups: authentication.k8s.io, resources: tokenreviews, verbs: create`
  - `apiGroups: authorization.k8s.io, resources: subjectaccessreviews, verbs: create`

To scrape metrics e.g. via Prometheus the client needs a `ClusterRole` with the following rule:

  - `nonResourceURLs: "/metrics", verbs: get`

Default value: `true`.

#### `metrics.secureServing`

Determines whether the metrics should be served over HTTPS instead of HTTP.  
Default value: `true`.

#### `webhookPort`

Defines the port on which the operator should be listening for webhook requests.  
Default value: `9443`.

#### `worker.runAsUser`

Determines the value of the `runAsUser` field of the worker container's
[SecurityContext](https://kubernetes.io/docs/tasks/configure-pod-container/security-context/).  
Default value: `0`.

#### `worker.seLinuxType`

Determines the value of the `seLinuxOptions.type` field of the worker container's
[SecurityContext](https://kubernetes.io/docs/tasks/configure-pod-container/security-context/).  
Default value: `spc_t`.

#### `worker.firmwareHostPath`

If set, the value of this field will be written by the worker into the `/sys/module/firmware_class/parameters/path` file
on the node.
This sets the [kernel's firmware search path](firmwares.md#setting-the-kernels-firmware-search-path).  
Default value: `/lib/firmware`.
