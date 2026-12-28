---
title: "The csi-ceph module: FAQ"
---

## How to get a list of RBD volumes separated by nodes?

For monitoring and diagnostics, it's useful to know which RBD volumes are connected to each cluster node. The following command provides detailed information about volume mapping:

```shell
d8 k -n d8-csi-ceph get po -l app=csi-node-rbd -o custom-columns=NAME:.metadata.name,NODE:.spec.nodeName --no-headers \
  | awk '{print "echo "$2"; kubectl -n d8-csi-ceph exec  "$1" -c node -- rbd showmapped"}' | bash
```

## Which versions of Ceph clusters are supported

The `csi-ceph` module has specific requirements for the Ceph cluster version to ensure compatibility and stable operation. Officially supported versions are >= 16.2.0. In practice, the current version works with clusters running versions >= 14.2.0, but it's recommended to update Ceph to the latest version.

## Which volume access modes are supported

Different types of Ceph storage support different volume access modes, which is important to consider when planning application architecture.

- **RBD**: Supports only ReadWriteOnce (RWO) — access to volume from only one cluster node.
- **CephFS**: Supports ReadWriteOnce (RWO) and ReadWriteMany (RWX) — simultaneous access to volume from multiple cluster nodes.

## Examples of permissions (caps) for Ceph users

To ensure proper operation of the `csi-ceph` module, Ceph users must have appropriate permissions (caps) configured. The required permissions depend on the storage type being used (RBD, CephFS, or both). Below are examples of correct permission configurations for different scenarios.

### RBD

For a single pool named `rbd`, the following permissions are required:

```ini
[client.name]
        key = key
        caps mgr = "profile rbd pool=rbd"
        caps mon = "profile rbd"
        caps osd = "profile rbd pool=rbd"
```

`profile rbd` in the mon caps lets the user add other Ceph clients to the OSD blocklist. A node needs this to map an RBD volume whose previous node went down or was rebooted: the kernel RBD client blocklists the old owner of the volume's exclusive lock before taking the lock. Without it the Pod does not start on the new node, as described in the question about `Permission denied` below. If the mon caps list individual commands instead of the profile, they must include `allow command "osd blocklist"`; the name `osd blacklist` used before Ceph 16 is not enough.

When an RBD `CephStorageClass` uses a separate `dataPool` (`rbd.dataPool` in `v1alpha1`), image metadata stays in `pool` while image data is stored in `dataPool`. Grant the Ceph user permissions on both pools:

```ini
[client.name]
        key = key
        caps mgr = "profile rbd pool=<pool>, profile rbd pool=<dataPool>"
        caps mon = "profile rbd"
        caps osd = "profile rbd pool=<pool>, profile rbd pool=<dataPool>"
```

If `<ec-pool>` is an erasure-coded pool, enable overwrites on it before creating volumes:

```shell
ceph osd pool set <ec-pool> allow_ec_overwrites true
```

### CephFS

Before configuring CephFS permissions, ensure that a subvolumegroup `csi` (or another one specified in `Custom resources`) is created in CephFS.

You can create a new subvolumegroup using the following command on the Ceph management node:

```shell
ceph fs subvolumegroup create <fs_name> <group_name>
```

For example, to create a subvolumegroup `csi` for filesystem `myfs`:

```shell
ceph fs subvolumegroup create myfs csi
```

Required permissions for CephFS named `myfs`:

```ini
[client.name]
        key = key
        caps mds = "allow rwps fsname=myfs"
        caps mgr = "allow rw"
        caps mon = "allow r fsname=myfs"
        caps osd = "allow rw tag cephfs data=myfs, allow rw tag cephfs metadata=myfs"
```

To use a separate CephFS data pool via `spec.cephFS.dataPool`, attach it to the file system on the Ceph side. If `<ec-pool>` is an erasure-coded pool, enable `allow_ec_overwrites` on it first:

```shell
ceph osd pool set <ec-pool> allow_ec_overwrites true
ceph fs add_data_pool <fs> <ec-pool>
```

Attaching the pool with `ceph fs add_data_pool` tags it for `<fs>`, so `allow rw tag cephfs data=<fs>` in `caps osd` automatically covers the attached data pool and no separate OSD cap entry is required.

### CephFS + RBD

For a user that needs access to both CephFS `myfs` and RBD pool `rbd`, combine the permissions as follows:

```ini
[client.name]
        key = key
        caps mds = "allow rwps fsname=myfs"
        caps mgr = "allow rw,profile rbd pool=rbd"
        caps mon = "allow r fsname=myfs,profile rbd"
        caps osd = "allow rw tag cephfs metadata=myfs, allow rw tag cephfs data=myfs,profile rbd pool=rbd"
```

## How much of a volume is reserved for the superuser?

Nothing, by default: an RBD image formatted with ext4 gets `-m0`, so the whole volume is available to the workload.

