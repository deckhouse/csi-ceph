---
title: "Модуль csi-ceph: custom resources"
---

`CephClusterConnection` и `CephStorageClass` доступны в версии `storage.deckhouse.io/v1alpha2`. Используйте её в новых манифестах. Версия `v1alpha1` продолжает работать, существующие манифесты менять не обязательно.

Объекты хранятся в `v1alpha2`, для клиентов `v1alpha1` их преобразует контроллер модуля. Перед обновлением до этой версии установите переходный релиз `v0.8.1` и дождитесь, пока его контроллер будет готов, а преобразование настроено в обоих CustomResourceDefinition:

```shell
until d8 k get crd cephclusterconnections.storage.deckhouse.io cephstorageclasses.storage.deckhouse.io -o json | jq -e 'all(.items[].spec.conversion; .strategy == "Webhook" and ((.webhook.clientConfig.caBundle // "") != ""))' >/dev/null; do sleep 5; done
```

Состояние Deployment `controller` эту проверку не заменяет: во время обновления `rollout status` может сообщать о готовности ещё предыдущей версии. После проверки выше убедитесь, что контроллер тоже готов:

```shell
d8 k -n d8-csi-ceph rollout status deployment/controller
```

При новой установке `v1alpha2` можно использовать сразу, а запросы в `v1alpha1` завершаются ошибкой, пока преобразование не настроено.

После обновления контроллер перезаписывает существующие объекты в `v1alpha2`, а отключение модуля ждёт завершения перезаписи. Запросы в `v1alpha1` обслуживаются, только пока готова хотя бы одна реплика контроллера, иначе они завершаются ошибкой webhook преобразования. Пока преобразование недоступно, в том числе при выключенном модуле, читаются только объекты, уже хранящиеся в `v1alpha2`, и только через эту версию. Её `kubectl` выбирает, если версия не указана.

Чем отличается `v1alpha2`:

| Ресурс | `v1alpha1` | `v1alpha2` |
|---|---|---|
| CephStorageClass | `spec.storageConnectionName` или `spec.clusterConnectionName` | `spec.storageConnectionName` |
| CephStorageClass | `spec.rbd.pool` | `spec.pool`, только для типа `RBD` |
| CephStorageClass | `spec.rbd.dataPool` | `spec.dataPool`, только для типа `RBD` |
| CephStorageClass | `spec.rbd.defaultFSType` | `spec.fsType`, только для типа `RBD`; если не задано — `ext4` |
| CephStorageClass | `spec.clusterAuthenticationName` (не используется) | Нет |
| CephStorageClass, CephClusterConnection | `status.phase`, `status.reason` (устарели) | Нет, используйте условие `Ready` в `status.conditions` |

Остальные поля в обеих версиях одинаковы.

Если в объекте есть значение `v1alpha1`, которое нельзя показать в `v1alpha2`, объект возвращается в `v1alpha2` с аннотациями `csi-ceph.storage.deckhouse.io/legacy-*`. В них сохраняется это значение для клиентов `v1alpha1`. У существующего объекта добавить, изменить или удалить эти аннотации через `v1alpha2` нельзя. Манифест, выгруженный в `v1alpha2`, можно создать заново как есть, вместе с аннотациями: по ним восстанавливаются значения `v1alpha1`. Отклоняются только аннотации со значениями, которые в новом объекте не приняла бы и сама `v1alpha1`.

## Перевод манифестов на v1alpha2

В манифесте `CephClusterConnection` достаточно сменить `apiVersion`. Если манифест `CephStorageClass` применяется командой `d8 k apply --server-side`, переведите его в два шага с тем же менеджером полей (field manager):

1. Оставьте `apiVersion: storage.deckhouse.io/v1alpha1`, замените `clusterConnectionName` на `storageConnectionName` с тем же значением и удалите `clusterAuthenticationName`. Для типа `CephFS` удалите также `rbd`, для типа `RBD` оставьте его без изменений. Примените манифест.
1. Смените `apiVersion` на `storage.deckhouse.io/v1alpha2`, замените `rbd.pool` на `pool`, `rbd.dataPool` на `dataPool` (если задано), а `rbd.defaultFSType` на `fsType`, сохранив значения, и примените его снова.

Если в манифесте уже задан `storageConnectionName` и удалять нечего, пропустите первый шаг.

Манифест после второго шага:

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

Если пропустить первый шаг, когда он нужен, сервер API отклонит манифест с ошибкой `Field 'storageConnectionName' is required` или `Conversion annotations are maintained by the API server`, а объект не изменится.

## Откат на v0.8.1

Релиз `v0.8.1` хранит объекты в `v1alpha1`, но не перезаписывает те, что уже хранятся в `v1alpha2`. Они доступны, пока модуль включён и работает его webhook преобразования.

Не отключайте модуль после такого отката: без webhook релиз `v0.8.1` не прочитает эти объекты, не снимет с них финализаторы и не сможет включиться снова. Сначала снова обновитесь до релиза, который хранит объекты в `v1alpha2`: он повторит перезапись, и отключение модуля дождётся её завершения. Если обновиться нельзя, обратитесь в техническую поддержку до отключения модуля.

<!-- SCHEMA -->
