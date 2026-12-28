---
title: "The csi-ceph module: examples"
---

## CephClusterConnection configuration

The [CephClusterConnection](/modules/csi-ceph/cr.html#cephclusterconnection) resource defines the connection parameters to your Ceph cluster. This resource must be created before creating [CephStorageClass](/modules/csi-ceph/cr.html#cephstorageclass) objects.

Example configuration:

```yaml
apiVersion: storage.deckhouse.io/v1alpha2
kind: CephClusterConnection
metadata:
  name: ceph-cluster-1
spec:
  clusterID: 014df517-39d1-4453-b7b3-9930c563627c
  monitors:
  - 172.20.1.28:6789
  - 172.20.1.34:6789
  - 172.20.1.37:6789
  userID: admin
  userKey: <your-ceph-auth-key>
```

To verify the creation of the object, use the following command (`READY` should be `True`):

```shell
d8 k get cephclusterconnection <cephclusterconnection name>
```

## CephStorageClass configuration

The [CephStorageClass](/modules/csi-ceph/cr.html#cephstorageclass) resource defines StorageClass parameters for provisioning persistent volumes. You can create different storage classes for RBD and CephFS storage types.

### RBD

Example of a StorageClass configuration for RBD (RADOS Block Device) volumes:

```yaml
apiVersion: storage.deckhouse.io/v1alpha2
kind: CephStorageClass
metadata:
  name: ceph-rbd-sc
spec:
  storageConnectionName: ceph-cluster-1
  reclaimPolicy: Delete
  type: RBD
  pool: ceph-rbd-pool
  fsType: ext4
```

Example of an RBD StorageClass with a separate data pool (for example, an erasure-coded pool; metadata stays in `pool` and image data is stored in `dataPool`):

```yaml
apiVersion: storage.deckhouse.io/v1alpha2
kind: CephStorageClass
metadata:
  name: ceph-rbd-ec-sc
spec:
  storageConnectionName: ceph-cluster-1
  reclaimPolicy: Delete
  type: RBD
  pool: ceph-rbd-meta
  dataPool: ceph-rbd-ec-data
  fsType: ext4
```

### CephFS

Example of a StorageClass configuration for CephFS (Ceph File System) volumes:

```yaml
apiVersion: storage.deckhouse.io/v1alpha2
kind: CephStorageClass
metadata:
  name: ceph-fs-sc
spec:
  storageConnectionName: ceph-cluster-1
  reclaimPolicy: Delete
  type: CephFS
  cephFS:
    fsName: cephfs
```

Example of a CephFS StorageClass targeting a specific CephFS data pool:

```yaml
apiVersion: storage.deckhouse.io/v1alpha2
kind: CephStorageClass
metadata:
  name: ceph-fs-ec-sc
spec:
  storageConnectionName: ceph-cluster-1
  reclaimPolicy: Delete
  type: CephFS
  cephFS:
    fsName: cephfs
    dataPool: cephfs-ec-data
```

To verify the creation of the object, use the following command (`READY` should be `True`):

```shell
d8 k get cephstorageclass <cephstorageclass name>
```
