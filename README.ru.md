# Migraine Operator

[English](README.md)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="static/images/migraine-operator-dark.svg">
  <img src="static/images/migraine-operator.svg" alt="Migraine Operator" width="480">
</picture>

Migraine Operator запускает миграции PostgreSQL в Kubernetes через [Migraine CLI](https://github.com/thegorangers/migraine). Вы указываете нужную версию миграций в `MigraineRelease`. Оператор создаёт Job, следит за выполнением и записывает результат в `status`. По условию `Ready` можно настроить проверку готовности в Flux или Argo CD.

## Как связать миграции с деплоем

Допустим, приложение выпускается с тегом `release-42`, а последняя миграция относится к `v1.1.0`. В этом случае `tag` идентифицирует релиз приложения, а `migrationTagFrom` указывает, откуда взять `v1.1.0` для команды `migraine apply --tag`. Если при следующем деплое передать более раннюю версию миграций, CLI проверит доступность DOWN-скриптов и выполнит откат.

Для повторного деплоя с теми же тегами задайте `deployIdFrom`. Пусть CI записывает в ConfigMap уникальный идентификатор каждой попытки, например `${CI_PIPELINE_ID}-${CI_JOB_ID}`. Тогда оператор создаст новую Job даже при возврате к уже использованной паре тегов. Если `deployIdFrom` задан, но ключ пуст или недоступен, оператор не запустит Job без идентификатора.

> Перед применением или откатом миграций в рабочей базе убедитесь, что PostgreSQL можно восстановить из резервной копии или на нужный момент времени (PITR).

## Быстрый старт

Понадобятся Kubernetes 1.27+ и `kubectl`. Оператор сам управляет сертификатами вебхуков. Устанавливать `cert-manager` не требуется.

1. Выберите [релиз Operator](https://github.com/thegorangers/migraine-operator/releases), поддерживающий API `v1`. Скачайте `install.yaml` и файлы контрольных сумм. До установки [проверьте подписи, контрольные суммы и образы](docs/release-verification.md). Для сборки из исходников см. [инструкцию для разработчиков](CONTRIBUTING.md).
2. Проверьте текущий контекст `kubectl` и установите проверенный комплект манифестов:

   ```bash
   kubectl config current-context
   kubectl apply -f install.yaml
   kubectl -n migraine-operator-system rollout status deployment/migraine-operator-controller-manager --timeout=180s
   ```

3. В пространстве имён приложения подготовьте Secret `app-db` с ключом `dsn` и ConfigMap `app-release` с ключом `migrationTag`. Строку подключения храните в Secret. В примере ниже замените адрес образа каталога и **оба** демонстрационных digest на реальные проверенные значения.

```yaml
apiVersion: migraine.gorangers.dev/v1
kind: MigraineRelease
metadata:
  name: app-migrations
  namespace: default
spec:
  tag: release-42
  migrationTagFrom:
    configMapKeyRef:
      name: app-release
      key: migrationTag
  source:
    image: registry.example.com/team/catalogue@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
    path: /migrations
  migraineImage: ghcr.io/thegorangers/migraine@sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789
  dsn:
    secretRef:
      name: app-db
      key: dsn
```

Сохраните манифест как `release.yaml`. Сначала проверьте его на сервере. Следующая за проверкой команда `apply` создаст ресурс и может запустить миграцию.

```bash
kubectl apply --dry-run=server -f release.yaml
kubectl apply -f release.yaml
kubectl -n default get migrainerelease app-migrations -o yaml
```

## Откуда брать миграции

`spec.source.image` задаёт образ с файлами миграций. Если указать только репозиторий, оператор добавит тег из `tag` или `tagFrom`. Ссылку `repository@sha256:…` он передаст без изменений. Совмещать тег и digest в одной ссылке нельзя. В обоих режимах обязателен `tag` или `tagFrom`. В образе нужны команда `cp` и доступные для чтения файлы по пути `source.path`.

`spec.migraineImage` задаёт отдельный образ CLI, который выполняет SQL. Для воспроизводимого деплоя закрепите версию или digest вместо плавающего `:alpine`. В CI Operator проверяется с CLI, собранным из исходников `v2.0.0-rc.2`.

Для небольших каталогов вместо образа можно указать `spec.source.configMapRef`. В ключе `migrations.tar.b64` должен лежать tar-архив без gzip, закодированный в base64. Файл `changelog.yml` должен находиться в корне архива. Учитывайте лимит ConfigMap в 1 МиБ после кодирования.

```bash
tar -cf - -C migrations . | base64 | tr -d '\n' > migrations.tar.b64
kubectl -n default create configmap app-migrations --from-file=migrations.tar.b64
```

См. [пример GitOps с ConfigMap](config/samples/migraine_v1_gitops_migrainerelease.yaml).

## Как читать статус

| Поле | Что показывает |
|---|---|
| `status.phase` | `Running` во время выполнения, `Applied` при успехе, `Failed` при ошибке. `Pending` с причиной `MigrationQueued` означает, что поступили новые параметры. |
| `status.attempt` | Параметры активной или последней попытки, включая `sourceIdentity`, имя и UID Job. |
| `status.currentTag`, `status.currentMigrationTag` | Теги последней успешной попытки. При ошибке они сохраняются. |
| `status.migrationsHash` | Хеш последнего успешно применённого каталога из ConfigMap. По нему оператор выбирает архив для отката. |
| `status.conditions` | Для `Ready` проверьте `reason`, `message` и соответствие `observedGeneration` текущему `metadata.generation`. |

Если во время выполнения заменить digest каталога, оператор дождётся завершения текущей Job. После её успеха он поставит новые параметры в очередь и запустит следующую Job. При неизменных параметрах повторная сверка после успеха не создаёт ещё одну Job.

При `MigrationTagEmpty` проверьте имя ConfigMap и ключ в `migrationTagFrom`. Если Pod не удаётся запланировать, фаза может оставаться `Running`: посмотрите события Pod. При прерванной нетранзакционной миграции сначала проверьте журнал через `migraine repair list`. Подробности в [руководстве по устранению неполадок](docs/troubleshooting.md).

## Обновление и эксплуатация

В Operator v2 для новых манифестов используйте `migraine.gorangers.dev/v1`. Эта версия служит для хранения ресурсов и преобразования между версиями. Вебхуки продолжают обслуживать `v1alpha1` и `v1beta1`. После переключения хранилища на `v1` откат контроллера и CRD к `v1.6.0` не поддерживается. Перед обновлением прочитайте [порядок перехода](docs/upgrade.md).

При нескольких репликах только лидер управляет миграциями. Остальные принимают запросы вебхуков и могут заменить лидера при отказе. Настройки RBAC, высокой доступности и мониторинга описаны в [руководстве по эксплуатации](docs/production.md).

- [Гарантии и поведение при сбоях](docs/guarantees.md)
- [Совместимость версий](docs/compatibility.md)
- [Правила использования логотипа](docs/brand.md)
- [Лицензия Apache 2.0](LICENSE)
