---
title: "The csi-ceph module: Custom Resources"
---

`CephClusterConnection` and `CephStorageClass` are available in `storage.deckhouse.io/v1alpha2`. Use it in new manifests. `v1alpha1` keeps working, and existing manifests do not have to be changed.

The objects are still stored as `v1alpha1`, and the module controller converts them. Until the controller has written its conversion webhook to the CustomResourceDefinitions, the API server accepts `v1alpha2` requests without converting the fields, and an object written in `v1alpha2` silently loses the ones `v1alpha1` does not have. After the module is enabled or updated, wait until the conversion is configured in both CustomResourceDefinitions before using `v1alpha2`:

```shell
until d8 k get crd cephclusterconnections.storage.deckhouse.io cephstorageclasses.storage.deckhouse.io -o json | jq -e 'all(.items[].spec.conversion; .strategy == "Webhook" and ((.webhook.clientConfig.caBundle // "") != ""))' >/dev/null; do sleep 5; done
```

The state of the `controller` Deployment does not replace this check: during an update, `rollout status` can still report the previous release as ready. Once the conversion is configured, fields are not lost, but `v1alpha2` requests are served only while a controller replica is ready; otherwise they fail with a conversion webhook error. After the check above, make sure that the controller is ready too:

```shell
d8 k -n d8-csi-ceph rollout status deployment/controller
```

`kubectl` picks `v1alpha2` when the version is not specified. If the conversion is unavailable, for example because the module is disabled, name the stored version explicitly:

```shell
d8 k get cephclusterconnections.v1alpha1.storage.deckhouse.io
d8 k get cephstorageclasses.v1alpha1.storage.deckhouse.io
```

What differs in `v1alpha2`:

| Resource | `v1alpha1` | `v1alpha2` |
|---|---|---|
| CephStorageClass | `spec.storageConnectionName` or `spec.clusterConnectionName` | `spec.storageConnectionName` |
| CephStorageClass | `spec.rbd.pool` | `spec.pool`, for the `RBD` type only |
| CephStorageClass | `spec.rbd.defaultFSType` | `spec.fsType`, for the `RBD` type only; `ext4` when not set |
| CephStorageClass | `spec.clusterAuthenticationName` (ignored) | None |
| CephStorageClass, CephClusterConnection | `status.phase`, `status.reason` (deprecated) | None, read the `Ready` condition in `status.conditions` |

The other fields are the same in both versions.

When an object has a `v1alpha1` value that `v1alpha2` cannot show, it is returned in `v1alpha2` with annotations `csi-ceph.storage.deckhouse.io/legacy-*`. They keep the value for `v1alpha1` clients. On an existing object, the annotations cannot be added, changed or removed through `v1alpha2`. A manifest exported in `v1alpha2` can be created again as is, with the annotations: they restore the `v1alpha1` values. Only annotations with values that `v1alpha1` itself would reject in a new object are refused.

<!-- SCHEMA -->
