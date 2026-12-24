# Config

<sub>← [README](../README.md)</sub>

## Config（viper）

`platform/config.Load()` 的來源由低到高：defaults → base YAML（`APP_CONFIG`）→ overlay YAML（`APP_CONFIG_OVERLAY`）→ `APP_*` 環境變數。
base 找 `$APP_CONFIG`（指定就必須存在），否則依序找 `./configs/config.yaml`、`./config.yaml`，都沒有也沒關係。
overlay 只在環境變數 `APP_CONFIG_OVERLAY` 有值時讀（只看這個 env，不看 base 檔裡叫 `config_overlay` 的 key）：值是**一個**檔案路徑（不支援清單），必須存在且能解析，否則拒絕啟動；空值等於沒設。
每個 key 都有 default，所以只靠環境變數就能跑。

### Secret key 與 overlay

一般設定與 secret 由 loader 強制分開：

- **secret key 只定義一次**：`AppConfig` 欄位上的 `secret:"true"` struct tag；loader 從 struct 推出集合（`config.SecretKeys()`），沒有另外維護的清單。
  目前是 `postgres.url`、`redis.url`、`auth.api_keys`、`auth.jwt.hs256_secret`。`auth.jwt.public_key` 是公開資料，不是 secret key。
- **base 檔不得出現 secret key**：把檔案對著 schema 走一遍，只要 secret key 的路徑上有節點就拒絕，不看值也不看形狀：字串、空字串、`null`、空 mapping、非空 mapping、清單都算；大小寫變體（`Postgres: {Url: …}`）與扁平寫法（`"postgres.url": …`）視為同一個節點。
  這個判斷只看檔案本身，在 env 合併之前完成，所以 env 帶了合法值也救不了這種 base。`APP_CONFIG` 指定的檔與自動找到的 `./configs/config.yaml`、`./config.yaml` 都算 base。錯誤訊息點名 key 與檔案，並指向 overlay。
- **overlay 只准 secret key，而且值必須是單一值**：非 secret 的已知 key（例如 `http.addr`）、打錯或不存在的 key（例如 `postgres.uri`）都拒絕啟動；secret key 的值是 `null`、mapping 或清單也拒絕（同樣在 env 合併之前、只看檔案）。
  同一個 key（正規化後相同的 schema 路徑）在 overlay 裡被寫超過一次也拒絕：巢狀與扁平並用（`redis: {url: …}` 加 `"redis.url": …`）、大小寫變體、同一個 section 寫兩次、扁平 key 穿過另一個也有寫的 section，即使每次的值都是合法的單一值。判定只看每個路徑出現的次數，與檔案內容被走訪的順序無關，錯誤訊息只寫 schema 路徑。
  空檔視為沒有 secret；只留 `postgres:` 這種 null 區塊不算空，會被拒絕。base 對一般 key 的寬鬆不變（未知 key 照舊被忽略），但 base 和 overlay 一樣只接受單純 YAML（下一條）。
- **base 與 overlay 都只接受單純 YAML，白名單如下**：只有一個 document（空檔與只有註解的檔照舊視為空；開頭一個 `---` 的單一 document 可以；結尾多一個 `---` 就是第二個 document）；節點只能是 mapping、list、scalar；沒有 anchor；原文裡沒有寫任何 tag（`!x`、`!!str`、`!!binary` 一律不行）；解析後的型別只能是 map、seq、str、int、float、bool、null、timestamp。這個檢查對 yaml.Node 樹做、在解碼之前、在走訪 key 之前，base 與 overlay 共用同一個函式。原因：parser 套用 merge 與 alias、只讀第一個 document、把 `!!binary` 的 key 解成它編碼的字串，之後看到的已經不是檔案寫的內容。alias 與 merge key（`<<`）不在白名單內，所以同樣被拒；加引號的 `"<<"` 是一般字串 key。錯誤只寫固定類別（「uses YAML beyond plain mappings, lists and scalars」「holds more than one YAML document」）與檔案路徑，不印 tag 或 anchor 的名稱。兩個只是寫法不同的 key（例如 `"\x72edis"` 與 `redis`）會被 YAML parser 判為重複 key 而整個檔案被拒：base 由 viper 的讀檔步驟拒絕，錯誤照 base 讀檔錯誤的既有格式（那是 parser 的原訊息，會帶重複的 key 名稱；base 的讀檔錯誤維持原樣，見上）；overlay 由 scanFile 拒絕，只寫固定類別「not a YAML document」加檔案路徑。
- **env 不變**：`APP_*` 仍是最高優先，secret key 也可以只靠 env 帶入（沒設 `APP_CONFIG_OVERLAY` 的部署與測試照舊）。
- **判斷「key 在不在」用各檔獨立解析**（不含 defaults、env、其他檔，直接對 schema 走訪）：secret key 都有 default，合併後的 key 集合一定列出它們，而且 env 能蓋掉形狀不對的節點。
- **錯誤不帶檔案裡的字串**：overlay 的讀檔、YAML、形狀錯誤，以及合併後共用的 decode 錯誤，只由 schema 常數（已知的 key 路徑）、形狀類別與數量組成；檔案裡出現的名稱（包括 secret 欄位底下不合法 mapping 的 key）不認得就只報「N 個不認得的 key」與它所在的 schema 路徑，不印名稱。parser 與 decoder 的原始訊息不轉出。base 檔本身的讀檔與 YAML 解析錯誤維持原樣。
- **只在啟動時讀一次**：沒有 hot reload，secret 輪替後重啟 process 才生效。讀檔會 follow symlink（Secrets Store CSI 的 `..data` 結構）。
  base 與 overlay 各自只開檔一次，檢查與載入用的是同一份 bytes：啟動期間檔案被換掉，被檢查的就是被載入的那一份，不會出現「檢查看到 A、載入用 B」。
