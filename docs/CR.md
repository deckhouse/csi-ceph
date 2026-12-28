---
title: "The csi-ceph module: Custom Resources"
---

`CephClusterConnection` and `CephStorageClass` are available in `storage.deckhouse.io/v1alpha2`. Use it in new manifests. `v1alpha1` keeps working, and existing manifests do not have to be changed.

The objects are stored as `v1alpha2`, and the module controller converts them for `v1alpha1` clients. Before updating to this version, install the transition release `v0.8.1` and wait until its controller is ready and the conversion is configured in both CustomResourceDefinitions:

```shell
until d8 k get crd cephclusterconnections.storage.deckhouse.io cephstorageclasses.storage.deckhouse.io -o json | jq -e 'all(.items[].spec.conversion; .strategy == "Webhook" and ((.webhook.clientConfig.caBundle // "") != ""))' >/dev/null; do sleep 5; done
```

The state of the `controller` Deployment does not replace this check: during an update, `rollout status` can still report the previous release as ready. After the check above, make sure that the controller is ready too:

```shell
d8 k -n d8-csi-ceph rollout status deployment/controller
```

On a new installation, `v1alpha2` can be used at once, and requests in `v1alpha1` fail until the conversion is configured.

After the update the controller rewrites the existing objects in `v1alpha2`, and disabling the module waits for the rewrite to finish. `v1alpha1` requests are served only while a controller replica is ready; otherwise they fail with a conversion webhook error. While the conversion is unavailable, including while the module is disabled, only objects already stored in `v1alpha2` can be read, and only through that version. `kubectl` picks it when the version is not specified.

What differs in `v1alpha2`:

| Resource | `v1alpha1` | `v1alpha2` |
|---|---|---|
| CephStorageClass | `spec.storageConnectionName` or `spec.clusterConnectionName` | `spec.storageConnectionName` |
| CephStorageClass | `spec.rbd.pool` | `spec.pool`, for the `RBD` type only |
| CephStorageClass | `spec.rbd.dataPool` | `spec.dataPool`, for the `RBD` type only |
| CephStorageClass | `spec.rbd.defaultFSType` | `spec.fsType`, for the `RBD` type only; `ext4` when not set |
| CephStorageClass | `spec.clusterAuthenticationName` (ignored) | None |
| CephStorageClass, CephClusterConnection | `status.phase`, `status.reason` (deprecated) | None, read the `Ready` condition in `status.conditions` |

The other fields are the same in both versions.

When an object has a `v1alpha1` value that `v1alpha2` cannot show, it is returned in `v1alpha2` with annotations `csi-ceph.storage.deckhouse.io/legacy-*`. They keep the value for `v1alpha1` clients. On an existing object, the annotations cannot be added, changed or removed through `v1alpha2`. A manifest exported in `v1alpha2` can be created again as is, with the annotations: they restore the `v1alpha1` values. Only annotations with values that `v1alpha1` itself would reject in a new object are refused.

## Switching manifests to v1alpha2

A `CephClusterConnection` manifest needs only the new `apiVersion`. If a `CephStorageClass` manifest is applied with `d8 k apply --server-side`, switch it in two steps with the same field manager:

1. Keep `apiVersion: storage.deckhouse.io/v1alpha1`, replace `clusterConnectionName` with `storageConnectionName` of the same value and remove `clusterAuthenticationName`. For the `CephFS` type, also remove `rbd`; for the `RBD` type, leave it as is. Apply the manifest.
1. Change `apiVersion` to `storage.deckhouse.io/v1alpha2`, replace `rbd.pool` with `pool`, `rbd.dataPool` with `dataPool` (if set), and `rbd.defaultFSType` with `fsType`, keep their values, and apply it again.

If the manifest already sets `storageConnectionName` and there is nothing to remove, skip the first step.

The manifest after the second step:

```yaml
apiVersion: storage.deckhouse.io/v1alpha2
kind: CephStorageClass
metadata:
  name: ceph-rbd
spec:
  storageConnectionName: ceph
  reclaimPolicy: Delete
  type: RBD
  pool: kubernetes
  fsType: ext4
```

```shell
d8 k apply --server-side -f class.yaml
```

If the first step is needed but skipped, the API server rejects the manifest with `Field 'storageConnectionName' is required` or `Conversion annotations are maintained by the API server`, and the object stays unchanged.

## Rolling back to v0.8.1

The `v0.8.1` release stores objects as `v1alpha1` but does not rewrite those already stored as `v1alpha2`. They stay available while the module is enabled and its conversion webhook works.

Do not disable the module after such a rollback: without the webhook, `v0.8.1` cannot read these objects, does not remove their finalizers and cannot be enabled again. First upgrade again to a release that stores objects as `v1alpha2`: it repeats the rewrite, and disabling the module waits for it. If you cannot upgrade, contact technical support before disabling the module.

<!-- SCHEMA -->
