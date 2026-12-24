# Operations：Compose、Helm

<sub>← [README](../README.md)</sub>

## Local infra（Compose）

```bash
task compose-up      # podman compose（沒有 podman 就 docker compose）起 Postgres（:5432，user/pass/db 都是 app）＋ otel-lgtm（Grafana :13000、OTLP :4317）
task migrate -- up   # 自動 seed 的 configs/local.secrets.yaml 已把 postgres.url 指向它，不用 export
task run             # app 在本機跑，不進容器
task worker          # 事件 consumer process（另開一個 terminal）
task compose-down    # 連 volume 一起清
task grafana-reload  # 改了 deployments/docker/grafana/{dashboards/*.json,provisioning/alerting.yaml} 之後
```

**Grafana dashboard 由 repo provision**：`deployments/docker/grafana/provisioning/dashboards.yaml` 掛進 otel-lgtm 的
provisioning 目錄，`deployments/docker/grafana/dashboards/*.json` 掛到 `/otel-lgtm/dashboards`，開起來就在 folder
`x-monorepo` 裡（`allowUiUpdates: false`，檔案是 source of truth：UI 改完 Export → 覆蓋 JSON → commit）。
`rpc.json`（「x-monorepo / service」）以 `job` = `service.name` 當變數，換 BC / app 不用改 panel：

| row | 來源 | 看什麼 |
|---|---|---|
| Overview | otelconnect + runtime | req/s、error ratio、p95、instance 數 |
| RPC | `rpc_server_call_duration_seconds` | 各 method 的流量、非 `OK` 的 status code、p50/p95/p99 |
| Use cases | `usecase_duration_seconds` | 各 usecase 流量、非 `ok` 的 `kind`、p95 |
| Worker — eventbus | `eventbus_consumer_lag`、`eventbus_consumer_oldest_age_seconds`、`eventbus_consumer_duration_seconds`、`eventbus_poison_messages` | worker 設定的 consumer group（含 forwarder）的 backlog 與最老訊息年齡、handler attempt/s（含 retry）、poison 表大小；`$service` 選 `worker` |
| Worker — eventbus（第二排） | `eventbus_outbox_rows`、`eventbus_outbox_held`、`eventbus_inbox_rows`、`eventbus_outbox_oldest_age_seconds`、`eventbus_outbox_oldest_held_age_seconds`、`eventbus_inbox_oldest_age_seconds` | prune 管的表：大小、被 group 扣住的列、最老一列的年齡（超過 retention、held 年齡一直長的原因都不只一種，見下方 alert 表） |
| （沒有 panel） | `eventbus_collect_failed` | 這一輪失敗的 eventbus 量測數，沒失敗與 idle worker 都是 0；給下方「Eventbus metrics absent or failing」用 |
| HTTP routes | `http_server_request_duration_seconds`（otelgin） | `/api/*` 的 route / status、p95 |
| Auth | `auth_decisions_total{result, method}`、`rpc_server_call_duration_seconds_count{rpc_response_status_code="permission_denied"}` | 每秒多少 ok / public / anonymous / missing / invalid，各用什麼 credential；被拒的三種（沒帶、帶錯、權限不夠）疊在一起看。counter，`sum` |
| Go runtime | `go_goroutine_count`、`go_memory_used_bytes`… | OTel runtime instrumentation 的名字，OTLP 與 `/api/metrics` 相同。`/api/metrics` 用自建 registry，沒有 client_golang 的 `go_memstats_*`、`process_*` |
| Logs | Loki `{service_name="$service"} \| severity_text=~"WARN\|ERROR"` | severity 是 structured metadata，要用 `\|` 不是 `\|=` |

Alert rules 也從 repo provision（`deployments/docker/grafana/provisioning/alerting.yaml` → folder `x-monorepo`，每分鐘評估；group
`worker-eventbus` 讀 gauge 值的規則用 `max`（gauge 是 per replica，不能 sum）；group `rpc-auth` 讀 counter，跨 replica `sum`）：

| rule | 條件 | 意思 / 怎麼處理 |
|---|---|---|
| Eventbus consumer lag | `eventbus_consumer_lag` > 100 持續 5m | backlog 超過 100。可能原因包括 handler 追不上、消費停了、一批積壓還在消化；要分辨，看幾分鐘內 group 的 cursor 與 `message` log 有沒有前進（forwarder 沒有這行 log），以及 lag 往哪個方向走。處置見「Worker 輪詢間隔」的「要不要調」（加 replica 是否有效取決於 broker，那裡有說明） |
| Eventbus consumer stalled | `eventbus_consumer_oldest_age_seconds` > 600 持續 5m | 該 group 最老的待處理訊息等超過 10 分鐘。可能原因包括消費停了（worker 沒在跑、連不到 DB / Redis）、handler 慢或在重試、舊積壓還在消化；要分辨，看 worker 是否在跑、`message` log、cursor 有沒有前進 |
| Eventbus poison messages | `eventbus_poison_messages` > 0 持續 1m | 有訊息停在 poison 表，`task poison -- list` 看、`requeue` / `drop` 解，alert 隨 gauge 歸零 |
| Eventbus retention overdue | `eventbus_outbox_oldest_age_seconds` / `eventbus_inbox_oldest_age_seconds` > 45d 持續 1h | 最老一列超過 45 天。可能原因包括 prune job 沒排或失敗、有 group 的 cursor 還沒越過、表上沒有任何 cursor（沒帶 `--unconsumed` 會跳過）、inbox id 因 poison 列保留、job 用了更長的 `--older-than`；要分辨，看 job 最後一次執行與它帶的 `--older-than`、`task prune -- --older-than 720h --dry-run` 的每表結果（`AdminService.Prune` dry run 的 `blockers` 列出全部落後的 group）；inbox 表再看 `task poison -- list -n 0`（停在 poison 的 id，inbox 列會保留，dry run 不算它）。閾值設成 prune retention 的 1.5× |
| Eventbus rows held by a stale consumer group | `eventbus_outbox_oldest_held_age_seconds` > 1d 持續 30m | 有 group 的 cursor 沒越過一天以前寫入的列。可能原因包括沒人跑的 group（舊 `worker.consumer_group`、E2E 的 `test-<ts>.*`）、停住或仍在消化舊積壓的 live group、長時間未結束的寫入交易；要分辨，看 `AdminService.Prune` dry run 的 `blockers`、該 group 有沒有 worker 在跑、cursor 有沒有前進、`pg_stat_activity`。移除不會再跑的 group 見下方「移除不會再跑的 consumer group」 |
| Eventbus metrics absent or failing | `max(eventbus_collect_failed) or absent(eventbus_collect_failed)` > 0 持續 10m | 有 eventbus 量測失敗，或沒有 `eventbus_collect_failed` series；合成一條，兩者交替也算同一段 10 分鐘。告警的值不是失敗數（沒有 series 時也是 1），先查 `max(eventbus_collect_failed)` 看最近 10 分鐘以上。**沒有結果**：沒有 worker 在送；跑著的 worker 沒有註冊 consumer 也會回報，不看 service name（`worker prune` / `worker poison` 不回報）。可能原因包括 worker 沒在跑、`otel.endpoint` 沒設或 export 沒到 collector、worker 是還沒有這個 gauge 的舊版；要分辨，看 worker 程序與版本、`otel.endpoint`、`count by (job) (go_goroutine_count)` 列出哪些服務有在匯出。**有大於 0 的數字**：有量測失敗（每個 cursor、poison 表、outbox 表、inbox 各一個），失敗的量測那一輪不回報 series。數字不是獨立故障的個數：少一張 offsets 表，該 topic 的 lag 與 outbox 兩個量測都失敗；量測共用 5s，逾時之後的也會失敗。可能原因包括 Postgres / Redis 連不到、查詢太慢、表不存在（migration 沒套）；要分辨，看 worker 的 stderr：`eventbus: …` 每行指出哪個量測與錯誤（純文字，不是 JSON log） |
| Auth credential rejections | `rate(auth_decisions_total{result="invalid"}[5m])` > 1/s 持續 5m（by `method`） | 有人在猜 key / 重放 token，或 key 換了 client 還送舊的；Loki `{service_name="rpc"} \| code="unauthenticated"` 看是哪個 procedure、request id（credential 本身不記）。rate limit 在 auth 外層，洪水先被擋 |
| Auth permission denied | `rate(rpc_server_call_duration_seconds_count{rpc_response_status_code="permission_denied"}[5m])` > 0.1/s 持續 10m（by `rpc_method`） | 驗過身分但 role 不夠（`auth.permission_denied`）：access line 有 `sub`，是正當 operator 就補 role（`name=key:role` / JWT `roles`），不是就是在摸 admin surface |

