---
title: "The csi-ceph module"
---

Ceph is a scalable distributed storage system that ensures high availability and fault tolerance of data. Deckhouse Kubernetes Platform (DKP) provides Ceph cluster integration using the `csi-ceph` module. This enables dynamic storage management and the use of StorageClass based on RADOS Block Device (RBD) or CephFS.

{{< alert level="info" >}}
Volume snapshots require the [storage-foundation](/modules/storage-foundation/) module. Without it, the rest of the module keeps working and no VolumeSnapshotClass is created.
{{< /alert >}}

This page provides instructions on connecting Ceph to Deckhouse, configuring authentication, creating StorageClass objects, and verifying storage functionality.

## Migration from `ceph-csi` module

When switching from the `ceph-csi` module to `csi-ceph`, an automatic migration is performed, but its execution requires preliminary preparation:

1. Set the replica count to zero for all operators (redis, clickhouse, kafka, etc.). Exception: the `prometheus` operator will be disabled automatically.

1. Disable the `ceph-csi` module and [enable](#connecting-to-a-ceph-cluster) `csi-ceph`.

1. Wait for the operation to complete. The Deckhouse logs should show the message "Finished migration from Ceph CSI module".

1. Verify functionality. Create test pods and PVCs to test CSI.

1. Restore the operators to working state.

{{< alert level="warning" >}}
If Ceph StorageClass was created without using the `CephCSIDriver` resource, manual migration will be required. Contact technical support.
{{< /alert >}}

## Network requirements

The module needs access to **all** components of the Ceph cluster, not only to the monitors. The monitors tell a client the addresses of the other components, and the client then connects to them directly. If only the monitor ports are open, the [CephClusterConnection](/modules/csi-ceph/cr.html#cephclusterconnection) and the [CephStorageClass](/modules/csi-ceph/cr.html#cephstorageclass) still become `Ready`, because the controller checks only the monitors, but volumes are neither created nor mounted.

| Component | TCP ports | What needs it |
|---|---|---|
| Monitors (mon) | 3300 (messenger protocol msgr2) and 6789 (msgr1) | Every operation. |
| OSD | 6800–7568 | Creating and mounting volumes of both types, and all reads and writes of data. |
| Managers (mgr) | 6800–7568 | Creating and mounting CephFS volumes and deleting RBD volumes. |
| Metadata servers (MDS) | 6800–7568 | Mounting CephFS volumes and working with their files. Not needed if only RBD is used. |

6800–7568 is the default range of the `ms_bind_port_min` and `ms_bind_port_max` options of Ceph 17 and later; in Ceph 16 it is 6800–7300. The OSDs, managers and metadata servers of one host take the first free ports of the range and can take other ports after a restart, so open the whole range to every host of the Ceph cluster.

Open the ports:

- from **all** nodes of the Kubernetes cluster: the `csi-node-rbd` and `csi-node-cephfs` pods run on every node, and the kernel of the node reads and writes the data itself;
- from the nodes with the `csi-controller-rbd` and `csi-controller-cephfs` pods: they create and delete volumes and use the network of the node;
- for the `controller` pod of the module: it checks the monitors of every connection, reads the pool space and the RBD image watchers and uses the pod network, not the network of the node. If it cannot reach the monitors, the connection is `Ready=False` with the reason `Unreachable`.

Both monitor ports and both messenger protocols are needed because different clients use different ones. With monitors listed as `<IP>:6789` and msgr2 enabled in Ceph:

| Client | Monitors | Other components |
|---|---|---|
| CSI driver and the controller of the module (librados) | 6789 first, then 3300 | msgr2 |
| RBD volume on a node (kernel) | 3300 | msgr2 |
| CephFS volume on a node (kernel) | 6789 | msgr1 |

When `msCrcData` is `false`, the kernel uses msgr1 for RBD volumes as well. When every monitor is listed with port 3300, a CephFS volume uses port 3300 and msgr2.

### Which port to use in the monitors list

Use port 6789 in `spec.monitors`, and open port 3300 too:

- Listing **only** port 3300, for every monitor, works for both volume types. The module then mounts CephFS volumes with the `ms_mode=prefer-crc` option, and the kernel uses msgr2 for the monitors and the other components. Two conditions apply to CephFS:
  - The nodes run Linux 5.11 or later. Older kernels, such as 5.10 in Debian 11, do not have msgr2 and do not know the option, so CephFS volumes are not mounted on them. Use port 6789 if the cluster has such nodes.
  - `msCrcData` is `true`. With `false` the kernel can use only msgr1, which port 3300 does not accept.
- Listing each monitor twice, with port 3300 and with port 6789, works for both volume types, but has no advantage: a CephFS mount takes several seconds longer when the kernel picks an address with port 3300 first. If at least one monitor of the Ceph cluster is listed with another port, including in another `CephClusterConnection` with the same `clusterID`, CephFS volumes are mounted over msgr1.
- After the port in the list is changed, mounted CephFS volumes keep their connection, and the new port is used by the next mounts.
- Leaving port 3300 closed does not work with any list if the monitors have msgr2 enabled, that is, `ceph mon dump` shows both port 3300 and port 6789 for them. The CSI driver learns the msgr2 addresses from the monitors and does not return to port 6789; the operation fails after 5 minutes with `Connection timed out`.

To find a closed port, see the [FAQ](/modules/csi-ceph/faq.html#why-are-volumes-neither-created-nor-mounted-while-the-monitors-are-reachable).

## Connecting to a Ceph cluster

To connect to a Ceph cluster, follow the step-by-step instructions below. Execute all commands on a machine with administrative access to the Kubernetes API.

1. Execute the command to activate the `csi-ceph` module:

   ```shell
   d8 s module enable csi-ceph
   ```

1. Wait for the module to transition to `Ready` state:

   ```shell
   d8 k get module csi-ceph -w
   ```

1. Ensure that all pods in the `d8-csi-ceph` namespace are in `Running` or `Completed` state and deployed on all cluster nodes:

   ```shell
   d8 k -n d8-csi-ceph get pod -owide -w
   ```

1. Wait until the `v1alpha2` API is ready, as described in [Custom Resources](/modules/csi-ceph/cr.html): objects created in this version earlier can lose fields.

1. To configure the connection to the Ceph cluster, apply the [CephClusterConnection](/modules/csi-ceph/cr.html#cephclusterconnection) resource.

   Example command:

   ```shell
   d8 k apply -f - <<EOF
   apiVersion: storage.deckhouse.io/v1alpha2
   kind: CephClusterConnection
   metadata:
     name: ceph-cluster-1
   spec:
     # FSID/UUID of the Ceph cluster.
     # Get the FSID/UUID of the Ceph cluster using the command `ceph fsid`.
     clusterID: 014df517-39d1-4453-b7b3-9930c563627c
     # List of IP addresses of ceph-mon in the format 10.0.0.10:6789.
     monitors:
       - 10.0.0.10:6789
     # Username without `client.`.
     # Get the username using the command `ceph auth list`.
     userID: admin
     # Authorization key corresponding to userID.
     # Get the authorization key using the command `ceph auth get-key client.admin`.
     userKey: <your-ceph-auth-key>
   EOF
   ```

1. Verify the connection creation with the command (`READY` should be `True`; otherwise the `REASON` column and the message of the `Ready` condition say what is wrong, see [the FAQ](/modules/csi-ceph/faq.html#what-do-the-status-conditions-and-reasons-mean)):

   ```shell
   d8 k get cephclusterconnection ceph-cluster-1
   ```

   To read the condition itself or to wait for it, use the following commands:

   ```shell
   d8 k get cephclusterconnection ceph-cluster-1 -o jsonpath='{.status.conditions[?(@.type=="Ready")]}'
   d8 k wait --for=condition=Ready cephclusterconnection/ceph-cluster-1 --timeout=5m
   ```

1. Create a StorageClass object using the [CephStorageClass](/modules/csi-ceph/cr.html#cephstorageclass) resource. Manual creation of StorageClass without using [CephStorageClass](/modules/csi-ceph/cr.html#cephstorageclass) may lead to errors.

   Example of creating StorageClass based on RBD:

   ```shell
   d8 k apply -f - <<EOF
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
   EOF
   ```

   Example of creating StorageClass based on Ceph filesystem:

   ```shell
   d8 k apply -f - <<EOF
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
   EOF
   ```

1. Verify that the `Ready` condition of the created [CephStorageClass](/modules/csi-ceph/cr.html#cephstorageclass) resources is `True` (see [the FAQ](/modules/csi-ceph/faq.html#what-do-the-status-conditions-and-reasons-mean) if it is not):

   ```shell
   d8 k get cephstorageclass
   ```

   This will output information about the created [CephStorageClass](/modules/csi-ceph/cr.html#cephstorageclass) resources:

   ```console
   NAME          READY   REASON       CONNECTION       POOL            AGE
   ceph-rbd-sc   True    Reconciled   ceph-cluster-1   ceph-rbd-pool   1h
   ceph-fs-sc    True    Reconciled   ceph-cluster-1                   1h
   ```

1. Verify the created StorageClass:

   ```shell
   d8 k get sc
   ```

   This will output information about the created StorageClass:

   ```console
   NAME          PROVISIONER           RECLAIMPOLICY   VOLUMEBINDINGMODE   ALLOWVOLUMEEXPANSION   AGE
   ceph-rbd-sc   rbd.csi.ceph.com      Delete          Immediate           true                   15s
   ceph-fs-sc    cephfs.csi.ceph.com   Delete          Immediate           true                   15s
   ```

   The module always creates a StorageClass with the `Immediate` volume binding mode: the volume is provisioned as soon as the PersistentVolumeClaim is created. There is no parameter to change it.

Ceph cluster connection setup is complete. You can use the created StorageClass to create PersistentVolumeClaim in your applications.