Where the classic 5% ext4 reserve is wanted — for example to keep a filesystem writable for a privileged process after a workload has filled it — annotate the `CephStorageClass` with the percentage to reserve:

```shell
d8 k annotate cephstorageclass <name> storage.deckhouse.io/ext4-reserved-percent=5
```

The value is a whole number of percent between 0 and 50; an invalid one leaves the CephStorageClass with `Ready=False` and the reason in its status, instead of breaking volume creation later.

The reserve applies only to volumes created after the annotation was set — filesystems that already exist keep the reserve they were created with. It is meaningful for RBD only: CephFS volumes are subdirectories of an existing filesystem and are never formatted, so the annotation is ignored on a CephFS class. Nor does it apply to a volume whose `fsType` (`rbd.defaultFSType` in `v1alpha1`) is XFS, which keeps no blocks for the superuser.

Changing the annotation makes the controller recreate the StorageClass, because `parameters` of an existing StorageClass are immutable in Kubernetes. Existing volumes and PVCs are not affected.

## Why is a volume larger than requested in the PVC?

The CSI driver rounds the requested size up when it creates a volume:

- a size below 1 GiB is rounded up to a whole MiB, and for CephFS to a multiple of 4 MiB;
- a size of 1 GiB or more is rounded up to a whole GiB.

| Request | RBD volume | CephFS volume |
|---|---|---|
| 5 MiB | 5 MiB | 8 MiB |
| 500.5 MiB | 501 MiB | 504 MiB |
| 1 GiB | 1 GiB | 1 GiB |
| 1100 MiB | 2 GiB | 2 GiB |
| 10.1 GiB | 11 GiB | 11 GiB |

The volume is never smaller than the request. `spec.resources.requests.storage` of the PVC keeps the requested value, and `status.capacity.storage` shows the real size:

```shell
d8 k -n <namespace> get pvc <pvc> -o custom-columns=REQUEST:.spec.resources.requests.storage,CAPACITY:.status.capacity.storage
```

The same rounding applies when a volume is expanded. A volume requested with 1100 MiB already has 2 GiB, so raising the request to 1500 MiB changes nothing, and raising it to 2100 MiB makes the volume 3 GiB. The rounding cannot be turned off. To get exactly the size you request, request whole GiB, for example `10Gi`. `G` is a decimal unit: `10G` is about 9.3 GiB, and the volume gets 10 GiB.

## How to mount an RBD volume without checking its filesystem?

Before mounting an already formatted RBD volume for writing, the driver runs `fsck -a`. The check is on by default because it repairs a damaged filesystem before a workload gets to write to it.

For ext4 it usually takes seconds: `e2fsck` replays the journal, also after a node has gone down without unmounting the volume, and leaves a filesystem that is marked clean alone. It goes through the whole filesystem when:

- the filesystem is marked as having errors, which the kernel does when it runs into damaged metadata or an I/O error while reading or writing it;
- the filesystem has reached the mount count or the interval between checks set with `tune2fs -c` or `-i` (both are off in the filesystems the module creates);
- the filesystem has no journal and was not unmounted cleanly.

On a volume of several terabytes with millions of files on HDDs a full pass can take hours, and the Pod does not start until it ends. If `e2fsck` finds damage it must not repair on its own, the volume is not mounted and the Pod events have the error `'fsck' found errors on device ... but could not correct them`.

To mount the volumes of a class without the check, annotate the `CephStorageClass`:

```shell
d8 k annotate cephstorageclass <name> storage.deckhouse.io/skip-fsck=true
```

The value is `true` or `false`; any other leaves the CephStorageClass with `Ready=False` and the reason in its status. The controller recreates the StorageClass, because `parameters` of an existing StorageClass are immutable in Kubernetes. The driver records every skipped check in the log of the `node` container of the `csi-node-rbd` Pod as `skipping fsck of <device>`.

The annotation is meaningful for RBD volumes with `volumeMode: Filesystem` only. CephFS volumes are not checked anyway, so it is ignored on a CephFS class. It changes nothing for XFS: `fsck.xfs` does not check the filesystem, and XFS replays its journal while being mounted.

Checking the filesystems of such volumes becomes the responsibility of the administrator:

- a filesystem marked as having errors is mounted as is, and the damage can grow and reach the data;
- the kernel refuses to expand a mounted ext4 that is marked as having errors, so expanding such a volume fails;
- a volume that `fsck` would not have let through is mounted.

### What about the volumes that already exist?

The annotation applies to volumes created after it was set, including clones and volumes restored from snapshots. The driver reads the parameter from `spec.csi.volumeAttributes` of the PersistentVolume, which is written when the volume is created and is immutable in Kubernetes. For the same reason removing the annotation does not bring the check back for volumes created while it was set.

If a full pass keeps an existing volume from being mounted, check the volume manually once, as described below: this clears the error mark, and the next mounts are fast again without the annotation.