除了「Eventbus metrics absent or failing」與「OIDC JWKS not refreshed」，每條都帶 `__dashboardUid__` / `__panelId__`，所以「Worker — eventbus」與「Auth」的 panel 上會畫 alert 狀態。只有 rule 沒有送達：contact point /
notification policy 由部署環境依 `severity` label 自己接（Grafana → Alerting → Notification policies）。Alerting provisioning
只在啟動時讀，改完一樣 `task grafana-reload`。

踩雷：Grafana 13 的 file provisioner 用 inotify 監看資料夾，podman machine / Docker Desktop 的 bind mount 在 macOS 上
不會把事件傳進容器，所以改 JSON 不會自動重載 → `task grafana-reload`。另外 OTLP 的 metric export 間隔 60s，
`rate()` 剛啟動前兩分鐘是空的。`compose-down -v` 會清掉 Grafana 的 DB，但 provisioning 會重建 dashboard。
Retention 預設 72h（compose 的 `LGTM_RETENTION`，透過 image 的 `LOKI/TEMPO/PROMETHEUS_EXTRA_ARGS` 下 flag；Pyroscope v2 storage
還沒有時間型 retention）。Loki 突然沒 log 但 metrics / traces 正常，先看 `podman machine ssh df -h /`：VM 磁碟快滿時 Loki 的
WAL 會判 disk full、對每個 push 回 503 整批丟掉（`loki_ingester_wal_disk_full_failures_total`），跟 app 無關，`podman system prune` 就好。

## 移除不會再跑的 consumer group

沒有「只刪 cursor」的操作：`--forget-group`（RPC 的 `forget_groups`）是一次完整 prune 的一部分。

- 範圍內逐張 topic 表：先刪掉該 group 在這張表的 cursor，再刪比 `--older-than` 老、且每個剩下的 cursor 都已越過（或停在該列）的列。
  之後刪比 `--older-than` 老的 inbox 列，有登記的 schema 的 poison 表還停著的 id 保留。
- 省略 `<bc>`（RPC 的 `bounded_context` 留空）時，範圍是所有登記的 schema。
- 沒有任何 cursor 的表會跳過（包括這次剛刪掉最後一個 cursor 的表），除非帶 `--unconsumed`。
- 只用在不會再跑的 group：同名 group 之後再啟動會當成新 group，從 `worker.start_from` 開始。

步驟：

1. 帶 `<bc>` 和自己的保留期間（下面的 720h = `2592000s` 只是例子）跑 dry run，它不刪任何東西：

   ```bash
   task prune -- --older-than 720h --forget-group <group> --dry-run <bc>
   ```

   RPC 是 `POST /api/admin.v1.AdminService/Prune`：

   ```json
   {"bounded_context":"<bc>","older_than":"2592000s","dry_run":true,"forget_groups":["<group>"]}
   ```

2. 核對每張表的筆數，以及 NOTE 的 `would forget` 與跳過原因（RPC 是 `rows`、`forgotten`、`skipped`）。
3. 每一項都接受，才拿掉 CLI 指令的 `--dry-run` 再跑；有一項不接受就停在 dry run。

## Worker 輪詢間隔（`worker.poll_interval`）

`postgres` broker 的 handler 靠輪詢 outbox 表拿事件（watermill-sql 的 `PollInterval`；redis 模式只有 forwarder 的 SQL 端輪詢）。watermill-sql 只有在一次查詢**沒拿到訊息**之後才等滿一個間隔，所以這個間隔是閒置時的**上限**、不是下限：新事件在等待期間任何時刻到達，額外延遲落在 0 到約一個間隔之間；找到訊息時 subscriber 不會等，下一次查詢立刻發出，所以忙碌時看到的是 handler 本身的速度。排程、DB 與 handler 處理仍會再加上延遲。實測：保留 library 預設 1s、空 poll 後 900ms 才 publish，事件約 104ms 就送達（watermill-sql v4.1.5 `pkg/sql/backoff_manager.go`：只有 noMsg 才回傳 `pollInterval`）。

預設 200ms（舊預設是 library 的 1s）：間隔是閒置時新事件等待的上限，也決定閒置時對 Postgres 的輪詢頻率。

**成本怎麼算**：每個輪詢迴圈每個間隔一次輪詢（一個短交易，約 3 條 statement：offsets `FOR UPDATE`、取訊息、更新 cursor），所以

```
輪詢 xact/s ≈ 輪詢迴圈數 × replica 數 ÷ 間隔(秒)
輪詢迴圈數 = postgres broker：所有 BC 的 handler subscription 數
           = redis 模式：forwarder 對每個 distinct forwarded topic 各 Subscribe 一次（apps/worker/app.go），一個 topic 一個迴圈
```

目前主線沒有 BC 有 consumer，輪詢迴圈數是 0；有 consumer 之後照上式算：例如 5 個輪詢迴圈、200ms、2 個 replica ≈ 50 xact/s；KEDA 把 worker 撐到 10 個 replica 就是 250 xact/s（1s 時是 50）。這些輪詢是索引上的小查詢，但它們佔連線、也佔 `max_connections`——調小間隔前先算好 replica 上限。

**要不要調**：看 `eventbus_consumer_lag` 與 `eventbus_consumer_oldest_age_seconds`。
- 平常 lag 為 0、`oldest_age` 幾乎都在一個間隔之內：輪詢等待最多約一個間隔，要更低才縮間隔（如 100ms）。
- lag 持續 > 0 且 `oldest_age` 遠大於間隔：縮間隔沒用（拿到訊息就不等間隔，見上）。可能原因包括 handler 吞吐不足、訊息在重試、消費停了；要分辨，看 `eventbus_consumer_duration_seconds` 與 `message` log（forwarder 兩者都沒有，看它的 cursor 有沒有前進）。`postgres` broker 下加 replica 是否有效取決於 broker：每個 replica 的 cursor 列是 `FOR UPDATE`（同一個 topic 的輪詢要輪流領），這是對機制的推演，沒有量過；要靠加 replica 擴充，改用 `worker.broker: redis`（本文沒有量 redis 模式的吞吐）。
- Postgres 的 `pg_stat_database.xact_commit` 在閒置時就很高、或連線數吃緊：放大間隔（如 500ms–1s），延遲換 DB 負載。
重送（nack）與查詢失敗後的等待仍是 library 的 1s：handler 失敗由 `Register` 的 Retry 在行程內重試，不靠 nack；DB 出錯時也不該更頻繁地打它。

設定：`worker.poll_interval` / `APP_WORKER_POLL_INTERVAL`（Helm `config.worker.poll_interval`），必須 > 0。

## Deploy（Helm）


### Upgrade notes — image 裡預設的 service name 由 `app` 改為 `rpc`／`worker`

appVersion 2.0.10 及更早的 image，沒設 `otel.service_name` 時 `service.name`（Prometheus `job`、Loki `service_name`）是 `app`；這之後的版本是 `rpc`／`worker`。`worker prune` CronJob 是同一個 binary，名稱也是 `worker`。已經設了名稱的部署照舊用設定值。