- **不相容**：base 檔含 secret key 的部署（本機舊的 `local.yaml`、不經 chart 的部署）升級後會被拒絕；把那些 key 搬到 overlay，或改用 env。base 檔用了白名單以外的 YAML 語法（anchor、alias、merge key、原文寫出的 tag、多個 document）的部署（repo 內的範本與 chart 產生的 ConfigMap 都沒有）升級後也會被拒絕；改寫成單一 document、不用這些語法。

`configs/` 裡：

| 檔案 | 用途 |
|---|---|
| `config.example.yaml` | 有 commit 的範本，內容就是本機開發 profile（text log、`/api/docs` 開），不含任何 secret key |
| `secrets.example.yaml` | 有 commit 的 overlay 範本：只有 secret key（`postgres.url`、`redis.url` 指向 compose；`auth.*` 是註解） |
| `local.yaml` | gitignored。`task config` 第一次從 `config.example.yaml` 複製過來，`task run` / `task worker` / `task poison` / `task prune` / `task migrate` 透過 `APP_CONFIG` 載入；隨意改（但不能放 secret key） |
| `local.secrets.yaml` | gitignored。`task config` 第一次從 `secrets.example.yaml` 複製過來，上面這些 task 透過 `APP_CONFIG_OVERLAY` 載入 |
| 其他 | `configs/*` 全部 gitignored；`task run CONFIG=<file> CONFIG_OVERLAY=<file>` 可指定別的檔 |

> 注意：env 不能把 key 清成空字串（viper 忽略空 env），所以要「不接 DB」請把 `local.secrets.yaml` 的整個 `postgres:` 區塊刪掉（只刪 `url` 那行會留下 null 的 `postgres:`，overlay 會拒絕），不要 `APP_POSTGRES_URL=`。