To turn the check off for an existing volume, recreate its PersistentVolume with the attribute. The RBD image and its data stay in place.

1. Stop the workload that uses the volume and wait until the volume is detached: the command must print nothing.

   ```shell
   d8 k get volumeattachment | grep -w <pv>
   ```

2. Keep the RBD image when the claim is deleted, and make sure that the command prints `Retain`:

   ```shell
   d8 k patch pv <pv> --type merge -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'
   d8 k get pv <pv> -o jsonpath='{.spec.persistentVolumeReclaimPolicy}{"\n"}'
   ```

3. Save both objects without the fields the cluster sets, and add the attribute to the PersistentVolume:

   ```shell
   d8 k get pv <pv> -o json | jq '
     del(.status, .metadata.uid, .metadata.resourceVersion, .metadata.creationTimestamp, .metadata.finalizers,
         .spec.claimRef.uid, .spec.claimRef.resourceVersion)
     | .spec.csi.volumeAttributes["storage.deckhouse.io/skip-fsck"] = "true"' > pv.json
   d8 k -n <namespace> get pvc <pvc> -o json | jq '
     del(.status, .metadata.uid, .metadata.resourceVersion, .metadata.creationTimestamp, .metadata.finalizers,
         .metadata.annotations["pv.kubernetes.io/bind-completed"],
         .metadata.annotations["pv.kubernetes.io/bound-by-controller"])' > pvc.json
   ```

4. Recreate them and wait until the PersistentVolumeClaim is `Bound`:

   ```shell
   d8 k -n <namespace> delete pvc <pvc>
   d8 k delete pv <pv>
   d8 k create -f pv.json
   d8 k create -f pvc.json
   d8 k -n <namespace> get pvc <pvc>
   ```

5. Put the previous reclaim policy back and start the workload. Run this command only if the policy was `Delete` before step 2:

   ```shell
   d8 k patch pv <pv> --type merge -p '{"spec":{"persistentVolumeReclaimPolicy":"Delete"}}'
   ```

### How to check a volume manually?

1. Stop the workload that uses the volume and find its image:

   ```shell
   d8 k get pv <pv> -o jsonpath='{.spec.csi.volumeAttributes.pool}/{.spec.csi.volumeAttributes.imageName}{"\n"}'
   ```

2. On a host with a Ceph client and access to the pool, make sure that nobody uses the image: `rbd status` must print `Watchers: none`. Checking a mounted filesystem can destroy it.

   ```shell
   rbd status <pool>/<image>
   ```

3. Map the image, check it and unmap it. `rbd map` prints the device to check. If `msCrcData` of the module is `false`, add `-o ms_mode=legacy` to `rbd map`.

   ```shell
   rbd map <pool>/<image>
   e2fsck -f -C 0 /dev/rbd<N>
   rbd unmap /dev/rbd<N>
   ```

   For XFS run `xfs_repair /dev/rbd<N>` instead of `e2fsck`.

### How to turn the check back on?

Remove the annotation:

```shell
d8 k annotate cephstorageclass <name> storage.deckhouse.io/skip-fsck-
```

Volumes created from then on are checked. For a volume created while the annotation was set, recreate the PersistentVolume as described above, with `del(.spec.csi.volumeAttributes["storage.deckhouse.io/skip-fsck"])` in place of the assignment.

## What do the status conditions and reasons mean?

`CephClusterConnection` and `CephStorageClass` publish the `Ready` condition. Its status and reason are in the `READY` and `REASON` columns, and its message says what is wrong:

```shell
d8 k get d8-storage-connections
d8 k get d8-storage-classes
d8 k get cephclusterconnection <name> -o jsonpath='{.status.conditions[?(@.type=="Ready")]}'
```

`Ready` of a connection folds two stage conditions: `ConfigApplied` (the Secret and the CSI ConfigMap entry are written) and `BackendReady`, the result of the last probe of the monitors, shown in the `BACKEND` column. The probe connects to the monitors in `spec.monitors` as `spec.userID` with `spec.userKey` and runs one read-only request, `ceph fsid`, so it also catches a user whose key is accepted but whose mon caps do not allow reading. The controller probes every connection every 5 minutes and after a change of its spec, at most once a minute. It keeps one connection to the Ceph cluster per `CephClusterConnection`, shared with the reading of the pool space and the check of the RBD image watchers, so the probe usually reuses it and logs in only when there is none. Until a changed spec is probed, `BackendReady` and `Ready` are `Unknown` with the reason `Pending`. A failed probe does not touch existing volumes and does not stop the classes from being reconciled; they wait for the connection with `WaitingForDependency`. The probe reaches only the monitors. The OSDs have a condition of their own, `OSDsReachable`, described below; the managers and metadata servers are not checked.

The controller exports the same as the `csi_ceph_resource_ready` metric. When `Ready` of a resource has not been `True` for 15 minutes, the `D8CsiCephStorageConnectionNotReady` or `D8CsiCephStorageClassNotReady` alert fires and refers to this section.