- **要改的地方**：alert、dashboard、查詢裡用到 `job="app"` 或 Loki `service_name="app"` 的，改成 `rpc` 或 `worker`。`rpc` 的 plain HTTP route 指標（`http_server_*`）另有 `server_address` label，值也跟著從 `app` 變成 `rpc`。
- **想保留舊名稱**：
  - values 設 `config.otel.service_name: app`：寫進共用的 ConfigMap，rpc、worker、prune CronJob 都是 `app`。
  - `rpc.extraEnv`／`worker.extraEnv` 設 `APP_OTEL_SERVICE_NAME`：只蓋到各自的 Deployment，**蓋不到 prune CronJob**（它仍是 `worker`）。環境變數優先於設定檔。
- **退回舊 image**：名稱變回 `app`。
- **升級前後的資料**：已經寫進去的 `app` series 與 log 不會改名，查詢的時間範圍跨過升級時點時，新舊名稱都要比對（`job=~"app|rpc"`）。停掉的程序最後送出的值，在 Prometheus instant query 仍查得到約 5 分鐘（本 repo compose 用的 `grafana/otel-lgtm` 上，以停掉的 `worker prune` 實測）。滾動升級期間的情形沒有實測。

### Upgrade notes — chart 0.4.0：secret 改由 config overlay 提供（#627）

不相容變更，所以 minor 往上（0.3.95 → 0.4.0）。

- **資源名稱**：下文的 `<fullname>` 是 chart 的 `x-monorepo.fullname`，規則定義在 `deployments/helm/x-monorepo/templates/_helpers.tpl`，會受 `fullnameOverride`、`nameOverride` 與長度截斷影響，這裡不重複列規則。實際名稱以 `helm template <release> …`（或 `kubectl get` 讀到的結果）為準。預設、沒有任何 override 時，release `api` 的 `<fullname>` 是 `api-x-monorepo`。Deployment 是 `<fullname>-rpc`、`<fullname>-worker`。`<release>` 只在指 Helm release 本身時用（`helm rollback <release>`）。
- **移除的 values 與 template**：`secrets.{postgresUrl,redisUrl,apiKeys,jwtHs256Secret,existingSecret}`、`templates/secret.yaml`、container 的 `envFrom`、`checksum/secrets` annotation、migrate hook 的 `<fullname>-migrate-env`。values 裡還留著 `secrets` 這個 key，`helm template`／`helm upgrade` 在 render 階段就失敗（kind 上以 0.3.95 的 values 檔升級實跑），不會讓 Pod 在沒有 Postgres URL 的情況下起來。
- **升級時 Helm 會刪掉的資源**：`<fullname>-env` Secret（kind 實跑：0.3.95 升到 0.4.0 後 `kubectl get secret` 已無 `x-monorepo-env`）。`secrets.existingSecret` 指的、你自己管的 Secret 不在 chart 的 manifest 裡，Helm 不碰它，但新 chart 也不再讀它。
- **ServiceAccount**：設了 `configOverlay.volume` 就必須 `serviceAccount.create: false` 並帶 `serviceAccount.name`（預先建好的）。0.3.x 的 chart 自己 render 過 ServiceAccount（名稱是 `serviceAccount.name`，空的話是 `<fullname>`），**新的 `serviceAccount.name` 不能用那個名字**：它不在新 chart 的 manifest 裡，Helm 會在升級結束時刪掉它（kind 實跑：同名升級後 `kubectl get sa` 回 NotFound）。對真實 cluster 的 `helm install`／`helm upgrade`，chart 會偵測這種情況並在 render 時失敗；`helm template` 與 `--dry-run=client` 沒有 cluster，偵測不到，要自己注意。另建一個不同名字的 ServiceAccount，帶上雲端身分（見下）再升級。
- **升級前要先備好**：(1) 另名的 ServiceAccount 與雲端身分；(2) 存著 overlay 檔內容的雲端 secret 與 SecretProviderClass；(3) values 換成 `configOverlay`。沒設 `configOverlay.volume` 的話：不掛 volume、不 render migrate hook，Pod 讀不到任何 secret key（見 `NOTES.txt` 的警告）。
- **回退**：見下方「Secret：config overlay 與 Secrets Store CSI」的 rollback 界線，**image 不能單獨退**。

### Upgrade notes — chart 0.3.88：移除 web console（#597）

這一版移除 `web/apps/console` 與它的發布、部署、CI：chart 不再有 console 的 Deployment／Service／Ingress／NetworkPolicy，release 不再推 `ghcr.io/blackhorseya/x-monorepo/console`。`web/`（Turborepo）、`web/packages/proto`、`task gen-ts` 保留。

- **升級時 Helm 會刪掉的資源**：`helm template`（0.3.87，帶 `console.enabled=true`、`console.ingress.enabled=true`、`networkPolicy.enabled=true`）有 `<fullname>-console` 的 Deployment、Service、Ingress、NetworkPolicy 四個；0.3.88 沒有 console 的 template，同樣帶 `networkPolicy.enabled=true` 渲染不出任何 console 資源。實際的升級路徑是先從 values 拿掉 `console.enabled`（見下一條，否則 render 失敗），再升到 0.3.88，這四個資源就會從 release 刪掉。`console.enabled` 預設 off，沒開過的 release 渲染結果與 0.3.87 逐行相同（正規化掉 `helm.sh/chart` label 與註解後 0 行差異）。以上是 template 的比對，**沒有**在叢集上做 `helm upgrade` 實測。
- **Helm values**：`console.enabled=true` 會讓 `helm template` 與 `helm install --dry-run=client` 在 render 階段失敗、exit 1（helm v4.3.0 實跑；`helm lint --strict` 在 v4.3.0 是 exit 0，所以不要拿 lint 當這個檢查的閘；`helm upgrade` 走同一個 render，未在叢集上跑；`console.enabled: the web console was removed in chart 0.3.88 …`），必須從 values 拿掉。只檢查 `console.enabled`；其他留著的 `console.*`、`networkPolicy.console.*` 不會報錯，只是沒有人讀（chart 沒有 `values.schema.json`），可以一併拿掉。
- **NetworkPolicy**：`networkPolicy.enabled=true`、`networkPolicy.rpc.ingressFrom` 是空的、而且原本 `console.enabled=true` 的 release，0.3.87 的 rpc NetworkPolicy 只放行 console 的 pod；0.3.88 沒有 console，空的 `ingressFrom` 依既有規則是「該 port 對任何來源開」（rpc NetworkPolicy 不再有 `from`）。因為上面的檢查，這種 release 升到 0.3.88 不會被靜默放寬：`console.enabled` 還在 values 裡就先 render 失敗。拿掉 `console.enabled` 之前，先決定 `networkPolicy.rpc.ingressFrom`：要維持收緊就列出實際的來源（ingress controller、Prometheus 等），留空就是對任何來源開。`ingressFrom` 本來就有列的 release，0.3.88 只剩列出來的 peers。
- **image**：最後一版含 console 的 chart 是 0.3.87（appVersion 0.70.7）；第一個不再發 console image 的 release 是本變更合併後的下一版，**尚未發布**。已發布的舊 image、舊 chart 不動。
- **回滾界線**：只寫實測到的：上面的資源差異、`console.enabled=true` 的 render 失敗，以及 NetworkPolicy 渲染結果。**未實測**：叢集上實際 `helm upgrade`／`helm rollback` 的行為。

### Upgrade notes — chart 0.3.79：移除 identity bounded context（#561）