| YAML key | 環境變數 | 預設 | 說明 |
|---|---|---|---|
| `http.addr` | `APP_HTTP_ADDR` | `:8080` | |
| `http.docs` | `APP_HTTP_DOCS` | `false` | 掛 `/api/docs`、`/api/openapi/<bc>.yaml`（`task run` 會開） |
| `http.shutdown_delay` | `APP_HTTP_SHUTDOWN_DELAY` | `0s` | SIGTERM 後 `/api/readyz` 先回 503、其他照常服務這麼久，讓 LB 先把流量移走再關 listener；k8s 下設 ≥ 一個 readiness probe period |
| `http.timeout` | `APP_HTTP_TIMEOUT` | `10s` | 單一 RPC 的 server-side deadline（timeout interceptor）：usecase 的 context 到期、client 收 `DEADLINE_EXCEEDED` + `x-error-code: request.timeout`；`0` = 不限（不掛這個 interceptor）。大於 `0` 時，client 自己帶的 `Connect-Timeout-Ms` 較短就以它為準；走不到這個 interceptor 的請求不適用，見 [error-codes.md](error-codes.md) |
| `http.rate_limit.rps` / `.burst` / `.by` | `APP_HTTP_RATE_LIMIT_RPS` … | `0` / `0` / `global` | token bucket（rate limit interceptor，在 auth 之外）：`rps` 0 = 關；`burst` 0 = rps 無條件進位；`by: global` 全 server 一桶、`peer` 每個 client IP 一桶（連線的 peer address；proxy 沒保留來源時等於大家同一桶）。超過 → `RESOURCE_EXHAUSTED` + `x-error-code: request.rate_limited` + `Retry-After`（秒） |
| `http.shutdown_timeout` | `APP_HTTP_SHUTDOWN_TIMEOUT` | `15s` | listener 關掉後 in-flight request 的完成上限，超過就切斷、`Run` 回 error。`terminationGracePeriodSeconds` 要 > delay + timeout |
| `log.level` / `log.format` | `APP_LOG_LEVEL` / `APP_LOG_FORMAT` | `info` / `json` | |
| `auth.mode` | `APP_AUTH_MODE` | `off` | `off` 不掛 auth interceptor。公開方法不檢查 credential；非公開方法上：`optional` 有帶 credential 才驗（沒帶 = anonymous，帶了驗不過一樣是錯），`required` 由 auth interceptor 對沒有合法 credential 的呼叫回 `UNAUTHENTICATED`。開著但沒有任何憑證來源（`api_keys`、`jwt`、`oidc` 都空，也沒有接 `server.CredentialResolver`）→ 啟動被拒絕（`auth: mode is on but neither api_keys, jwt nor oidc is configured`）；template 的 rpc 沒有接 resolver，所以等於 `api_keys` 或 `jwt` 至少要有一個。憑證的優先序與 resolver 擴充點見 [auth.md](auth.md) |
| `auth.api_keys`（secret key） | `APP_AUTH_API_KEYS` | 空 | `name=key[:role\|role],name=key`（key ≥ 16 字元），對 `X-API-Key` header；principal 的 subject = name、roles = 冒號後的清單。一個字串，所以 env 帶得動。這是 static 那組：有接 `server.CredentialResolver` 的衍生專案，對不上時 interceptor 再問它；template 的 rpc 沒有接 |
| `auth.admin_role` | `APP_AUTH_ADMIN_ROLE` | `admin` | 持有 `platform.admin` 權限的 role（`admin.v1.AdminService` 的宣告用它）；`auth.mode: off` 時不檢查 |
| `auth.jwt.hs256_secret`（secret key）/ `auth.jwt.public_key` | `APP_AUTH_JWT_HS256_SECRET` / `APP_AUTH_JWT_PUBLIC_KEY` | 空 | 二選一：HS256 secret（≥ 32 bytes）或 PEM public key（RSA / EC / Ed25519，演算法家族釘死在 key 型別上）。對 `Authorization: Bearer <jwt>`，`exp` 與 `sub` 必填 |
| `auth.jwt.issuer` / `auth.jwt.audience` | `APP_AUTH_JWT_ISSUER` / `APP_AUTH_JWT_AUDIENCE` | 空 | 設了就檢查 `iss` / `aud` |
| `auth.oidc.enabled` | `APP_AUTH_OIDC_ENABLED` | `false` | 外部 OIDC token verifier（`pkgs/platform/oidc`）。關著時不做 OIDC 語意驗證（`issuers` 等）、不建 verifier；設定檔仍會被解碼，`auth.oidc.issuers` 的型別不對一樣載入失敗。**template 的 rpc 沒有接 `server.ExternalIdentityResolver`，`true` 起不來**（`auth.mode: off` 也一樣）：設定本身有效時，拒絕來自 `apps/rpc` 的 `NewOIDCAuth`，訊息指向該 interface 與 `apps/rpc/wire.go`；先不通過的檢查先報，順序見 [auth.md](auth.md#啟動檢查的順序)。開著時 `issuers` 至少一筆；`auth.jwt` 也有設（`hs256_secret` / `public_key`）時，`auth.jwt.issuer` 必須非空且不等於任何 OIDC issuer（否則載入設定時失敗）。接上 resolver 後，auth interceptor 把 Bearer 交給 verifier、再用 `(iss, sub)` 交給 `server.ExternalIdentityResolver` 組 principal；`iss` 不是任何 OIDC issuer 的 token 才走 `auth.jwt`（沒設 `auth.jwt` 就拒絕）；`iss` 屬於某個 OIDC issuer 而驗證失敗的 token，以及解析不成 JWT 的 Bearer，是終局拒絕，不再試 `auth.jwt`；有 `X-API-Key` 時只看 API key。接上 resolver 之後，`auth.oidc` 單獨開著（沒有 `api_keys` / `auth.jwt`）也是合法的 auth 設定。rpc 啟動時不等 IdP（key 在背景預熱，抓不到不是致命錯誤） |
| `auth.oidc.issuers[]` | 只能走設定檔（list） | 空 | 每個 issuer 一筆：`issuer`（要和 token 的 `iss` 完全相同，含尾端斜線；discovery 在 `<issuer>/.well-known/openid-configuration`）、`audience`（我們的 client id，token 的 `aud` 必須包含它）、`mapping`（`bound`（預設，fail-closed）\| `auto_provision`，platform 只驗它是這兩個值之一、不讀它，由你接上的 resolver 實作使用）、`allow_insecure_issuer`（預設 `false`）。`issuer` 必須是 https；http 只在 host 是 loopback 字面值（`localhost`、`127.0.0.0/8`、`::1`）或該筆 `allow_insecure_issuer: true`（只給開發）時放行，判斷看寫出來的 host，不看解析結果；不得帶 query / fragment；`issuer` 不得重複。discovery 的 `jwks_uri` 套同一條 http/https 規則，沒有 `jwks_url` override。驗簽：只收 RS256 / ES256 / EdDSA 且要與 JWK 型別一致（RS256 的 RSA key 至少 2048 bits；`use` 是 `enc` 的 JWK 不用來驗簽）；token header 必須有 `kid`；`exp`、`sub`、`iat` 必填；`exp` / `nbf` 容忍 60 秒，`iat` 在未來時也只容忍 60 秒。JWKS 固定每 1 小時刷新（不看 `Cache-Control`；解析與刷新用 `MicahParks/keyfunc`）；未知 `kid` 立即重抓但每個 issuer 每 30 秒最多一次（限速中直接拒絕）；重抓失敗沿用舊 key，從最後一次成功起最多 24 小時；啟動時抓不到不是致命錯誤。metrics：`auth_jwks_fetch_total{issuer,result}`、`auth_jwks_age_seconds{issuer}`，alert `x-monorepo-auth-jwks-stale`（超過 2 小時沒成功）。repo 沒有附開發用 IdP（Dex 已移除）；要本機驗 verifier 就自備 IdP，非 loopback 的 http issuer 需 `allow_insecure_issuer: true`。**Helm**：`config.auth.oidc.{enabled,issuers}` 原樣進 ConfigMap（chart 不含 IdP） |
| `auth.public` | `APP_AUTH_PUBLIC` | 已移除 | 設定檔或 env 還有它（空值也算）時 `config.Load` 拒絕啟動。公開方法改在 proto 宣告（[auth.md](auth.md) 的「授權宣告」） |
| `auth.resolver_timeout` | `APP_AUTH_RESOLVER_TIMEOUT` | `2s` | 一次 resolver 查詢（`server.CredentialResolver` 與 `server.ExternalIdentityResolver` 共用）的上限（template 的 rpc 沒有接 resolver，這個值只在接上之後有作用）。auth 在 `http.timeout` 之外，沒有它 DB 卡住會拖住所有帶 key 的 request 與 shutdown drain；到期 = 拒絕（`auth.invalid_credential`）。`0` = 不限 |
| `postgres.url`（secret key） | `APP_POSTGRES_URL` | 空 | 空 = in-memory；`apps/migrate` 必填 |
| `postgres.expect_target` | `APP_POSTGRES_EXPECT_TARGET` | 空 | `host:port`。有設時，`NewDB` 在連線前檢查 `postgres.url`：主連線與每個 fallback host 都必須是這個目標（含 `host=` 覆寫），不符就回錯誤、不連線；錯誤只帶這個 `host:port`，不帶 URL 的任何片段。空 = 不檢查（預設）。只檢查目標，不強制 TLS。也適用 `apps/migrate` 的 up／down／version（同一個 `postgres.Up/Down/Version`），同樣只 parse 一次 |
| `postgres.max_open_conns` | `APP_POSTGRES_MAX_OPEN_CONNS` | `25` | 這個 process 對 Postgres 最多開幾條連線（`sql.DB.SetMaxOpenConns`）；超過的查詢排隊等空的。`apps/rpc`、`apps/worker`、`worker` 子命令、`apps/migrate` 都經 `NewDB`，都吃這個。**`0` = 不設上限**（database/sql 的原預設，這裡是明確的 opt-out）；負值被拒。整個部署的總連線數 ≈ replica 數 × 這個值，必須小於 Postgres 的 `max_connections`（見 [operations.md](operations.md)）。`apps/worker` 另外在啟動時拒絕低於 `2 × subscriber 數 + 1` 的值（5 個 subscriber = 11）：每個 subscriber 從領到訊息到 ack 一直佔著一條交易連線，handler 的 use case 又要另一條，池子太小會全部卡在等連線、撞 `worker.handler_timeout` 後進 poison |
| `postgres.max_idle_conns` | `APP_POSTGRES_MAX_IDLE_CONNS` | `10` | 閒置時保留幾條連線（`SetMaxIdleConns`）；`0` = 用 database/sql 的預設（2）。`max_open_conns` 有設上限時，不得大於它 |
| `postgres.conn_max_lifetime` | `APP_POSTGRES_CONN_MAX_LIFETIME` | `30m` | 一條連線用多久後換掉（`SetConnMaxLifetime`），讓 failover、DNS / pgbouncer 變動後池子不會一直黏在舊 backend；`0` = 不換 |
| `postgres.conn_max_idle_time` | `APP_POSTGRES_CONN_MAX_IDLE_TIME` | `5m` | 閒置多久後關掉（`SetConnMaxIdleTime`），讓尖峰多開的連線還給 server；`0` = 不關 |
| `otel.endpoint` | `APP_OTEL_ENDPOINT` | 空 | OTLP/gRPC `host:port`；空 = telemetry 關 |
| `otel.insecure` | `APP_OTEL_INSECURE` | `false` | plaintext gRPC（本機 collector） |
| `otel.service_name` | `APP_OTEL_SERVICE_NAME` | 空 | `service.name`；空 = build info 的 main package path 最後一段（`rpc`、`worker`；末段是 `v2` 這類版本號就取前一段）。build info 沒有 path、path 是 `command-line-arguments`（`go run main.go` 這類以檔案清單 build）或只有版本號時，用執行檔名 |
| `worker.consumer_group` | `APP_WORKER_CONSUMER_GROUP` | `worker` | `apps/worker` 的 offset cursor 前綴，實際 group 是 `<值>.<bc>`（每個 BC 各自讀完整個 topic）；同名 replica 分工，新名字從哪開始看 `worker.start_from` |
| `worker.start_from` | `APP_WORKER_START_FROM` | `beginning` | **還沒有 cursor** 的 group 從哪開始：`beginning` 重播所有留存的訊息，`latest` 只收建立之後的。已有 cursor 的 group 不會被移動；redis 模式也套用到 forwarder 的 SQL group 與 stream group |
| — | `APP_CONFIG` | 空 | 指定 base config 檔路徑（Taskfile 的 `CONFIG` var 會設它） |
| — | `APP_CONFIG_OVERLAY` | 空 | 指定 overlay 檔路徑（一個檔，只准 secret key；Taskfile 的 `CONFIG_OVERLAY` var 會設它） |
| `redis.url`（secret key） | `APP_REDIS_URL` | 空 | 只在 `worker.broker: redis` 時連（啟動 ping）；預設 broker 下 worker 完全不碰它 |
| `worker.broker` | `APP_WORKER_BROKER` | `postgres` | `postgres` 直接讀 outbox 表；`redis` 由 worker 轉送進 Redis Streams 再讀 |
| `worker.handler_timeout` | `APP_WORKER_HANDLER_TIMEOUT` | `10s` | 單次 handler attempt 的 deadline（`http.timeout` 的 consumer 版）：usecase 的 context 到期、該次算 failed 照常 retry，用完後以 `handler timed out` 為 reason 進 poison；`0` = 不限。SIGTERM 時 in-flight handler 的上限是它和 drain 的 8s 取短 |
| `worker.poll_interval` | `APP_WORKER_POLL_INTERVAL` | `200ms` | 每個 Postgres subscriber 在查不到訊息後，隔多久再查一次 outbox 表（watermill-sql `PollInterval`）；必須 > 0。空輪詢之後才會等滿一個間隔，所以新事件在等待期間到達的額外延遲是 0 到約一個間隔（忙碌時下一次查詢不等）；它也是 DB 輪詢 QPS 的來源（`輪詢迴圈數 × replica 數 ÷ 間隔`；postgres broker 的迴圈數是 handler subscription 數，redis 模式是 forwarder 的 distinct topic 數，見 [operations.md](operations.md)）。只影響 `postgres` broker 與 redis 模式 forwarder 的 SQL 端；重送等待與查詢失敗的退避仍是 library 的 1s |
| — | `TEST_DATABASE_URL` | 未設 | 只給 integration test：設了就用該 DB，未設則 testcontainers 自起 |
| — | `TEST_REDIS_URL` | 未設 | 同上，給 worker E2E 的 redis 模式 |
| — | `X_TESTCTR_NAMESPACE` | `shared` | 只給 pgtest／redistest：container 的 label namespace，也是「下次啟動時回收孤兒」的範圍（只回收同 namespace、擁有者已不存在的）。預設全 repo 共用；只有測 `ctrreap` 本身的 harness 會設，一般不用碰 |