| Resource | Reason | Meaning | What to do |
|---|---|---|---|
| Connection, class | `Reconciled` | `Ready=True`. The Secret and the CSI ConfigMap entry of the connection are written; the StorageClass and the VolumeSnapshotClass of the class match its spec. | Nothing. |
| Connection, class | `Pending` | The controller has not reached a verdict yet. | A new resource passes it within minutes. If it stays, check that the controller pod in the `d8-csi-ceph` namespace is running. |
| Connection | `PersistentVolumesExist`, `VolumeSnapshotContentsExist` | The connection is being deleted and waits for the PersistentVolumes or VolumeSnapshotContents that still need its Secret; the message names them. | See [Why is a CephClusterConnection not deleted?](#why-is-a-cephclusterconnection-not-deleted) The alerts do not fire for these reasons. |
| Connection | `Unreachable` | The probe could not reach the monitors or timed out. With a wrong `userKey`, librados can return `ETIMEDOUT` (`ret=-110, Connection timed out`) instead of an explicit authentication error. | Check `spec.monitors` and that the `controller` pod of the module reaches the monitors on ports 6789 and 3300; see the [network requirements](/modules/csi-ceph/#network-requirements). If the monitors are reachable, compare `userKey` with `ceph auth get-key client.<userID>`. |
| Connection | `AuthenticationFailed` | The monitors answered and refused the user: a wrong `userKey`, an unknown `userID`, or mon caps that do not allow reading (`rados: ret=-1, Operation not permitted` or `ret=-13, Permission denied` in the message). | Compare the key with `ceph auth get-key client.<userID>` and the caps with the [examples](#examples-of-permissions-caps-for-ceph-users). |
| Connection | `ReconcileFailed` | The controller could not write the Secret or the CSI ConfigMap entry of the connection. | The message and the controller log have the error: `d8 k -n d8-csi-ceph logs deploy/controller -c controller`. |
| Class | `WaitingForDependency` | The connection in `spec.storageConnectionName` (or `spec.clusterConnectionName` in `v1alpha1`) does not exist or is not `Ready`. The message names the connection and its reason. The StorageClass and the VolumeSnapshotClass are still created and updated while the connection exists. | Fix the connection first: its own reason and alert name the cause. The class turns `Ready=True` as soon as the connection does. |
| Class | `ReconcileFailed` | The StorageClass or the VolumeSnapshotClass could not be created or updated: a StorageClass of the same name is not managed by the module, or the API request failed. | Read the message. Remove the StorageClass that is in the way. |

`CephStorageClass` also publishes the `DeprecatedFieldsInUse` condition. It is `True` when the class, as `v1alpha1` shows it, sets a field that has been replaced: `clusterConnectionName` (reason `ClusterConnectionNameDeprecated`, use `storageConnectionName`) or `clusterAuthenticationName` (reason `ClusterAuthenticationNameDeprecated`, the field is ignored). It does not affect `Ready`. To move to the new field, replace `clusterConnectionName` with `storageConnectionName` of the same value in one change: the connection of a class cannot be changed, and the API rejects a spec with both fields. These fields exist only in `v1alpha1`, so make the change through `cephstorageclasses.v1alpha1.storage.deckhouse.io`: applying a `v1alpha2` manifest to such a class does not change the field the connection is stored in.

An `RBD` class and its connection also publish the `OSDsReachable` condition. Once a minute the controller reads one object of every pool the `RBD` classes use, and an OSD has to answer it:

| Status | Reason | Meaning |
|---|---|---|
| `True` | `OSDAnswered` | An OSD of the pool answered. The other OSDs of the pool may still be unreachable. |
| `False` | `Unreachable` | The monitors answered, but the OSD did not within 30 seconds. Volumes are most likely not created: see [Why are volumes neither created nor mounted while the monitors are reachable?](#why-are-volumes-neither-created-nor-mounted-while-the-monitors-are-reachable) |
| `Unknown` | `OSDCheckFailed` | The pool could not be read for another reason, which the message gives: the monitors do not answer, the caps do not allow reading the pool, or there is no such pool. |

On a connection the condition is `False` if it is `False` for at least one pool, and the message names the pools. It does not affect `Ready`: the controller checks from the Pod network and cannot tell whether the nodes reach the OSDs. The same is exported as the `csi_ceph_osds_reachable` metric, and after 10 minutes of `False` the `D8CsiCephOSDsUnreachable` alert fires. A `CephFS` class has no such condition.

## Why is a CephClusterConnection not deleted?

A `CephClusterConnection` holds the Secret with the user its volumes were created with, and Kubernetes reads that Secret to attach, detach, mount, expand and delete these volumes. Deleting the connection earlier would leave them stuck, for example a volume that can no longer be detached from its node. So the connection and its Secret stay until no PersistentVolume needs them. Its `Ready` condition is `False` with the reason `PersistentVolumesExist`, gives the number of such PersistentVolumes and names up to ten of them:

```shell
d8 k get cephclusterconnection <name> -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}'
```

A PersistentVolume holds the connection while it is attached to a node, while it is `Bound` or not yet claimed, and while it is `Released` or `Failed` with the `Delete` reclaim policy, until the volume is deleted. A `Released` or `Failed` PersistentVolume with the `Retain` reclaim policy that is attached nowhere does not hold it: delete such a PersistentVolume by hand once its data is no longer needed, as it can no longer be used without the connection.

Snapshots hold the connection too: the Secret is needed to delete a snapshot, so a `VolumeSnapshotContent` with the `Delete` deletion policy holds the connection until it is deleted. When only snapshots are left, the reason is `VolumeSnapshotContentsExist` and the message names up to ten `VolumeSnapshotContent`s. Delete their `VolumeSnapshot`s for the connection to go.

## What does the ClusterConfigConflict condition of a CephClusterConnection mean?

ceph-csi keeps one entry per Ceph cluster in its configuration, and that entry holds the user of one `CephClusterConnection` for RBD and the subvolume group of one for CephFS. When several connections point at the same cluster, some volumes can need what the entry does not hold: RBD volumes created before csi-ceph started putting the detach secret into the PersistentVolume, if their connection has another user, and CephFS volumes lying in another subvolume group. Such an RBD volume fails to detach from its node; such a CephFS volume can still be mounted but no longer deleted, expanded or snapshotted.

`ClusterConfigConflict=True` on a connection names these volumes and the connection whose settings the entry holds. Find all affected connections with:

```shell
d8 k get cephclusterconnection -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.conditions[?(@.type=="ClusterConfigConflict")].status}{"\t"}{.status.conditions[?(@.type=="ClusterConfigConflict")].message}{"\n"}{end}' | awk -F'\t' '$2 == "True"'
```

The entry keeps the settings of the connection whose volumes depend on it, so the condition stays until the listed volumes are gone. Volumes created from now on do not depend on the entry for RBD. For CephFS, keep one subvolume group per Ceph cluster across its connections.

The secret of an existing PersistentVolume cannot be changed: `spec.csi` of a PersistentVolume is immutable. For the listed RBD volumes to detach, give the Ceph user of the connection the entry holds access to their pools. `ceph auth caps` replaces all the caps of a user, so read the current ones first and repeat them:

```shell
ceph auth get client.<user of the connection the entry holds>
ceph auth caps client.<user> mon '<current mon caps>' osd '<current osd caps>, profile rbd pool=<pool of the listed volumes>'
```

A listed volume whose data is no longer needed can be deleted instead.

## Why does an RBD volume fail to map with `Permission denied` after its Pod moved to another node?

An RBD volume is mapped under an exclusive lock held by one node. When a Pod moves from a node that went down or was rebooted, the lock is still held by the Ceph client of that node, so the kernel RBD client on the new node breaks it: it adds the old client to the OSD blocklist, so that the old client can no longer write, and then takes the lock. If the Ceph user of the `CephClusterConnection` is not allowed to blocklist clients, the volume is not mapped and the Pod stays in `ContainerCreating`. Its events show:

```text
rbd: map failed: (13) Permission denied
```

and the kernel log (`dmesg`) of the new node shows:

```text
breaking header lock owned by client<N>
failed to blocklist client<N>: -13
failed to acquire lock: -13
```

Check the caps of the user:

```shell
ceph auth get client.<user>
```

The mon caps must include `profile rbd` or `allow command "osd blocklist"`. Caps that allow only `osd blacklist`, the name of the command before Ceph 16, do not let the kernel blocklist a client. `ceph auth caps` replaces all the caps of a user, so repeat the current caps of every type the user has (mon, osd, mgr, mds) and add the missing one to mon:

```shell
ceph auth caps client.<user> mon '<current mon caps>, profile rbd' osd '<current osd caps>' mgr '<current mgr caps>'
```

Kubernetes keeps retrying to map the volume, so the Pod starts on its own once the caps are fixed.

If the caps cannot be changed right away, the lock can be removed by hand. Do it only when the old node is powered off or no longer uses the volume: otherwise two nodes write to the same image and corrupt its filesystem. The next move of a Pod from a failed node will fail the same way until the caps are fixed.

```shell
d8 k get pv <PV name> -o jsonpath='{.spec.csi.volumeAttributes.pool}/{.spec.csi.volumeAttributes.imageName}{"\n"}'
rbd lock ls <pool>/<image>
rbd lock rm <pool>/<image> '<ID>' <Locker>
```

Take `<ID>` and `<Locker>` from the `rbd lock ls` output; the ID of an exclusive lock contains a space, so quote it.

## Why does a Pod keep running while its RBD volume is read-only or returns I/O errors?

Every node that maps an RBD image watches it: the kernel RBD client registers a watch on the image header and holds the exclusive lock of the image while it writes. When Ceph adds the kernel client of a node to the OSD blocklist, the OSDs drop its watches and reject its requests. The kernel client does not register the watch again, even after the blocklist entry expires, and keeps the device mapped. Reads and writes of the volume on that node fail or hang, and the filesystem may turn read-only, while the Pod stays `Running` and the CSI driver reports the volume as healthy. Any other client that then takes the exclusive lock of such an image, for example to create a snapshot, finds a lock owner without a watch and blocklists the kernel client of the node again, together with all its other volumes. Ceph blocklists a client when another client breaks its lock, for example after a node failure, or by hand.

The csi-ceph controller checks every five minutes that each attached RBD volume has as many watchers as nodes it is attached to, and raises the `D8CsiCephRBDVolumeWithoutWatch` alert for a volume on a `Ready` node that has fewer. It also records a `RBDImageNotWatched` Warning event on the PersistentVolume:

```shell
d8 k get events -A --field-selector reason=RBDImageNotWatched
```

The check connects to Ceph from the controller with the credentials of the `CephClusterConnection` and opens the images read-only, so it needs no caps beyond those listed above. If it cannot connect or read an image for 30 minutes, the `D8CsiCephRBDWatchCheckFailed` alert fires.

To confirm the cause on the node named by the alert:

1. Look for the errors of the kernel client:

   ```shell
   dmesg -T | grep -E 'rbd|libceph'
   ```

   `failed to reregister watch: -108`, `blocklisted`, and write errors with `-108` or `-16` mean that the client was blocklisted or lost the lock.

2. Optionally, compare the address of the kernel client with the blocklist and the watchers of the image in Ceph:

   ```shell
   cat /sys/bus/rbd/devices/*/client_addr
   ceph osd blocklist ls
   rbd status <pool>/<image>
   ```

   The image is listed with `Watchers: none`, or without the address of the node.

To recover:

1. Drain the node. Only a reboot of the node, or unmapping all its RBD images, replaces the kernel client; restarting a Pod does not help, because the new Pod gets the same mapping:

   ```shell
   d8 k drain <node> --ignore-daemonsets --delete-emptydir-data
   ```

2. Reboot the node and uncordon it after it becomes `Ready`.

3. Check the filesystems of the volumes that were used on the node while they are not mounted anywhere, for example with `e2fsck -f` for ext4 or `xfs_repair` for XFS. The `PersistentVolumeFilesystemIsRO`, `PersistentVolumeFilesystemErrors` and `PersistentVolumeFilesystemShutdown` alerts of the `storage-foundation` module point at such volumes.

To find out who blocklisted the client, search the audit log of the Ceph monitors for `osd blocklist add` with the address of the node.

## How much space is left in the RBD pool of a CephStorageClass?

The module's controller publishes the space of the pool in `status.capacity` of an `RBD` CephStorageClass, and `d8 k get cephstorageclass -o wide` prints `freeOnDisk`:

- `used` is the data stored in the pool before replication, the `STORED` column of `ceph df`. It counts the volumes, their snapshots, the volumes restored from snapshots and the images in the RBD trash.
- `freeOnDisk` is how much more data the pool can take, the `MAX AVAIL` column of `ceph df`: what the fullest OSD of the pool's CRUSH rule leaves before the full ratio, divided by the replication factor of the pool. Pools on the same OSDs share this space, so writing to one of them lowers it for all.
- `size` is `used` plus `freeOnDisk`; `quota` is the byte quota of the pool when one is set (`ceph osd pool set-quota`). `freeOnDisk` does not take the quota into account, so with a quota set `freeByQuota` tells how much more the pool can take: the smaller of the quota minus `used` and `freeOnDisk`.
- `allocated` is the provisioned size of the volumes and snapshots this Kubernetes cluster keeps in the pool: the capacity of every PersistentVolume and the restore size of every VolumeSnapshotContent of the pool. A snapshot and a volume restored from it count at the full size of their source, though Ceph stores the shared data once, so `allocated` can be larger than `used`.
- `heldByDeleted` is the data of deleted volumes the pool still keeps, that is, what the images in the RBD trash still hold with the data of their snapshots: the part of `used` that deleting the remaining snapshots and restored volumes would return. It is left out when an image in the trash has no `fast-diff` feature, since measuring it would read every object. Both `allocated` and `heldByDeleted` are refreshed every 10 minutes.
- `imagesInTrash` is the number of images in the RBD trash of the pool. An image of a deleted volume stays there while a snapshot or a restored volume depends on it, as the next question describes, so a non-zero count explains why deleting a PVC returned no space.

`used`, `freeOnDisk` and `freeByQuota` are rounded down to MiB. The figures are for the whole pool, including the data of other clients of the Ceph cluster and of other classes that use the same pool. The controller reads them with the credentials of the CephClusterConnection once a minute and writes them when a figure moves by more than 1% of `size`, when the trash count or the quota changes, or every 5 minutes; `status.capacity.updatedAt` tells when the figures were read. If the Ceph cluster cannot be reached, the last figures stay in place with their old `updatedAt`, and the `csi_ceph_rbd_capacity_read_success` metric of the CephClusterConnection is 0. The controller keeps one connection to the cluster per CephClusterConnection, shared with the check of the RBD image watchers, and logs in at most once a minute. The caps from the examples above are enough: `profile rbd` in the mon caps allows `ceph df`, and the osd caps of the pool allow listing its trash.

For an `RBD` CephStorageClass with `dataPool` (`rbd.dataPool` in `v1alpha1`) set, the controller does not publish `status.capacity` and the `Free on disk` column remains empty: with split pools, image data is stored in `dataPool`, while image metadata and the RBD trash stay in `pool`.

## What happens to snapshots and restored volumes when one of them is deleted?

Any order of deletion is allowed: a PVC, a VolumeSnapshot and a volume restored from it can each be deleted while the others exist. The space in Ceph, however, is freed only when nothing depends on it any more.

- **RBD.** A volume restored from a snapshot is a copy-on-write clone: it shares data with the snapshot until ceph-csi flattens it, that is, copies the data so that the clone no longer depends on its parent. ceph-csi flattens clones in the background when a chain of snapshots and restores reaches 4 levels (the hard limit is 8) or an image has more than 250 snapshots; a flattened volume takes its full size in the pool. A deleted image is moved to the RBD trash and stays there while snapshots or restored volumes still depend on it; the Ceph manager removes it afterwards, retrying every few minutes. To see what is still held, run `rbd trash ls <pool>` in the Ceph cluster.
- **CephFS.** A read-write volume restored from a snapshot is a full copy, made in the background: the PVC binds when the copy is done, and until then deleting the snapshot waits for the copy. A deleted volume that has snapshots stays in Ceph with its snapshots and goes away with the last of them. A read-only (`ReadOnlyMany`) volume restored from a snapshot uses the snapshot itself and keeps it in Ceph until the volume is deleted.
- The VolumeSnapshotClass of a CephStorageClass takes the `reclaimPolicy` of the class: with `Retain`, deleting a VolumeSnapshot leaves the snapshot in Ceph.

## Why are volumes neither created nor mounted while the monitors are reachable?

Most often because a port of the OSDs, managers or metadata servers, or port 3300 of the monitors, is closed on the way from the Kubernetes nodes. The [network requirements](/modules/csi-ceph/#network-requirements) list all the ports. Ceph clients wait for a closed port without reporting an error, so the events name the symptom and not the cause:

- The port of an OSD is closed for the node of `csi-controller-rbd` or `csi-controller-cephfs`: the PVC stays `Pending`, and the log of the driver has no errors. After 10 minutes the event `ProvisioningFailed` with `rpc error: code = DeadlineExceeded desc = context deadline exceeded` appears and the container of the driver restarts. A retry made while the first request is still waiting is rejected with another error:

  ```text
  rpc error: code = Aborted desc = an operation with the given Volume ID pvc-<UID> already exists
  ```

- The port of an OSD is closed for the node with the Pod: the Pod stays `ContainerCreating`. After 2 minutes the event `FailedMount` with `DeadlineExceeded` appears, and later ones have `an operation with the given Volume ID <ID> already exists`.
- The port of the active manager is closed: RBD volumes are created and mounted, but not deleted, and CephFS volumes are neither created nor mounted.
- The port of a metadata server is closed: CephFS volumes are created, but not mounted. The log of `csi-node-cephfs` has `mount error 110 = Connection timed out` about 3 minutes later.
- Only the msgr1 ports of the OSDs are closed: a Pod with a CephFS volume starts, but its reads and writes hang.
- Every monitor is listed with port 3300 and the node runs a kernel older than 5.11, or `msCrcData` of the module is `false`: CephFS volumes are created, but not mounted. See [which port to use](/modules/csi-ceph/#which-port-to-use-in-the-monitors-list).

The error with `already exists` does not mean that the volume exists. Restarting the driver does not help while the port is closed. After it is opened, volumes are created and mounted without restarting anything, within two minutes.

`Ready` of the `CephClusterConnection` and of the `CephStorageClass` stays `True`, since it depends only on the monitors. If the OSDs of an RBD pool are unreachable for the `controller` pod of the module as well, the [`OSDsReachable` condition](#what-do-the-status-conditions-and-reasons-mean) of both resources is `False` and the `D8CsiCephOSDsUnreachable` alert fires. `True` does not rule out a closed port: the controller checks one OSD per pool, and not from the nodes.

To find the closed port:

1. Run `rbd ls` in the container of the driver. The key of the Ceph user is read from the Secret of the connection and passed through standard input, so it appears neither in the command line nor in a file:

   ```shell
   d8 k -n d8-csi-ceph get secret csi-ceph-secret-for-<connection> -o jsonpath='{.data.userKey}' | base64 -d \
     | d8 k -n d8-csi-ceph exec -i deploy/csi-controller-rbd -c rbdplugin -- \
       timeout 60 rbd ls <pool> -m <monitors> --id <user> --keyfile=- \
       --client_mount_timeout 20 --rados_osd_op_timeout 20
   ```

   `<monitors>` is the list from `spec.monitors` separated by commas. To check a node, run the same command in its `csi-node-rbd` pod with `-c node` instead of `deploy/csi-controller-rbd -c rbdplugin`.

   The command prints the list of images if the monitors and the OSD that keeps the list are reachable. `couldn't connect to the cluster!` with `Connection timed out` means that the monitors are not reachable, for example because port 3300 is closed. `Connection timed out` without it means that the OSD is not reachable. With `--debug_ms 1` added, the output names the address that does not respond:

   ```text
   tick see no progress in more than 10000000 us during connecting to v2:10.0.0.11:6800/3582911802, fault.
   ```

   The managers are checked by the same kind of command for CephFS. `csi` here is the default `subvolumeGroup` of the connection. The command prints the list of subvolumes; if the manager is not reachable, it ends with code 124 after 60 seconds:

   ```shell
   d8 k -n d8-csi-ceph get secret csi-ceph-secret-for-<connection> -o jsonpath='{.data.userKey}' | base64 -d \
     | d8 k -n d8-csi-ceph exec -i deploy/csi-controller-cephfs -c controller -- \
       timeout 60 ceph fs subvolume ls <fsName> csi -m <monitors> --id <user> --keyfile=-
   ```

1. One reachable OSD does not prove that the others are reachable. On the Ceph side, list the addresses of all components:

   ```shell
   ceph mon dump -f json | jq -r '.mons[].public_addrs.addrvec[].addr'
   ceph mgr dump -f json | jq -r '.active_addrs.addrvec[].addr'
   ceph osd dump -f json | jq -r '.osds[].public_addrs.addrvec[].addr'
   ceph fs dump -f json | jq -r '.filesystems[].mdsmap.info[].addrs.addrvec[].addr'
   ```

   On each Kubernetes node, check that they can be reached:

   ```shell
   for a in <addresses>; do
     timeout 3 bash -c "</dev/tcp/${a%:*}/${a##*:}" 2>/dev/null && echo "$a open" || echo "$a closed"
   done
   ```

## How to move from CephClusterAuthentication to CephClusterConnection?

`CephClusterAuthentication` is deprecated and will be removed from the module together with its CustomResourceDefinition, and with it every resource of this kind. The module does not use these resources: each volume gets its Ceph user and key from its `CephClusterConnection`, and `spec.clusterAuthenticationName` of a `CephStorageClass` is ignored. While such resources exist, the `D8CsiCephClusterAuthenticationDeprecated` alert fires for each of them, and the API returns a deprecation warning on every request to them.

1. List the remaining resources:

   ```shell
   d8 k get cephclusterauthentications
   ```

1. Check that every `CephClusterConnection` has `spec.userID` and `spec.userKey` and is `Ready`. If you still need the user of a `CephClusterAuthentication` for a Ceph cluster, create a `CephClusterConnection` with its `userID` and `userKey`, as described in [Connecting to a Ceph cluster](/modules/csi-ceph/#connecting-to-a-ceph-cluster):

   ```shell
   d8 k get cephclusterconnections -o custom-columns=NAME:.metadata.name,CLUSTER:.spec.clusterID,USER:.spec.userID,READY:'.status.conditions[?(@.type=="Ready")].status'
   ```

1. Remove `clusterAuthenticationName` from the manifests of the classes that still set it. The field can be changed on an existing class. It exists only in `v1alpha1`, so the command names that version, and the manifests must be applied in it:

   ```shell
   d8 k get cephstorageclasses.v1alpha1.storage.deckhouse.io -o json | jq -r '.items[] | select(.spec.clusterAuthenticationName) | .metadata.name'
   ```

1. If the `D8CsiCephStorageClassCephClusterAuthenticationNotMigrated` alert fires, find the classes with the label a failed migration left, check that they are `Ready` and that their volumes are created and mounted, then remove the label from each `CephStorageClass`. The controller copies the labels of a class to its StorageClass, so the label goes from both:

   ```shell
   d8 k get cephstorageclasses -l storage.deckhouse.io/migratedFromCephClusterAuthentication=false
   d8 k label cephstorageclass <name> storage.deckhouse.io/migratedFromCephClusterAuthentication-
   ```

1. Delete the resources:

   ```shell
   d8 k delete cephclusterauthentications --all
   ```