這一版把 identity bounded context 從 template 移除：`pkgs/identity`、`protos/identity`、它的 migration、`worker bootstrap`（含 `task bootstrap`）、Console 的 identity 頁與 OIDC 登入（#562）、k6 測試與 CI job、Grafana 的 identity 面板列與告警。**不寫 DROP migration**（既有資料庫怎麼辦見下）。platform 的擴充點（OIDC verifier、`server.CredentialResolver`、`server.ExternalIdentityResolver`）保留。

- **既有資料庫**：template 不寫 DROP migration。升級後 `identity` schema 與 `identity.schema_migrations` 原樣留著，沒有任何程式再讀寫它。實測：新 `migrate` 的清單是空的，`up`／`down`／`version` 對留著 `identity` schema 的資料庫都不輸出、不報錯、不碰它（`apps/migrate/main_test.go` 的 `TestRun_LeavesAnUnknownSchemaAlone`）；新 `worker` 對這樣的資料庫正常啟動、收到 SIGTERM 正常結束（發版前在 PR 分支用一次性資料庫手動測，沒有留成自動測試）；新 rpc 對這樣的資料庫**未實測**。不需要這些資料就自己備份後移除（`DROP SCHEMA identity CASCADE;` 是常見寫法，**本 repo 沒有驗過**）；要從乾淨狀態開始就重建資料庫。新安裝不會建立 `identity` schema。
- **行為**：
  - rpc 不再有 `identity.v1`（帳號、API key 管理、外部身分綁定、邀請、撤銷、`WhoAmI` 都沒有了，路由已不存在，呼叫不會成功）；`worker bootstrap` 與 `task bootstrap` 移除（`worker bootstrap` 現在是 `unknown command`）。靜態 `auth.api_keys` 與 `auth.jwt` 是僅有的兩種內建憑證。
  - **`auth.mode` 是 `optional` 或 `required` 而 `auth.api_keys`、`auth.jwt` 都沒設，rpc 現在拒絕啟動**（以前靠 identity 資料庫裡的 key 就能起來）。
  - **`auth.oidc.enabled: true` 現在在啟動時被拒絕**（`auth.mode: off` 也一樣）：template 的 rpc 沒有接 `server.ExternalIdentityResolver`；`auth.oidc` 設定本身有效時，錯誤訊息指向那個 interface 與 `apps/rpc/wire.go`，設定無效（例如 `issuers` 是空的）時先以設定錯誤失敗，順序見 [auth.md](auth.md#啟動檢查的順序)。要用外部 OIDC 登入，自己實作並在 `apps/rpc` 的 wire 接上（`apps/rpc/startup_test.go` 逐格釘住）。
  - `poison`／`prune` 在沒有事件 BC 時沒有資料可看。
- **Helm values**：`config.auth.last_used_interval` 已移除；舊 values 帶著它不會報錯（新 binary 對 env `APP_AUTH_LAST_USED_INTERVAL` 與設定檔的 `auth.last_used_interval` 兩種都忽略、照常啟動），可以拿掉。
- **監控**：`identity_resolver_*` 指標、告警 group `rpc-identity`（Identity resolver errors）與 Grafana 的「Identity」面板列移除；JWKS stale 告警與「Auth」面板列保留（它們量的是 platform 的 verifier 與 auth interceptor）。
- **文件**：`docs/identity.md`、`docs/identity-login.md` 已刪除（內容在 git 歷史）。platform 認證擴充點見 [auth.md](auth.md)。
- **k6**：`tests/k6/`、`task k6*` 與 CI 的 `k6`、`k6-auth`、`k6-wire` job 移除（#561 的決定：template 不附壓測腳本）。
- **image**：第一個不含 identity 的 image tag 預計是 v0.70.0，**尚未發布**。
- **回滾界線**：只寫實測到的。實測：新 binary 帶著舊 values 的 `auth.last_used_interval` 照常啟動，所以 chart 0.3.78 的 values 配新 image 在這一項不會被擋；`identity` schema 沒被新 `migrate` 動過（上面的測試），所以回退到含 identity 的版本時它的資料還在。**未實測**：舊 chart 的 migrate hook 配新 migrate、舊 ConfigMap 的其他鍵、舊版 migrate／rpc／worker 接回這個 schema 後能否正常運作。

### Upgrade notes — chart 0.3.73：移除 catalog 與 catalog-rpc（#518 切片 2）

這一版把 catalog bounded context 與 `apps/catalog-rpc` 從 repo 移除（程式、proto、Helm、console、k6、CI 與文件）。**不寫 DROP migration**，所以升級本身不會動到既有資料；要注意的是下面幾件事。

- **資料庫裡的 schema 原樣留下**：已部署環境的 `catalog` schema（`catalog.products`、`catalog.schema_migrations`）不會被刪；新安裝不會建立它（`apps/migrate` 不再跑 catalog 的 migration）。
- **要清除時是手動步驟**：先備份，確認沒有任何程式還在讀它，再執行：

```sql
DROP SCHEMA catalog CASCADE;
```

- **回滾界線**：這份 notes 只涵蓋回滾到上一版 chart 0.3.72（v0.67.9）：它需要 catalog-rpc 與 `catalog` schema。若已 `DROP SCHEMA catalog`，該版的 catalog-rpc 與 rpc 仍然起得來、readiness 也會是 200（啟動與 readiness 只 ping Postgres，不查 `catalog.products`），但第一次讀寫 catalog 才會因缺表失敗，rpc 對 catalog 的呼叫可能回 `catalog.unavailable`（catalog-rpc 5xx 會被映射成這個；實際取決於 catalog-rpc 缺表時怎麼失敗，本次沒有實測）。所以健康檢查通過不代表回滾成功；要讓 catalog 請求恢復，必須先還原 schema 與資料（從 DROP 前的備份）。清除 schema 之前，先確認不需要回滾。回滾到更早的 chart 不在這份 notes 的範圍：拓樸隨版本不同（例如已核對的 0.3.35〔v0.53.0〕，catalog 在 rpc 行程內、沒有 catalog-rpc；其他版本沒有核對，不要假設），請看該版本自己的文件。
- **以 Helm 部署時**：`helm upgrade` 到 0.3.73，chart 之前 render 過的 catalog-rpc 資源（Deployment、Service、ConfigMap；依當時的 values 還有 `<fullname>-catalog-rpc-env` Secret〔沒設 `secrets.catalogRpc.existingSecret` 才有〕、PDB〔`replicaCount` > 1 且開啟才有〕、ServiceMonitor〔`catalogRpc.serviceMonitor.enabled` 才有〕、NetworkPolicy〔`networkPolicy.enabled` 才有〕）因為模板移除，由 Helm 刪除。**不是 Helm 管的東西不會被動**，需要手動清理：
  - 自己管的 Secret（`secrets.catalogRpc.existingSecret` 指的那個）。
  - 沒有走這個 chart 部署的 catalog-rpc Deployment（以及它的 Service 等）。
  - 舊的 image tag：`ghcr.io/blackhorseya/x-monorepo/catalog-rpc:*` 的既有 tag 不受影響，之後不再發佈。

```bash
# 先列出 chart 渲染過、還留在叢集裡的（正常升級後應該是空的），確認清單再刪
kubectl -n <ns> get deploy,svc,cm,secret,pdb,servicemonitor,networkpolicy -l app.kubernetes.io/component=catalog-rpc
# 自己管的 Secret 要用名字刪
kubectl -n <ns> delete secret <name>
```

- **Helm values**：`catalogRpc`、`secrets.catalogRpc`、`rpc.waitForCatalog`、`networkPolicy.catalogRpc`、`config.catalog` 已移除；升級時請從自己的 values 拿掉（留著只是無效鍵）。`APP_CATALOG_*` 環境變數不再被讀取。
- **行為**：rpc 不再有 `catalog.v1`（`UpsertProduct`／`GetProduct`／`ListProducts`／`DeactivateProduct`／`QuotePrices` 都沒有了，這些 procedure 的路由已不存在，呼叫不會成功），console 的 Products 頁（`/products`）移除。rpc 不再需要 catalog upstream 即可啟動；`rpc --wait-catalog` 與 initContainer `wait-for-catalog` 移除，rpc 現在只有 `--version`／`-v` 一個參數。
- **錯誤碼**：`catalog.unavailable` 與 `product.*` 移除（`docs/error-codes.md` 同步）。
- **trace**：目前沒有任何服務信任遠端 trace（`server.TrustRemoteTrace` 沒有使用者，函式仍在 `pkgs/platform/server`）；rpc 一直不延續外部的 `traceparent`，見 `docs/observability.md`。
- **kind**：`helm-kind-core` 不再跑 `negative.sh`／`outage.sh`（只有 install → smoke → upgrade → smoke）；`ci-negative/` 目錄清空，`check-negative.sh` 移除，`task helm-check` 不再跑它。

### Upgrade notes — chart 0.3.71：移除 ordering、inventory、payment（#518 切片 1）

這一版把 ordering、inventory、payment 三個 bounded context 從 repo 移除（程式、proto、Helm、console、k6、CI 與文件）。**不寫 DROP migration**，所以升級本身不會動到既有資料；要注意的是下面幾件事。

- **資料庫裡的 schema 原樣留下**：已部署環境的 `ordering`、`inventory`、`payment` 三個 schema（含表、type，以及各自的 events／offsets／poison／inbox 表）不會被刪；新安裝不會建立它們（`apps/migrate` 不再跑這三個 BC 的 migration）。
- **要清除時是手動步驟**：先備份，確認沒有任何程式或排程還在讀它們，再執行：

```sql
DROP SCHEMA ordering CASCADE;
DROP SCHEMA inventory CASCADE;
DROP SCHEMA payment CASCADE;
```

- **Redis broker**：若使用 `worker.broker: redis`，名為 `ordering.v1.*`、`inventory.v1.*`、`payment.v1.*` 的 Redis Stream 與 consumer group 也會留下，需手動 `DEL`；先列出（例如 `redis-cli --scan --pattern 'ordering.v1.*'`）確認清單，再刪。
- **Helm values**：`config.ordering`、`secrets.paymentRpc`、`paymentRpc`、`networkPolicy.paymentRpc`、`expire` 已移除；升級時請從自己的 values 拿掉（留著只是無效鍵）。`APP_ORDERING_*`／`APP_PAYMENT_*` 環境變數不再被讀取。`payment-rpc`、`payment-worker` image 不再發佈（既有 tag 不受影響）。`worker expire`、`task expire` 子命令已移除。
- **migrate**：`apps/migrate` 的 `migrate version`／`down` 輸出不再包含這三個 schema。
- **Grafana**：Saga／Payment 面板列與 saga-pending、reservation-expiry、commit-short、payment-* alert 已移除；eventbus／auth／identity 的面板與 alert 保留（identity 的在 chart 0.3.79 移除）。
- **依 consumer lag 擴縮 worker**：目前沒有載具（沒有 BC 發 event）；ScaledObject 的 render 與 schema 由 `task helm-check` 的 `ci/redis-values.yaml` 驗（沒有叢集裝 KEDA，不驗 KEDA 是否接受它）；#518「已知缺口」未定案。

`deployments/helm/x-monorepo/` 是這些 image 的 chart，沒有 dependency、不假設 ingress controller 或 secret 工具。它做的事是把
README 的 server / Events 節講的「部署要配合的行為」寫成算式，而不是讓人手抄：

| 物件 | 怎麼接 app |
|---|---|
| ConfigMap `config.yaml` | `values.config` 原樣 render（key 同 `configs/config.example.yaml`），`APP_CONFIG` 指過去；預設 `http.docs: false`、`log.format: json`、`auth.mode: off` |
| config overlay（`configOverlay`） | 設了 `configOverlay.volume`（任一 volume source：CSI、Secret、projected）才有。每個 workload（rpc、worker、prune CronJob、migrate hook）把同一個 volume 唯讀掛到固定目錄 `/etc/x-monorepo-overlay`，`APP_CONFIG_OVERLAY` 指向 `/etc/x-monorepo-overlay/<configOverlay.fileName>`（預設 `secrets.yaml`）。檔裡只放 secret key（`postgres.url`、`redis.url`、`auth.api_keys`、`auth.jwt.hs256_secret`），契約見 [config.md](config.md)。chart 不 render SecretProviderClass（各 provider 寫法不同，自己管，範例見下方「Secret：config overlay 與 Secrets Store CSI」）。沒設：不掛 volume、不設 `APP_CONFIG_OVERLAY`、不 render migrate hook。chart 不再建立或讀取任何 k8s Secret |
| rpc Deployment | liveness `/api/healthz`、readiness `/api/readyz`；`rpc.shutdown.{delaySeconds,timeoutSeconds}` 變成 `APP_HTTP_SHUTDOWN_*`，`terminationGracePeriodSeconds = delay + timeout + graceMargin`，`readiness.periodSeconds > delaySeconds` 直接 render 失敗。image 是 distroless 沒 shell，所以沒有 `preStop: sleep`——app 自己的 `shutdown_delay` 就是那個 sleep。 |
| worker Deployment | **沒有 probe**（worker 沒 HTTP server；起不來會 exit 非 0 由 Deployment 重啟，健康看 `eventbus_*` gauge 與 alert）；`terminationGracePeriodSeconds` 預設 30，< 19 render 失敗 |
| migrate Job | `pre-install,pre-upgrade` hook 跑 `migrate up`：新 code 不會先於新 schema 起來。只在 `migrate.enabled` 且設了 overlay 時 render（Postgres URL 從 overlay 來）；沒設 overlay 就跳過。hook 只掛 overlay、只設 `APP_CONFIG_OVERLAY`，不掛 ConfigMap。hook 在 chart 自己建的 ServiceAccount 出現之前就跑，CSI provider 又以 pod 的 ServiceAccount 向雲端認證，所以設了 overlay 時 `serviceAccount.create` 必須是 `false`、`serviceAccount.name` 指到預先建好的 ServiceAccount，不符合就在 render 時失敗；所有 workload（含 hook）都用它 |
| prune CronJob | `worker prune --older-than <prune.olderThan>`（預設 720h、每天一次、`concurrencyPolicy: Forbid`）；`prune.forgetGroups` 對應 `--forget-group`（設之前先看「移除不會再跑的 consumer group」）。alert「retention overdue」的 45d 是 720h 的 1.5×，改一個要一起改 |
| auth.oidc（`config.auth.oidc`） | 外部 OIDC token verifier 的 values，原樣進 ConfigMap：`enabled`（預設 `false`，關著時不做 OIDC 語意驗證、不建 verifier）、`issuers[]`（`issuer` https、`audience`＝我們的 client id、`mapping` `bound`\|`auto_provision`、dev 才用的 `allow_insecure_issuer`）。**chart 不含 IdP**——Keycloak / Auth0 / Entra 自備；`auth.jwt` 也有設時，`auth.jwt.issuer` 要釘住且不得等於任一 OIDC issuer，否則 Pod 起不來。list 不能用 env 覆蓋，只能寫在 values。**template 的 rpc 沒有接 `server.ExternalIdentityResolver`，`enabled: true` 會在啟動時被拒絕**（見 chart 0.3.79 的 upgrade notes）；要用就自己實作並在 `apps/rpc` 的 wire 接上，契約見 [auth.md](auth.md) |
| HPA / PDB / Ingress | rpc：CPU HPA（開了就不 render `replicas`、要有 `resources.requests.cpu`）、PDB 只在可能 >1 replica 時 render、Ingress 走 HTTP/1.1（Connect / gRPC-Web），原生 gRPC 要另外 h2c |
| ServiceMonitor（`rpc.serviceMonitor.enabled`，預設 off） | Prometheus Operator 抓 rpc Service 的 `http` port、path `/api/metrics`（gin route，auth 開著也不擋）；operator 靠 label 選 ServiceMonitor，`serviceMonitor.labels` 放它要的（kube-prometheus-stack 是 `release: <name>`）。只管 rpc——worker 沒 HTTP server，它的 metrics 只能走 `config.otel.endpoint` |
| NetworkPolicy（`networkPolicy.enabled`，預設 off） | 每個 Deployment 一張、只管 ingress（egress 不碰：DB / Redis / collector 在哪是 cluster 的事）。rpc 放行 `networkPolicy.rpc.ingressFrom`（NetworkPolicyPeer list；**空 = 該 port 對任何來源開**，要收緊就列 ingress controller 與 Prometheus 的 namespace）；worker 不收任何 ingress。要 CNI 真的實作 NetworkPolicy 才有效，kind 預設的 kindnet 不會，所以 helm-kind 驗不了，check.py 驗形狀 |
| worker autoscaling | replica 共用 `consumer_group` 就是分工（加 replica 是否有效取決於 broker，見「Worker 輪詢間隔」的「要不要調」），但 handler 是 DB-bound，CPU 低時 lag 照樣長，所以 `worker.autoscaling.metric` 預設 `lag`：KEDA `ScaledObject` 用 Prometheus trigger 查 `max(eventbus_consumer_lag{consumer_group=~"<group>\\..*"})`（gauge 是 per replica，取 max 不 sum；要 `config.otel.endpoint`，否則拒絕 render）；沒 KEDA 的 cluster 用 `metric: cpu` 出普通 HPA。實測踩到的三件事都做成 render 時就擋：`lag.prometheusAddress` 要 `http://<svc>.<ns>.svc:<port>`（KEDA operator 從**它自己的** namespace 解析，裸 Service 名不通）；`minReplicas` 必須 ≥ 1（lag gauge 是 worker 自己報的，0 個 replica 就沒人報）；`pollingInterval` / `cooldownPeriod` 只對 scale-to-zero 有效，縮回去的節奏是 HPA 的 `behavior.scaleDown`（預設 stabilization 300s，`worker.autoscaling.behavior` 透傳） |

**Migration 通則**：migration 在**一個交易**裡跑；`ALTER TABLE` 取 ACCESS EXCLUSIVE lock 並持有到整個 migration commit，該表的**讀與寫**都會等到它結束，大表請排維護窗口（窗口要涵蓋讀流量）。順序是先 migrate 再升 rpc／worker（chart 的 `pre-upgrade` hook 已保證）。golang-migrate 在執行檔案之前就把 `<schema>.schema_migrations` 標成 `<N> dirty=true`，所以失敗之後每次 `migrate up` 都拒絕（`Dirty database version N`）：排除原因後把版本設回 `N-1` clean 再重跑。**不要用 `task migrate -- down` 退單一 BC**——它對每個 BC 各退一步（每個 BC 的最新 migration 都會回滾）；只退一個 BC 時，在該 BC 的資料庫以專屬的 rollback runbook 執行（`BEGIN; …; UPDATE <schema>.schema_migrations SET version = <N-1>, dirty = false; COMMIT;`）。目前沒有 BC 有 rollback runbook 案例，新增時的要求見 `docs/workflow.md`「單一 BC 的 rollback runbook」。

**Secret 不要印在叢集的 Pod stdout**：叢集裡任何 Pod（Job、`kubectl run`、`kubectl exec`）的 stdout 都會進 Pod log，也可能被 log collector 收走。會輸出 secret 的操作者指令只在自己的 terminal 跑，經 `kubectl port-forward`（或原本連 DB 的 proxy / bastion）連 DB，不要寫成叢集裡的 Job。port-forward 在有些環境（kind + podman 實測）會在 client 連線被重置後自己結束（`lost connection to pod`）；重跑時出現 `connection refused` 就重開 port-forward。

```bash
task helm-check    # 每個 ci/*.yaml profile：helm lint --strict → helm template | kubeconform -strict → deployments/helm/check.py
helm install api deployments/helm/x-monorepo -n app --create-namespace \
  -f overlay-values.yaml \
  --set config.otel.endpoint=otel-collector:4317   # image 是 public 的 ghcr，不用 pull secret
```

`overlay-values.yaml`（`configOverlay` 與預先建好的 ServiceAccount；`volume` 的內容就是一個 Kubernetes volume source）：

```yaml
serviceAccount: { create: false, name: x-monorepo-app }   # 事先建好，帶雲端身分（見下）。從 0.3.x 升級時不要用 0.3.x chart 建過的 SA 名稱（預設是 `<fullname>`，release 名 x-monorepo 就是 `x-monorepo`），否則 render 會被擋
configOverlay:
  fileName: secrets.yaml                               # 要等於 volume 提供的檔名
  volume:
    csi:
      driver: secrets-store.csi.k8s.io
      readOnly: true
      volumeAttributes: { secretProviderClass: x-monorepo-secrets }
```

`check.py` 是 chart 裡唯一有邏輯的地方的測試：rpc 的 grace period 算式與 env、readiness period 的關係、worker 沒 probe、overlay（每個 workload 含 migrate hook 都掛 volume、`APP_CONFIG_OVERLAY` 指向它、沒設就不掛、沒設不 render migrate hook、設了卻沒有預建 ServiceAccount 時 render 失敗）、values 還留著 `secrets` 時 render 失敗、prune 的 args。ServiceMonitor 選到 rpc Service 的 port、NetworkPolicy 的 peers（`ingressFrom` 原樣、空就不出 `from`）。`ci/` 四個 profile（預設 + overlay（Secret volume）；redis broker + HPA + ingress + auth required + worker 以 lag 擴縮（ScaledObject，kubeconform 用 CRDs-catalog 的 `keda.sh` schema 驗）+ overlay（projected volume、自訂檔名）；hardened：NetworkPolicy 列 ingress-nginx / monitoring + ServiceMonitor + overlay；no-overlay：沒有 overlay、chart 自建 ServiceAccount、不 render migrate hook）。CI 沒有 CSI driver，profile 用一般的 Secret／projected volume 當載體，chart 不在乎 volume 的來源。
在 CI 的 `helm` job 跑。真的裝一次是 `task helm-kind`（CI 的 `helm-kind` job）：起 kind cluster、`deployments/helm/kind/deps.yaml`
放一個拋棄式 Postgres + Redis（chart 沒有 subchart dependency，production 接 managed DB，這份只給 smoke 用）、`kind/overlay-fixture.yaml` 在同一個 namespace 建 overlay 用的 Secret 與預建的 ServiceAccount（kind 沒有 CSI driver，也沒有雲端身分：CSI provider 以 ServiceAccount 向雲端認證這一段**沒有實測**）、從 working tree build 三個 Go image（rpc / worker / migrate）
`kind load` 進去、`helm upgrade --install --wait` 兩次（第一次走 pre-install hook、第二次走 pre-upgrade），每次跑 `kind/smoke.sh`：
rpc 的 `/api/readyz` 與 `/api/version`。本機約 1 分鐘（cluster 已存在時），`task helm-kind-down` 刪 cluster。
沒有叢集裝 KEDA：worker 以 lag 擴縮的 ScaledObject 只在 `helm` job 驗 render 與 schema，KEDA operator 是否接受它、`--wait` 是否成功、OTLP collector 到 Prometheus 是否起得來都不驗。「依 consumer lag 實際擴縮 worker」暫時沒有載具（沒有 BC 發 event；#518「已知缺口」未定案）。
`appVersion`（image.tag 空時用它）由 release.yml 的 `chart` job 在每次發版後開一支 chart-only PR 跟上（bot push 不會觸發 CI，所以它自己 `gh workflow run ci.yml`；要 repo 開「Allow GitHub Actions to create and approve pull requests」，沒開就只推 branch、summary 給 compare 連結）；chart 本身沒有 publish 到 OCI registry。

### Secret：config overlay 與 Secrets Store CSI

chart 不建立 k8s Secret。secret key（`postgres.url`、`redis.url`、`auth.api_keys`、`auth.jwt.hs256_secret`）放在**一個 YAML 檔**，由 `configOverlay.volume` 掛進每個 workload，`APP_CONFIG_OVERLAY` 指向它；檔裡只准有 secret key，base（ConfigMap）裡出現 secret key 時 binary 拒絕啟動（契約與錯誤訊息見 [config.md](config.md)）。檔案內容就是整份 overlay：

```yaml
postgres:
  url: postgres://…
redis:
  url: redis://…
```

做法：把這份 YAML 當成**一筆**雲端 secret 的值，用 Secrets Store CSI 把它掛成**一個檔**，檔名要等於 `configOverlay.fileName`（預設 `secrets.yaml`）。chart 不 render SecretProviderClass，由你管理；`configOverlay.volume` 是一個通用的 volume source，與 provider 無關。

**以下兩份範例都沒有在真實的 EKS 或 GKE 叢集上跑過（未實測）。** 欄位與寫法逐項來自各 provider 的官方 repo；`task helm-kind` 也驗不到這一段（kind 沒有 CSI driver、沒有雲端身分，CI 用一般的 Secret／projected volume 當載體）。

#### chart 端（兩個 provider 相同）

```yaml
serviceAccount: { create: false, name: x-monorepo-app }   # 預先建好，帶雲端身分
configOverlay:
  fileName: secrets.yaml                                   # = SecretProviderClass 裡的檔名
  volume:
    csi:
      driver: secrets-store.csi.k8s.io
      readOnly: true
      volumeAttributes: { secretProviderClass: x-monorepo-secrets }   # = 下面 SecretProviderClass 的 metadata.name
```

| 欄位 | 出處 |
|---|---|
| `csi.driver: secrets-store.csi.k8s.io`、`readOnly: true`、`volumeAttributes.secretProviderClass` | AWS provider repo 的 [`examples/ExampleDeployment-IRSA.yaml`](https://github.com/aws/secrets-store-csi-driver-provider-aws/blob/main/examples/ExampleDeployment-IRSA.yaml)（Deployment 的 `volumes[].csi`） |
| volume 掛在 Pod 的 ServiceAccount 之下認證 | AWS repo README「Usage」（Pod 用 IRSA／EKS Pod Identity 的 service account 取 secret）；GCP repo README「Usage → Secret Manager」（"The provider will use the workload identity of the pod that a secret is mounted onto"） |

#### AWS（Secrets Manager，IRSA 或 EKS Pod Identity）

```yaml
apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: x-monorepo-secrets
spec:
  provider: aws
  parameters:
    region: us-east-1                  # 建議填：不填時 provider 會去讀 node 的 topology label，每次 mount 多一次查詢
    # usePodIdentity: "true"           # 用 EKS Pod Identity 時才開；不填 = IRSA
    objects: |
      - objectName: "x-monorepo/overlay"
        objectType: "secretsmanager"
        objectAlias: "secrets.yaml"
```

| 欄位 | 出處 |
|---|---|
| `apiVersion: secrets-store.csi.x-k8s.io/v1`、`kind: SecretProviderClass`、`spec.provider: aws`、`spec.parameters` | [aws/secrets-store-csi-driver-provider-aws README「SecretProviderClass options」](https://github.com/aws/secrets-store-csi-driver-provider-aws#secretproviderclass-options) |
| `parameters.objects`（YAML 字串的 list）、`objectName`（Secrets Manager 的 SecretId：名字或完整 ARN）、`objectType: "secretsmanager"` | 同上「SecretProviderClass options」`objects` 與子欄位 `objectName`／`objectType` |
| `objectAlias`：掛載後的檔名；不填時檔名 = `objectName`（含 `/` 會被換成 `_`，`pathTranslation` 預設） | 同上 `objectAlias`、`pathTranslation` |
| `region`：選填；不填時由 node 的 `topology.kubernetes.io/region` label 查，有額外開銷 | 同上 `region` |
| `usePodIdentity`：`"true"` 走 EKS Pod Identity，不填預設 IRSA | 同上 `usePodIdentity` |
| IAM：`secretsmanager:GetSecretValue`、`secretsmanager:DescribeSecret`，範圍收斂到這一筆 secret | 同上「Usage」的 access policy 範例 |
| ServiceAccount：IRSA 用 `eksctl create iamserviceaccount`、Pod Identity 用 `eksctl create podidentityassociation --service-account-name …` | 同上「Usage → Option 1／Option 2」 |

#### GCP（Secret Manager，GKE Workload Identity）

```yaml
apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: x-monorepo-secrets
spec:
  provider: gcp
  parameters:
    secrets: |
      - resourceName: "projects/<PROJECT_ID>/secrets/x-monorepo-overlay/versions/latest"
        path: "secrets.yaml"
```

| 欄位 | 出處 |
|---|---|
| `apiVersion`、`kind`、`spec.provider: gcp`、`parameters.secrets`（YAML 字串的 list）、每筆的 `resourceName: "projects/<PROJECT_ID>/secrets/<name>/versions/latest"` 與 `path`（掛載後的檔名） | [GoogleCloudPlatform/secrets-store-csi-driver-provider-gcp 的 `examples/app-secrets.yaml.tmpl`](https://github.com/GoogleCloudPlatform/secrets-store-csi-driver-provider-gcp/blob/main/examples/app-secrets.yaml.tmpl)；README「Usage → Secret Manager」說明這個 example 把 secret 掛到 `/var/secrets/good1.txt` |
| IAM：`roles/secretmanager.secretAccessor` 綁給 `principal://iam.googleapis.com/projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<PROJECT_ID>.svc.id.goog/subject/ns/<namespace>/sa/<service account>` | 同 README「Usage → Secret Manager」的 `gcloud secrets add-iam-policy-binding` |
| 叢集要開 Workload Identity、裝 Secrets Store CSI driver v1.0.1 以上與 provider DaemonSet | 同 README「Install」 |

#### 輪替

app 只在啟動時讀一次 overlay（[config.md](config.md)），所以輪替後以 rollout 重啟生效，**不做 hot reload**。下面用 `app.kubernetes.io/instance=<release>` 標籤選這個 release 的 Deployment（rpc、worker；chart 的 labels 與 selectorLabels 都帶 `app.kubernetes.io/instance: {{ .Release.Name }}`，`_helpers.tpl`），不依賴 fullname。CSI driver 的 rotation 與 secret sync 是 alpha（GCP README「Install」的 NOTE）；開了 rotation reconciler 後 driver 會定期重新 mount（AWS README「Rotation」），但已經讀完檔的 process 不會重讀。

```bash
kubectl -n <ns> rollout restart deployment -l app.kubernetes.io/instance=<release>
```

prune CronJob 每次排程起一個新 Pod、migrate hook 每次 `helm upgrade` 起一個新 Job，兩者都在啟動時才讀 overlay，不用手動重啟。chart 的 `checksum/config` 只涵蓋 ConfigMap：chart 看不到 overlay 的內容，只改雲端 secret 的值再跑 `helm upgrade`，Pod 不會自己 roll。

#### rollback 界線

> **警告：image 不能單獨退。** 退到不認得 `APP_CONFIG_OVERLAY` 的 image 後，rpc 可能照常 Ready、卻在 in-memory 模式運作，**寫入會靜默遺失**。要退，就 chart 與 image 一起退（`helm rollback`），見 (b)。

(a) **只退 image、不退 chart**（舊 image＋新 chart 的 overlay 設定）。在 kind 上，用不含 overlay 支援的原始碼（chart 0.3.95 當時的 main）build 出 rpc／worker／migrate 三個 image，搭 0.4.0 chart、`--set image.tag=<那組 image>` 實跑（這組 binary 不認得 `APP_CONFIG_OVERLAY`），各 workload 的結果：

| workload | 結果 |
|---|---|
| migrate hook | Job 失敗，log：`postgres.url is required (APP_POSTGRES_URL or configs/local.yaml)`；`backoffLimit: 2` → 3 個 Pod 都失敗；`helm upgrade` 以 `pre-upgrade hooks failed … Job Failed` 中止，原本在跑的 rpc／worker Pod 不動 |
| worker（hook 用 `--no-hooks` 繞過後） | 起不來，CrashLoop／Error。`config.worker.broker: postgres`：`postgres.url is required: the event tables are the outbox the worker reads or forwards`；`broker: redis`：`worker.broker is redis but redis.url is empty` |
| rpc，`broker: postgres`（chart 預設） | **起得來、readiness 回 200**（`/api/readyz` 回 `{}`），但沒有 Postgres 連線：`apps/rpc/app.go:73`「nil db = in-memory repositories, nothing to probe」，所以資料不落地、readiness 也不會報警 |
| rpc，`broker: redis` | 和 worker 一樣退出：`worker.broker is redis but redis.url is empty` |

(b) **chart 與 image 一起退**：`helm rollback <release> <revision>`（回到 0.3.95 或更早的 revision）。第一個支援 overlay 的**已發布** image 是 **1.0.0**：tag `v1.0.0` 的原始碼裡，`pkgs/platform/config/config.go:331` 定義 `OverlayEnv = EnvPrefix + "_CONFIG_OVERLAY"`，`config.go:353` 的 `refuseSecretsInBase` 在 base 檔含 secret key 時拒絕，`secrets.go:324` 的 `mergeOverlay` 讀 overlay；`apps/migrate/main.go:79` 的錯誤訊息也提到 `APP_CONFIG_OVERLAY`。1.0.0 以前的 image（含 chart 0.3.95 的 appVersion 0.73.1）不認得 overlay，不要搭 chart 0.4.0。

**chart 0.3.96 + image 1.0.0 已經是 main 的狀態**（0.3.96 的 `appVersion` 是 1.0.0，secret 仍走 `<fullname>-env` 的 `envFrom`）。kind 實跑，從 GHCR 拉 `rpc`／`worker`／`migrate` 1.0.0：

- 0.3.96 + 1.0.0（`secrets.postgresUrl`／`redisUrl`）：rpc、worker Ready，log 為 `server listening`／`worker started`、`version: 1.0.0`。1.0.0 接受舊 chart 的環境變數路徑（`APP_POSTGRES_URL`／`APP_REDIS_URL`）。
- 舊 chart 的 ConfigMap 不含 secret key：預設的 `config:` 裡沒有 `postgres.url`、`redis.url`、`auth.api_keys`、`auth.jwt.hs256_secret`，`helm template` 的 `config.yaml` 也沒有 anchor、alias、merge key（`toYaml` 的輸出）。**但**自己在 values 的 `config:` 底下寫 `postgres.url` 等 secret key 的人，升到 1.0.0 會被 loader 拒絕啟動（`refuseSecretsInBase`），要改放 `secrets.*`（舊 chart）或 overlay（0.4.0）。
- 0.3.96 + 1.0.0 → 0.4.0 + 1.0.0（`serviceAccount.name` 用另一個名字、overlay 用 Secret volume）：`helm upgrade --wait` 成功，migrate hook 以 1.0.0 的 `migrate` image 跑完，rpc、worker 以新的 ServiceAccount 起來且 Ready，env 帶 `APP_CONFIG_OVERLAY`，`<fullname>-env` 被刪。
- 從上面的 0.4.0 `helm rollback` 回 0.3.96 的 revision：成功，`<fullname>-env` 與舊 ServiceAccount 重新出現，Pod Ready。
- 用 `serviceAccount.name` 指到舊 chart 建的同名 ServiceAccount（`x-monorepo`）升級：render 階段就被 guard 擋下（上面的 `lookup`）。

(c) **回到舊 chart 需要重新有 `secrets.*` 或 `existingSecret`**。用 `helm rollback` 時 Helm 以該 revision 存下來的 values 重新 render（kind 實跑：升到 0.4.0 後 `helm rollback <release> 1`，`<fullname>-env` Secret 與舊的 ServiceAccount 都重新出現，Pod 正常）；不是用 `helm rollback`、而是 `helm upgrade` 裝舊 chart 的話，要自己再給 `secrets.*` 或 `existingSecret`。

## DB 連線池容量（`postgres.max_open_conns`）

每個 process（rpc、worker、`worker prune|poison` 這些 CLI、migrate Job）自己開一個池，上限是 `postgres.max_open_conns`（預設 25）。Postgres 那頭看到的是全部加起來：

```
總連線數 ≈ Σ（各 Deployment 的 replica 數 × max_open_conns）+ 同時在跑的 CronJob / migrate Job × max_open_conns
        < max_connections − superuser_reserved_connections（預設 100 − 3）
```

預設 chart 是 rpc 2、worker 1、prune CronJob 1：

- 平常（只有 rpc + worker）：3 × 25 = 75。
- prune CronJob 在跑時：4 × 25 = **100**，還沒算 migrate Job（upgrade 時）和 rolling update 的 surge pod，已經超過 Postgres 預設 `max_connections=100` 扣掉 reserved 後的約 97 條。
- rpc HPA 開到 10、KEDA 把 worker 撐到 6：16 × 25 = 400。

這是**每個 process 都用滿上限**的最壞情況，實際不一定會到（要看負載），但**預設組態不能保證在 `max_connections=100` 的 Postgres 上最壞情況不出事**。所以上線前必須依實際 replica 數（用 `maxReplicas`）往回推，不要直接信預設值：

1. 決定 Postgres 的 `max_connections`（或前面放 pgbouncer，transaction pooling）。
2. 用「最大 replica 數」帶進公式（`rpc.autoscaling.maxReplicas`、`worker.autoscaling.maxReplicas`，不是 `replicaCount`），反推每個 pod 的 `max_open_conns`。
3. rpc 與 worker 的需求不同，分開設：`config.postgres.max_open_conns` 是共用預設，worker 用 `worker.extraEnv`（`APP_POSTGRES_MAX_OPEN_CONNS`）覆蓋。

**worker 有下限**：每個 subscriber 從領到訊息到 ack 都佔著一條交易連線（watermill-sql 在那條交易裡 `FOR UPDATE` 住 cursor），handler 的 use case 又要另一條。池子小於 `2 × subscriber 數 + 1`（例如 5 個 subscriber = 11）時，所有 subscriber 同時忙就會彼此卡死，handler 一個個撞 `worker.handler_timeout`、訊息進 poison。所以 worker 啟動時直接拒絕低於這個值的設定（`0` = 不設上限除外）。新增 BC 或 handler 時下限跟著變；目前沒有 BC 有 consumer，所以沒有 subscriber。

**rpc 沒有死鎖的下限，代價是延遲**：池子滿了請求排隊等連線（受 `http.timeout` 約束，這條沒實測）。


`max_idle_conns` 小於實際併發時，多出的連線每次用完就關、下次重連；看到 `pg_stat_activity` 的連線一直在重建就把它調到接近 `max_open_conns`。

**搭配 KEDA / HPA**：replica 數是動態的，所以公式用 `maxReplicas`。縮容時 pod 的池子隨 pod 關閉（SIGTERM 時 `NewDB` 的 cleanup 關池子）；`conn_max_idle_time`（5m）讓尖峰過後多開的連線自己回收，`conn_max_lifetime`（30m）讓 failover / DNS 變動後池子換到新的 backend。
