---
title: "Модуль csi-ceph"
---

Ceph — это масштабируемая распределённая система хранения с высокой доступностью и отказоустойчивостью. Deckhouse Kubernetes Platform (DKP) обеспечивает интеграцию Ceph-кластера при помощи модуля `csi-ceph`. Это даёт возможность динамически управлять хранилищем и использовать StorageClass на основе RADOS Block Device (RBD) или CephFS.

На этой странице представлены инструкции по подключению Ceph в Deckhouse, настройке аутентификации, созданию объектов StorageClass, а также проверке работоспособности хранилища.

{{< alert level="info" >}}
Для работы со снимками томов требуется модуль [storage-foundation](/modules/storage-foundation/). Без него остальная функциональность модуля работает штатно, а VolumeSnapshotClass не создаётся.
{{< /alert >}}

## Миграция с модуля `ceph-csi`

При переключении на модуль `csi-ceph` с модуля `ceph-csi` выполняется автоматическая миграция, но её запуск требует предварительной подготовки:

1. Установите количество реплик в ноль для всех операторов (redis, clickhouse, kafka и др.). Исключение: оператор `prometheus` будет отключён автоматически.

1. Отключите модуль `ceph-csi` и [включите `csi-ceph`](#подключение-к-ceph-кластеру).

1. Дождитесь завершения операции. В логах DKP должно появиться сообщение "Finished migration from Ceph CSI module".

1. Проверьте работоспособность. Для этого создайте тестовые поды и PVC для проверки CSI.

1. Верните операторы в рабочее состояние (установите количество реплик обратно).

{{< alert level="warning" >}}
Если Ceph StorageClass был создан не через ресурс CephCSIDriver, потребуется ручная миграция. Обратитесь в техподдержку.
{{< /alert >}}

## Сетевые требования

Модулю нужен доступ ко **всем** компонентам Ceph-кластера, а не только к мониторам. Мониторы сообщают клиенту адреса остальных компонентов, и клиент подключается к ним напрямую. Если открыты только порты мониторов, ресурсы [CephClusterConnection](/modules/csi-ceph/cr.html#cephclusterconnection) и [CephStorageClass](/modules/csi-ceph/cr.html#cephstorageclass) всё равно переходят в `Ready`, потому что контроллер проверяет только мониторы, но тома не создаются и не монтируются.

| Компонент | TCP-порты | Для чего нужен |
|---|---|---|
| Мониторы (mon) | 3300 (протокол обмена msgr2) и 6789 (msgr1) | Для всех операций. |
| OSD | 6800–7568 | Для создания и монтирования томов обоих типов, а также для чтения и записи данных. |
| Менеджеры (mgr) | 6800–7568 | Для создания и монтирования томов CephFS и для удаления томов RBD. |
| Серверы метаданных (MDS) | 6800–7568 | Для монтирования томов CephFS и работы с файлами на них. Не нужны, если используется только RBD. |

6800–7568 — диапазон по умолчанию, который задают параметры Ceph `ms_bind_port_min` и `ms_bind_port_max`, начиная с Ceph 17; в Ceph 16 это 6800–7300. OSD, менеджеры и серверы метаданных одного узла занимают первые свободные порты диапазона и после перезапуска могут занять другие, поэтому откройте весь диапазон до каждого узла Ceph-кластера.

Откройте порты:

- со **всех** узлов кластера Kubernetes: поды `csi-node-rbd` и `csi-node-cephfs` работают на каждом узле, а данные читает и записывает само ядро узла;
- с узлов, на которых работают поды `csi-controller-rbd` и `csi-controller-cephfs`: они создают и удаляют тома и используют сеть узла;
- для пода `controller` модуля: он проверяет мониторы каждого подключения, читает данные о месте в пулах и о наблюдателях (watchers) RBD-образов и использует сеть подов, а не сеть узла. Если мониторы ему недоступны, подключение получает `Ready=False` с причиной `Unreachable`.

Оба порта мониторов и оба протокола обмена нужны, потому что разные клиенты используют разные протоколы. Если мониторы заданы в виде `<IP>:6789`, а в Ceph включён msgr2:

| Клиент | Мониторы | Остальные компоненты |
|---|---|---|
| CSI-драйвер и контроллер модуля (librados) | сначала 6789, затем 3300 | msgr2 |
| Том RBD на узле (ядро) | 3300 | msgr2 |
| Том CephFS на узле (ядро) | 6789 | msgr1 |

Если параметр `msCrcData` равен `false`, ядро использует msgr1 и для томов RBD. Если у всех мониторов указан порт 3300, том CephFS использует порт 3300 и msgr2.

### Какой порт указывать в списке мониторов

Указывайте в `spec.monitors` порт 6789 и откройте также порт 3300:

- Список, в котором у всех мониторов указан **только** порт 3300, подходит для томов обоих типов. Тома CephFS модуль в этом случае монтирует с параметром `ms_mode=prefer-crc`, и ядро обращается по msgr2 и к мониторам, и к остальным компонентам. Для CephFS есть два условия:
  - На узлах работает Linux 5.11 или новее. Более старые ядра, например 5.10 в Debian 11, не поддерживают msgr2 и не знают этого параметра, поэтому тома CephFS на них не монтируются. Если в кластере есть такие узлы, указывайте порт 6789.
  - Параметр `msCrcData` равен `true`. При `false` ядро может использовать только msgr1, а порт 3300 его не принимает.
- Список, в котором каждый монитор указан дважды, с портом 3300 и с портом 6789, работает для томов обоих типов, но преимуществ не даёт: если ядро сначала выберет адрес с портом 3300, монтирование CephFS займёт на несколько секунд больше. Если хотя бы у одного монитора Ceph-кластера указан другой порт, в том числе в другом `CephClusterConnection` с тем же `clusterID`, тома CephFS монтируются по msgr1.
- После смены порта в списке уже смонтированные тома CephFS сохраняют своё подключение, а новый порт используется при следующих монтированиях.
- С закрытым портом 3300 не работает никакой список, если на мониторах включён msgr2 (в выводе `ceph mon dump` у мониторов указаны порты 3300 и 6789). CSI-драйвер узнаёт адреса msgr2 от мониторов и к порту 6789 не возвращается; через 5 минут операция завершается ошибкой `Connection timed out`.

Как найти закрытый порт, описано в [FAQ](/modules/csi-ceph/faq.html#почему-тома-не-создаются-и-не-монтируются-хотя-мониторы-доступны).

## Подключение к Ceph-кластеру

Для подключения Ceph-кластера следуйте пошаговым инструкциям ниже. Все команды выполняйте на машине с административным доступом к API Kubernetes.

1. Выполните команду для активации модуля `csi-ceph`:

   ```shell
   d8 s module enable csi-ceph
   ```

1. Дождитесь перехода модуля в состояние `Ready`:

   ```shell
   d8 k get module csi-ceph -w
   ```

1. Убедитесь, что все поды в пространстве имён `d8-csi-ceph` находятся в состоянии `Running` или `Completed` и развёрнуты на всех узлах кластера:

   ```shell
   d8 k -n d8-csi-ceph get pod -owide -w
   ```

1. Дождитесь готовности API `v1alpha2`, как описано в разделе [Custom Resources](/modules/csi-ceph/cr.html): объекты, созданные в этой версии раньше, могут потерять поля.

1. Для настройки подключения к Ceph-кластеру примените ресурс [CephClusterConnection](/modules/csi-ceph/cr.html#cephclusterconnection).

   Пример команды:

   ```yaml
   d8 k apply -f - <<EOF
   apiVersion: storage.deckhouse.io/v1alpha2
   kind: CephClusterConnection
   metadata:
     name: ceph-cluster-1
   spec:
     # FSID/UUID Ceph-кластера.
     # Получить FSID/UUID Ceph-кластера можно с помощью команды `ceph fsid`.
     clusterID: 014df517-39d1-4453-b7b3-9930c563627c
     # Список IP-адресов ceph-mon в формате 10.0.0.10:6789.
     monitors:
       - 10.0.0.10:6789
     # Имя пользователя без `client.`.
     # Получить имя пользователя можно с помощью команды `ceph auth list`.
     userID: admin
     # Ключ авторизации, соответствующий userID.
     # Получить ключ авторизации можно с помощью команды `ceph auth get-key client.admin`.
     userKey: <your-ceph-auth-key>
   EOF
   ```

1. Проверьте создание подключения командой (`READY` должно быть `True`; иначе колонка `REASON` и сообщение условия `Ready` подскажут, что не так, см. [FAQ](/modules/csi-ceph/faq.html#что-означают-условия-и-причины-в-статусе)):

   ```shell
   d8 k get cephclusterconnection ceph-cluster-1
   ```

   Чтобы прочитать само условие или дождаться его, выполните следующие команды:

   ```shell
   d8 k get cephclusterconnection ceph-cluster-1 -o jsonpath='{.status.conditions[?(@.type=="Ready")]}'
   d8 k wait --for=condition=Ready cephclusterconnection/ceph-cluster-1 --timeout=5m
   ```

1. Создайте объект StorageClass при помощи ресурса [CephStorageClass](/modules/csi-ceph/cr.html#cephstorageclass). Ручное создание StorageClass без использования [CephStorageClass](/modules/csi-ceph/cr.html#cephstorageclass) может привести к ошибкам.

   Пример создания StorageClass на основе RBD:

   ```yaml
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

   Пример создания StorageClass на основе файловой системы Ceph:

   ```yaml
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

1. Проверьте, что у созданных ресурсов [CephStorageClass](/modules/csi-ceph/cr.html#cephstorageclass) условие `Ready` равно `True` (если нет, см. [FAQ](/modules/csi-ceph/faq.html#что-означают-условия-и-причины-в-статусе)):

   ```shell
   d8 k get cephstorageclass
   ```

   В результате будет выведена информация о созданных ресурсах [CephStorageClass](/modules/csi-ceph/cr.html#cephstorageclass):

   ```console
   NAME          READY   REASON       CONNECTION       POOL            AGE
   ceph-rbd-sc   True    Reconciled   ceph-cluster-1   ceph-rbd-pool   1h
   ceph-fs-sc    True    Reconciled   ceph-cluster-1                   1h
   ```

1. Проверьте созданный StorageClass:

   ```shell
   d8 k get sc
   ```

   В результате будет выведена информация о созданном StorageClass:

   ```console
   NAME          PROVISIONER           RECLAIMPOLICY   VOLUMEBINDINGMODE   ALLOWVOLUMEEXPANSION   AGE
   ceph-rbd-sc   rbd.csi.ceph.com      Delete          Immediate           true                   15s
   ceph-fs-sc    cephfs.csi.ceph.com   Delete          Immediate           true                   15s
   ```

   Модуль всегда создаёт StorageClass с режимом привязки томов `Immediate`: том создаётся сразу после создания PersistentVolumeClaim. Параметра для смены режима нет.

Настройка подключения к Ceph-кластеру завершена. Вы можете использовать созданный StorageClass для создания PersistentVolumeClaim в ваших приложениях.
