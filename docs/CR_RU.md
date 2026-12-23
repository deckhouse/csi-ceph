---
title: "Модуль csi-ceph: custom resources"
---

`CephClusterConnection` и `CephStorageClass` доступны в версии `storage.deckhouse.io/v1alpha2`. Используйте её в новых манифестах. Версия `v1alpha1` продолжает работать, существующие манифесты менять не обязательно.

Объекты по-прежнему хранятся в `v1alpha1`, преобразование между версиями выполняет контроллер модуля. После обновления с версии без преобразования, пока контроллер не записал свой webhook преобразования в CustomResourceDefinition, сервер API принимает запросы в `v1alpha2`, не преобразуя поля, и объект, записанный в `v1alpha2`, без предупреждения теряет те из них, которых нет в `v1alpha1`. При новой установке такой запрос завершается ошибкой webhook преобразования, и ничего не сохраняется. После включения или обновления модуля дождитесь, пока преобразование будет настроено в обоих CustomResourceDefinition, и только затем используйте `v1alpha2`:

```shell
until d8 k get crd cephclusterconnections.storage.deckhouse.io cephstorageclasses.storage.deckhouse.io -o json | jq -e 'all(.items[].spec.conversion; .strategy == "Webhook" and ((.webhook.clientConfig.caBundle // "") != ""))' >/dev/null; do sleep 5; done
```

Состояние Deployment `controller` эту проверку не заменяет: во время обновления `rollout status` может сообщать о готовности ещё предыдущей версии. Когда преобразование настроено, поля не теряются, но запросы в `v1alpha2` обслуживаются, только пока готова хотя бы одна реплика контроллера, иначе они завершаются ошибкой webhook преобразования. После проверки выше убедитесь, что контроллер тоже готов:

```shell
d8 k -n d8-csi-ceph rollout status deployment/controller
```

Если версия не указана, `kubectl` выбирает `v1alpha2`. Если преобразование недоступно, например модуль выключен, явно указывайте версию, в которой хранятся объекты:

```shell
d8 k get cephclusterconnections.v1alpha1.storage.deckhouse.io
d8 k get cephstorageclasses.v1alpha1.storage.deckhouse.io
```

Чем отличается `v1alpha2`:

| Ресурс | `v1alpha1` | `v1alpha2` |
|---|---|---|
| CephStorageClass | `spec.storageConnectionName` или `spec.clusterConnectionName` | `spec.storageConnectionName` |
| CephStorageClass | `spec.rbd.pool` | `spec.pool`, только для типа `RBD` |
| CephStorageClass | `spec.rbd.defaultFSType` | `spec.fsType`, только для типа `RBD`; если не задано — `ext4` |
| CephStorageClass | `spec.clusterAuthenticationName` (не используется) | Нет |
| CephStorageClass, CephClusterConnection | `status.phase`, `status.reason` (устарели) | Нет, используйте условие `Ready` в `status.conditions` |

Остальные поля в обеих версиях одинаковы.

Если в объекте есть значение `v1alpha1`, которое нельзя показать в `v1alpha2`, объект возвращается в `v1alpha2` с аннотациями `csi-ceph.storage.deckhouse.io/legacy-*`. В них сохраняется это значение для клиентов `v1alpha1`. У существующего объекта добавить, изменить или удалить эти аннотации через `v1alpha2` нельзя. Манифест, выгруженный в `v1alpha2`, можно создать заново как есть, вместе с аннотациями: по ним восстанавливаются значения `v1alpha1`. Отклоняются только аннотации со значениями, которые в новом объекте не приняла бы и сама `v1alpha1`.

## Перевод манифестов на v1alpha2

В манифесте `CephClusterConnection` достаточно сменить `apiVersion`. Если манифест `CephStorageClass` применяется командой `d8 k apply --server-side`, переведите его в два шага с тем же менеджером полей (field manager):

1. Оставьте `apiVersion: storage.deckhouse.io/v1alpha1`, замените `clusterConnectionName` на `storageConnectionName` с тем же значением и удалите `clusterAuthenticationName`. Для типа `CephFS` удалите также `rbd`, для типа `RBD` оставьте его без изменений. Примените манифест.
1. Смените `apiVersion` на `storage.deckhouse.io/v1alpha2`, замените `rbd.pool` на `pool`, а `rbd.defaultFSType` на `fsType`, сохранив значения, и примените его снова.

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

<!-- SCHEMA -->
