# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

Protobuf-first Go monorepo：Clean Architecture + DDD（bounded context 優先）、`go.work` 多 module、
Connect 對外、Wire 組裝、Turborepo 前端（`web/`）。細節以 `README.md`（架構與程式碼規則）和 `docs/`（CI / release / 維運 / config / error codes / workflow）為準，這份只放「開工就要知道」的事。

## 常用指令

所有檢查的單一事實來源是 `Taskfile.yml`；hooks、lefthook、CI 都只是呼叫它。但「呼叫它」不等於「跑過」：`core.hooksPath` 指向別的目錄、而那裡沒有呼叫 lefthook 的同名 hook 時（有些 worktree 工具會這樣設），lefthook 不會被觸發。回報要分開寫，沒掛上就在 exact head 手動跑 `task gate-local`，寫「手動 gate 通過，hook 未執行」，不寫成 lefthook 通過；驗證與措辭見 `docs/ci.md`「本機 hook 證據」。

```bash
task tools                 # 固定版本工具鏈（buf / wire / golangci-lint / protoc-gen-*）→ ./bin，第一次必跑
task tidy                  # 每個 module go mod tidy + go work sync
task new-bc -- <name> [--events]   # 新增 BC：產生 pkgs/<name>、protos/<name>、migration 並在共用檔各加一筆，再 gen → tidy → wire（見 .claude/skills/new-bc）；task new-bc-check 在工作樹複本驗產生物（CI gen-freshness 也跑）
task gen wire              # protos → pkgs/<bc>/contract（pb + Connect + openapi.yaml）；DI → apps/*/wire_gen.go
task lint                  # buf lint + go vet + golangci-lint（分層 / BC 邊界是 archtest，跑在 `task test`）
task test                  # go test -race，每個 module
task gate-fast FILE=a.go   # gofmt + vet + golangci-lint --fast-only + archtest，只跑該檔所屬 module（秒級）
task gate-local            # gen freshness + buf lint + affected modules 的 go test -race（~1 min）
task gate-ci               # 與 CI 等價的全量檢查
task check-gen-fresh-all   # gen freshness 含 TS（= CI gen-freshness；需要網路）；check-gen-fresh 只含 Go / OpenAPI / Wire
task breaking              # proto 對 main 做 buf breaking
task compose-up            # 本機 Postgres :5432 + Redis :6379 + grafana/otel-lgtm（Grafana :13000、OTLP :4317）
task migrate -- up         # 跑每個 BC 的 migrations；service 啟動不會自己跑
task merge-ready -- <pr>   # merge 前必跑：PR 最新綠燈是不是對「現在的 main + 這個 head」跑的（列 main / merge / base / head SHA 與 check 數）；stale（main 已前進）exit 2，不可合；先 rebase 或更新 branch 取得新 head 與 merge ref，等 CI 跑完再重跑 merge-ready；不要用 `gh run rerun`（沿用舊 merge commit，等於重跑同一棵 stale tree）；head 一變就要重審
task release-snapshot      # goreleaser dry run → bin/dist（真的 release 由 main 上的 CI 綠燈自動觸發，不手動打 tag；沒改到會進 artifact 的檔案就被 gate 跳過，task release-gate 先看：列 releasable 檔 + 預測版號；每個 image（rpc／worker／migrate）與 checksums.txt 都由 cosign keyless 簽名、archive 另有 GitHub artifact attestation，發布後 verify job 跑 scripts/release-verify.sh 全驗一遍；snapshot 以 --skip=sign 跳過；CI 的 release-snapshot 另跑 scripts/rekor-v2-canary.sh——cosign 預設 signing config 出現非 v1 的 Rekor 就紅（#204 的 409 處理只適用 v1，見 #215），.github/workflows/rekor-canary.yml 每週再跑一次，紅了不要 rerun release）
task poison -- list        # 看有登記 schema 的 BC 的 poison 表；requeue <bc> <offset>…|all 送回原 topic、drop 刪掉（worker poison 子命令）
task prune -- --older-than 720h --dry-run   # 清舊的 outbox / inbox 列（worker prune；先 dry-run；NOTE 摘要落後的 group 與最老未讀年齡：held back by = 過了 retention、behind = 還沒，移除不會再跑的 group 先看 docs/operations.md）
# 所有讀設定檔的 task（run／worker／poison／prune／migrate）都在命令裡（Taskfile 的 `CONFIG_ENV`）`export APP_CONFIG=<CONFIG>; export APP_CONFIG_OVERLAY=<CONFIG_OVERLAY>`，環境裡已有的 `APP_CONFIG`／`APP_CONFIG_OVERLAY` 都不會蓋過；Task 的 `env:` 蓋不過 OS 環境（#358），不要再用 `env:` 設它們。`scripts/task-config-test.sh`（CI 的 build job）從真 `task` 入口驗證這一點，路徑含空白也要成立
task helm-check            # deployments/helm/x-monorepo：每個 ci/*.yaml profile 跑 helm lint + kubeconform + check.py（derived 數字：grace period、migrate hook 的 annotation、overlay 掛在每個 workload 並由 `APP_CONFIG_OVERLAY` 指到、prune args、ServiceMonitor / NetworkPolicy 的選擇器）
task helm-kind             # 真裝，本機全套：同一個 cluster 上跑 `helm-kind-core`（CI 的 `helm-kind` job 跑的就是它）；helm-kind-up 只跑一次；helm-kind-down 刪 cluster
task helm-kind-core        # kind cluster + deployments/helm/kind（拋棄式 Postgres / Redis）+ tree build 的 image（rpc／worker／migrate），install → smoke → upgrade → smoke；CI 的 `helm-kind` job
task helm-kind-down        # 刪 cluster。kind task（helm-kind-up／helm-kind／helm-kind-core／helm-kind-down）的目標在命令列指定：`CLUSTER=<名字>`（預設 x-monorepo）、`NS=<namespace>`（預設 x-monorepo）；只設在 OS 環境不算（這兩個是檔案層級的常數，環境蓋不過它），名字只收小寫字母、數字、`.`、`-`。**kubectl／helm／kind 一律不吃你的 current-context 或 `KUBECONFIG`**（這台機器的 `~/.kube/config` 預設可能指向正式環境）。保證來自隔離的環境，不是來自某個 gate 讀對了字：所有 kubectl／helm／kind 指令與 `kind/*.sh` 都經 `deployments/helm/kind/run.sh "<bin/kind/kubeconfig-CLUSTER>" <指令…>`（Taskfile 的 `{{.KIND_RUN}}`）。runner 做的事：`env -i` 清掉 caller 的環境、只放行具名的 env（沒有任何 KUBECONFIG 等價物；容器引擎的 `DOCKER_*`／`CONTAINER_*`／`XDG_*`、proxy、`KIND_EXPERIMENTAL_*`、幾個腳本旋鈕）；HOME 換成空的臨時目錄（沒有 `~/.kube`，結束就刪）；`KUBECONFIG`／`KIND_KUBECONFIG` 設成該 cluster 專屬的檔（`helm-kind-cluster` 用 `kind get kubeconfig --name <CLUSTER>` 寫出，只含那一個 cluster）；PATH 是 `deployments/helm/kind/shim` 加上各工具所在目錄；helm 的 config／cache／data 放在 `bin/kind/helm-<CLUSTER>/`（`helm repo add` 才跨指令留得住）；`BASH_ENV=lock.sh` 讓 `KUBECONFIG KIND_KUBECONFIG PATH HOME` 在 runner 底下每一層 bash 都是 readonly，腳本寫 `unset KUBECONFIG`、`read -r KUBECONFIG PATH <<<…`、`export HOME=…` 都被 shell 擋下（"readonly variable"），值不變。第二層：Taskfile 的 kubectl／helm／`kind create|delete|export` 仍各自帶 `--kubeconfig "{{.KIND_KUBECONFIG}}"`，shim 對腳本裡走 PATH 的 kubectl／helm 補同一個 flag。**直接手動跑 `kind/*.sh` 會被拒絕**（exit 2，指向 task 入口）：每支腳本開頭檢查 runner 留在臨時 HOME 的 `.kind-runner` 標記，且 `KIND_RUNNER_HOME` 等於 `$HOME`（#444）。要用另一個 cluster：`task helm-kind CLUSTER=probe NS=probe`。

**驗證**：只有 `run.sh` 的入口檢查（#435 之後把三層驗證縮成這一個）。每個經 `{{.KIND_RUN}}` 的 kubectl／helm／`kind/*.sh` 在動手前，若 `bin/kind/kubeconfig-<名字>` 已存在，就要求它與 `kind get kubeconfig --name <名字>` 現在回的內容一致（cluster 的 server 位址與 context 名稱）；不一致、讀不出來、或 kind 沒有那個 cluster，就印出原因並 exit 1（fail closed）。context 名稱可以任意取，所以比的是 server 位址，不是名稱。檔案還不存在時放行（kubectl 自己會失敗）；`kind` 子命令不檢查（它們以名稱對容器引擎動作，create／delete 只增減自己在該檔的條目）。不再有靜態掃描 Taskfile 的 gate、`task --dry` 來源矩陣或兩個真 kind cluster 的 CI job；驗證是一次性的：從 `run.sh` 入口對「server 指向別處的 alias kubeconfig」與「與 kind 回報一致的 kubeconfig」各跑一次（結果貼在引入這個檢查的 PR），日後改 `run.sh` 的人照同樣方式重跑。

**沒有被涵蓋的**（threat model）：(a) 腳本寫死 caller 真實的絕對路徑（例如 `/Users/<你>/.kube/config`）；(b) 用 `~user`、`getent passwd` 取得別的使用者 HOME 再去讀；(c) runner 底下的非 bash 子程序（`sh -c`、python、`env X=… cmd`）可以改自己的變數——`lock.sh` 只管 bash，靠 shim 補 flag；(d) `export -n` 能把變數從子程序環境拿掉（結果是子程序沒有 KUBECONFIG、HOME 又沒有 `.kube`，會失敗而不是連到別處）。這些要靠審查，不是 gate 能證明的。
task run                   # build 後以 configs/local.yaml（base）+ configs/local.secrets.yaml（overlay，secret key）跑 ./bin/rpc（Connect + gRPC + gRPC-Web 同 port；RPC 在 /api/<svc>/<Method> 與原生路徑都通，/api/docs 開）
```

跑單一測試：`go.work` 根目錄不是 module，`./...` 在那裡比不到任何東西，必須 `cd` 進 module：

```bash
cd apps/rpc && go test -race -run 'TestStartup_Refuses' .
cd pkgs/platform && go test -count=1 -run '^TestArchitecture$' .      # 只跑 archtest
cd apps/rpc && go test -count=1 -run '^TestAcceptance$' -v .            # BDD（zh-TW Gherkin，真 rpc＋每 scenario 一個 DB）；見 docs/acceptance.md
cd pkgs/platform && go test -race ./postgres/                         # integration test：testcontainers 自起 Postgres（需 Docker/Podman）
TEST_DATABASE_URL=postgres://app:app@localhost:5432/app?sslmode=disable \
  go test -race ./postgres/                                           # 或指定現成 DB（在 pkgs/platform 下）；設了連不上是 FAIL 不是 skip
```

自起的 container（pgtest／redistest）會被回收，不會留在機器上（#481）：正常結束由 `Terminate`；`SIGINT`／`SIGTERM` 由 `pgtest.Main`／`redistest.Main` 裝的 `ctrreap.OnSignal` 立刻回收並以 128+signal 結束（會對自己送 SIGTERM 測 graceful shutdown 的 package——`apps/worker`——不能用 `Main`，TestMain 是 `m.Run` + `pgtest.Terminate()`，沒有 layer 1，靠下一次啟動回收；新增這類測試時照辦）；
`go test -timeout`、panic、`SIGKILL` 留下的，由**下一次**任何用到 pgtest／redistest 的 test 啟動時清掉（`ctrreap.ReapBeforeStart`，每次 start 都掃：只動帶本 repo label、且擁有者 host+pid+啟動時間證明已不存在的 container）。
Podman 上 Ryuk 仍是停用的（`~/.testcontainers.properties`），這裡不改它；CI（Docker）的 Ryuk 照舊。細節與已知限制見 `pkgs/platform/ctrreap` 的 package doc。

前端：`web/` 是 Turborepo（pnpm）。`packages/proto` 是 connect-es client（`task gen-ts` 需要網路，產出到那裡；先過 `tools/stripvalidate` 拿掉 `buf.validate` options 與 `validate.proto`，只留 `Violations`）；`task web-typecheck` 對 web 套件跑 `tsc --noEmit`。

**新 clone / 新 worktree 第一件事**：`task tools`。`./bin` 是 gitignored，而 `task gen`（也被 `gate-local` 間接呼叫）會**先刪掉**
所有 `*.pb.go` / `*.connect.go` 再呼叫 `bin/protoc-gen-*`。所以 `gen`、`gen-openapi`、`wire`、`check-gen-fresh`、`check-gen-fresh-all`
的第一個動作是 `tools-check`（internal task）：它要用的工具有任何一個不存在或不可執行，就以 exit 1 結束並提示 `task tools`，
在那之前不刪、不寫任何檔（不會自動安裝：gate 不靠網路）。`scripts/gen-tools-test.sh`（CI gen-freshness job 的一個 step）從真入口驗這件事。
萬一仍遇到生成檔被刪光的 tree（例如工具跑到一半失敗），就 `git checkout -- pkgs` 還原，**不要**用 `git commit -a` 把刪除一起 commit 進去。
生成物（pb.go、connect.go、`wire_gen.go`、`contract/v1/openapi.yaml`）全部有 commit，gen-freshness 靠 `git diff` 比對它們。
**repo／worktree 路徑的限制**：只有 codegen（`gen`、`gen-openapi`、`wire`、`check-gen-fresh(-all)`）、`lint`、`breaking` 這幾個入口經 `scripts/gen-tools-test.sh` 驗證過，路徑含空白或 `"`、`'`、`$`、反引號時仍找得到工具（#505、#508）。
其他 task（`build`、kind／helm、`run` 類等）在路徑含空白或 shell 特殊字元時都沒有保證，例如含空白或 `"` 時 `task build` 會失敗（#509）。建議 repo／worktree 路徑只用 `[A-Za-z0-9._/-]`。

## Hook harness（會擋你的東西）

`.claude/settings.json` 掛了兩個 hook，exit 2 時 stderr 會回到 agent：

- **PostToolUse（Edit / Write）**：對 `.go / .proto / go.mod / go.work / buf*.yaml` 跑 `task gate-fast`。
  用 Bash（sed、heredoc）改檔**不會**觸發，改完請手動 `task gate-fast FILE=<path>`。
- **Stop**：跑 `task gate-local`，失敗就不讓你宣告完成。gen-freshness 是和 HEAD 比 diff，
  改了 proto 或 wire provider 後要 `task gen wire` 並把產物一起 commit。

CI（`.github/workflows/ci.yml`）另外有 `work-sync`（go.mod 不得漂移，加依賴後 `task tidy`；Taskfile 的 `MODULES` 由 go.work 的 `use` 導出，新增 module 只加 `use`；`scripts/modules.jq` 是路徑唯一的規則——只收 `[A-Za-z0-9._/-]`、空的 `use` 清單也不行，每個 task 都會失敗；`scripts/check-modules.sh` 在 CI 跑同一份）、
`cover-gate`（所有 `*/domain/*` package 必須 100% 覆蓋；`go.work` 沒有 BC 時不檢查）。PR 上的 job 只在輸入有變時跑（`scripts/ci-changes.sh` 決定；push 到 main 時 `ci.yml` 的 `classify` 步驟證明這次不會發版才照同樣規則跑，其他情況全跑，見 `docs/ci.md`），所以一支 PR 沒跑 helm-kind / release-snapshot 是正常的，不是壞掉；改 `scripts/ci-changes.sh` 的對照表要一起改 `scripts/test.sh`（`task scripts-test`）。

## 架構：誰依賴誰

```
pkgs/kernel      shared kernel：Money VO、kernel.Error{Kind, Code}。零依賴
pkgs/platform    技術共用：contextx、config、server（gin + Connect）、usecasex、otel、postgres、archtest；
                 admin（admin.v1.AdminService：poison 操作 + Prune RPC，與 worker 的 CLI 同一組 eventbus 函式；contract 在 protos/admin，不屬於任何 BC）
pkgs/<bc>        一個 bounded context = 完整六角形（目前沒有 BC；`task new-bc` 產生；有 event 的版本〔consumer／events adapter／outbox／inbox／poison〕用 `--events`，完整範例在 https://github.com/blackhorseya/x-monorepo-reference）：
                 auth 的擴充點在 platform，不在 BC：`server.CredentialResolver`（auth interceptor 對 `X-API-Key` 先查 config `auth.api_keys` 再問它；template 的 rpc 沒有接）與 `server.ExternalIdentityResolver`（`auth.oidc.enabled` 時，驗過的 `(iss, sub)` 解成 principal；template 的 rpc 沒有接，所以 `auth.oidc.enabled` 會在啟動時被拒絕）。要用就在 `apps/rpc` 的 wire 換掉 `NoCredentialResolver` / `NoExternalIdentityResolver`（契約見 [`docs/auth.md`](docs/auth.md)）
  provider.go      wire.ProviderSet，對外唯一出口；usecase 在這裡被 decorate() / decorateTx() 包起來
  contract/v1/     buf 生成的 wire format（pb + Connect + openapi.yaml），只有 adapters / apps 可 import
  domain/<agg>/    aggregate、VO、Repository interface、domain errors（手寫，不是 proto）
  application/     dto（手寫 application 邊界）、usecase（orchestration）、port、mapper
  infra/           driven：memory / postgres（gorm row model + embed migrations）/ system（clock、id）
  adapters/        driving：rpc（Connect handler，pb ↔ dto）、consumer（broker handler，有 event 的 BC 才有）
apps/rpc         composition root：main + wire.go，無業務、無 mapping；沒有任何下游呼叫，不需要 upstream 就能啟動；`rpc` 只有 `--version`／`-v` 一個參數
apps/worker      事件 consumer：每個 BC 的 Subscriptions 掛同一個 Watermill router，各 BC 自己的 consumer group / poison；
                 worker.broker=redis 時自己當 forwarder 把 outbox 表轉進 Redis Streams 再讀（outbox 仍是寫入路徑）；
                 `worker poison list|show|requeue|drop` 操作有登記 schema 的 BC 的 poison 表（requeue = 重新 insert 回原 topic 的 outbox 表）；
                 `worker prune --older-than <d>` 是 outbox / inbox 的 retention（poison 表不清）；
                 有 DB 時 `eventbus.Lag` 另報每張 outbox 表 / inbox 的大小與最老一列年齡（`eventbus_outbox_*` / `eventbus_inbox_*`），alert 看最老列與被 cursor 扣住列的年齡
apps/migrate     收集各 BC 的 Migration()，唯一能 import infra 的 app
deployments/helm Helm chart：rpc / worker Deployment、migrate pre-install/pre-upgrade hook Job、prune CronJob、
                 選配 rpc ServiceMonitor 與 ingress-only NetworkPolicy（`ingressFrom` 空 = 任何來源）；terminationGracePeriodSeconds
                 從 rpc.shutdown / worker 的 drain 算出來（改 shutdown 行為要一起改 values 註解與 check.py）；CI 的 helm-kind job 在 kind 真裝 + smoke
```

**archtest（`pkgs/platform/archtest/imports.go`）強制的 import 方向**，每條規則跑在「被判斷的檔案所在的 module」的 `arch_test.go`（BC 的 `archtest.Run`、`pkgs/platform` 的測試［含 `pkgs/kernel`］、每個 app 的 `archtest.RunImports`）。BC 是 `pkgs/*` 去掉 kernel、platform，不用逐 BC 列規則；新增 app 要自己加 `arch_test.go`，否則沒有 import 規則檢查它。「任何 BC 的 domain / application / infra 不 import 其他 BC 的 contract」目前沒有規則（`bc-isolation` 只擋其他 BC 的 domain / application / infra / adapters），靠 review：

| 套件 | 可以 import | 不可以 |
|---|---|---|
| domain | kernel | 其他全部 |
| application | domain、kernel、`platform/{contextx,usecasex}` | infra / adapters / contract |
| infra | domain、application/port、platform | adapters / contract |
| adapters | application、contract、platform、其他 BC 的 `contract/` | 其他 BC 的 domain / application / infra / adapters |
| kernel、platform | 標準庫、第三方 | 任何 BC |
| apps/* | 各 BC 的 `provider.go`、platform | usecase（只透過 wire）、infra |
| 任何 BC 的 domain / application / infra | — | 其他 BC 的任何東西（走 port 或 event） |

**archtest（`pkgs/platform/archtest`，每個 BC 的 `arch_test.go`）強制的 DDD 形狀**：domain struct 欄位 private、
無 `Set` + 大寫開頭的方法（`SetName`；`SettlementID`、`Setup` 不算）、每個 struct 有 constructor（`*Params` 除外）、不呼叫 `time.Now()`、不 log；`*Repository` interface
只能在 domain；usecase 只有 `Execute(c, in) (out, error)` 一個公開方法；dto 無方法、不 import domain / proto；
port 只有 interface；adapter 持有 `usecasex.UseCase[I,O]`，不持有 `*usecase.X`。

幾個容易踩的設計點：

- **contract ≠ dto**：contract 是生成的 wire format，dto 是手寫的 application 邊界，只放 usecase 需要的欄位；
  同一個 usecase 被 rpc 和 consumer 共用時 dto 是共同語言。不要照 pb 抄 dto。
- **decorator 只在 `provider.go` 加**：`decorate()` = metrics + logging，給讀取；`decorateTx()` 再多 `usecasex.Transactional` + 最內層的 `usecasex.Idempotent`（consumer inbox：
  `<bc>.inbox` 表記 message id，重送在 usecase 之前以 `message.duplicate` drop；rpc path 沒 message id、沒 DB 時 inbox 是 nil，都是 pass-through），給寫入。
  rpc 與 consumer 自動都有。**usecase 不自己開 transaction**，也不持有 `port.Transactor`；直接用收到的 `c` 呼叫 repo / publisher，
  它們從 context 拿到 tx。
- **Domain error** 用 `kernel.NewError(kind, code, msg)`；`server.ToConnectError` 依 `Kind` 映射 Connect code，
  `Code` 放 `x-error-code` header。consumer 把 domain error 視為 drop（不重試），infra error 才 retry——所以「業務上的失敗結果」
  要做成 aggregate 狀態 + event，不能做成 error；反過來 optimistic-lock 的 `account.ErrStale` 等刻意不是 `kernel.Error`：
  它們 wrap `kernel.ErrConcurrentUpdate`，consumer 會 retry，rpc 回 `Aborted`（`x-error-code: concurrent_update`），metrics 記 `kind=aborted`。
- **Optimistic lock**：aggregate 帶 `version`，`Save` 比對後 +1。存完後記憶體中的 aggregate 版本**不會**前進，要再存一次請先 reload。
- **Validation**：request 形狀由 protovalidate interceptor 擋（`x-error-code: request.validation_failed` + `Violations` detail），
  consumer path 沒有它，所以 domain 的檢查不能拿掉。
- **Auth 與授權**：`auth.mode` 預設 `off`（`task run` 沒帶 credential）；開了之後 `server.NewAuthInterceptor`（公開方法不檢查 credential）
  把 `X-API-Key`（config `auth.api_keys` 先、再問 `server.CredentialResolver`〔template 的 rpc 沒有接〕；resolver 失敗是拒絕不是放行）/ `Authorization: Bearer <jwt>` 解析成 `contextx.Principal` 放進 context（resolver 管的 key：`Subject` 是 account id、`CredentialID` 是 key id），usecase 用 `contextx.PrincipalFrom(c)` 讀，
  consumer path 永遠是 anonymous。`rpc` access line 的 `auth` / `sub` 與 span 的 `enduser.id` 由 auth interceptor 透過 logging interceptor 留在 context 的 slot 回報（`recordAuth`），不要把 principal 塞進 metrics label——它記的 `auth_decisions_total{result, method}` 只有 ok / public / anonymous / missing / invalid × api_key / jwt / none（Grafana 的 Auth row 與 `rpc-auth` alert 讀它；OIDC 的 `method` 仍是 `jwt`，未綁定但 `AllowsUnbound` 放行的 procedure 記 `ok`，未綁定被擋記 `invalid`，不加新值）。誰可以呼叫哪個方法寫在 proto 的 `(common.v1.authz)`（公開，或「種類＋權限」條件），`auth.mode` 不是 `off` 時由 authorization interceptor 執行，handler 不檢查；任一掛上的方法沒有合法宣告，server 起不來（不看 `auth.mode`）。資料層規則（只能讀自己的）寫在 usecase。種類與權限的登記見 [`docs/auth.md`](docs/auth.md) 的「授權宣告」。
  Interceptor chain 由外而內：`tracing, dropHeadersOnError, meta, logging, [rate limit], [auth, authz], [timeout], validate, refuseExpired`——rate limit 在 auth 之外（洪水先擋再驗簽章）、
  timeout 在 auth 之內（deadline 算 validate + usecase）；`http.timeout` 到期的失敗一律 `DEADLINE_EXCEEDED` + `request.timeout`，超過 `http.rate_limit` 是 `RESOURCE_EXHAUSTED` + `request.rate_limited` + `Retry-After`。
  本項說的 interceptor 行為是它執行到時的結果；在那之前就結束的請求見 [`docs/error-codes.md`](docs/error-codes.md)。
  `refuseExpired` 在最內層：context 在進 handler 前已逾時或取消就不執行 use case（v1 的 generated unary wrapper 做這件事，v2 的 generated handler 不做）。
  interceptor 是 connect-go v2 的 `connect.ServerInterceptor`，套用到每一種 RPC 型別，錯誤的 metadata 用 `server.WithMeta` 掛在 error 上（`pkgs/platform/server/errmeta.go`）。
  目前 protos 沒有 streaming RPC；哪天加了，tracing / meta / logging 每個呼叫各一次（一個 span、一行 access line），rate limit 每個呼叫扣一個 token，
  auth 只在呼叫開始時看一次 request header、整條 stream 共用，timeout 的 deadline 蓋住整條 stream（長連線的 stream 會在 `http.timeout` 被切），
  validate 對 handler 每次 `Receive` 到的訊息各驗一次，`refuseExpired` 只在呼叫開始時查一次。
- **Graceful shutdown 是有測試保護的行為**：rpc 收到 SIGTERM 先把 `/api/readyz` 翻 503 再服務 `http.shutdown_delay`（預設 0），然後關 listener、
  in-flight request 有 `http.shutdown_timeout`；worker 的 `eventbus.Register` 把 subscriber 包進 `eventbus.Draining`，正在跑的 handler 跑完 + ack 才結束
  （上限 8s）。每次 handler attempt 另有 `worker.handler_timeout`（預設 10s，0 = 不限）：到期的 attempt 照常 retry，用完進 poison。改 `Server.Serve` / `Draining` 請一起跑 `platform/server` 與 `platform/eventbus` 的 shutdown tests。
- **Response meta 走 header**（`X-Request-Id`、`X-Trace-Id`、`traceparent`），不包進 proto message；進到 interceptor chain 的請求才有（[`docs/error-codes.md`](docs/error-codes.md)）。
- **Persistence**：每個 BC 一個 Postgres schema（版本表 `<bc>.schema_migrations`）；SQL 放
  `pkgs/<bc>/infra/postgres/migrations/NNNN_name.{up,down}.sql` 由 BC embed（go.work 下 embed 不能跨 module）。
  `postgres.url` 空 → `*gorm.DB` 為 nil → 各 BC 的 `Provide*Repository` 改用 in-memory，所以 `task run` 與 E2E test 不需要 DB。
- **`wire.go` 是 AppConfig → component config 的唯一 mapping 點**。

## Config

`platform/config.Load()`：defaults → base YAML（`$APP_CONFIG`，否則 `./configs/config.yaml`）→ overlay YAML（`$APP_CONFIG_OVERLAY`，一個檔）→ `APP_*` env，由低到高。
secret key（`AppConfig` 欄位上的 `secret:"true"` tag：`postgres.url`、`redis.url`、`auth.api_keys`、`auth.jwt.hs256_secret`）**不得出現在 base**（key 出現就拒絕，空值與 null 也算），overlay **只准** secret key；env 兩種都可以帶。base 與 overlay 都只接受單純 YAML（白名單：一個 document；mapping／list／scalar；沒有 anchor；原文不寫 tag；解析後型別限 map／seq／str／int／float／bool／null／timestamp）。overlay 的錯誤訊息不帶檔案裡的字串。啟動時讀一次，輪替後重啟。
`configs/local.yaml`、`configs/local.secrets.yaml` gitignored，`task config`（`task run` / `task migrate` 等會先跑）第一次從 `config.example.yaml`、`secrets.example.yaml` 複製。
注意：viper 忽略空 env，`APP_POSTGRES_URL=` 清不掉 key，要「不接 DB」請把 local.secrets.yaml 的整個 `postgres:` 區塊刪掉（只刪 `url` 那行會留下 null 的 `postgres:`，overlay 會拒絕）。完整 key 表見 `docs/config.md`。
`auth.*`（mode / api_keys / jwt）見 `docs/config.md`。

## 新增東西的步驟

**新增 RPC**：改 `protos/<bc>/v1/service.proto`（request 欄位規則用 `buf.validate` 寫在 proto，interceptor 會擋；domain 仍保留不變量；方法一定要寫 `(common.v1.authz)`，新權限字串在 `provider.go` 加常數並放進 `RPC.Permissions`）→ `task gen`（`task breaking` 檢查相容；允許 wire-incompatible 的變更，CI 沒有 breaking job，`task breaking` 只在本機提示）→ domain 加行為 →
`application/dto` + `usecase` → `provider.go` 加 `ProvideXxx` 並用 `decorate()`（讀）或 `decorateTx()`（寫）包 → `adapters/rpc` 實作
（`var _ XxxServiceHandler` 會提醒）→ `task wire`。

**新增 Bounded Context**：`task new-bc -- <name> [--events]`（`tools/newbc`，樣板在 `tools/newbc/templates/`，skill 在 `.claude/skills/new-bc/SKILL.md`）。
它產生 `protos/<name>/v1/*`、`pkgs/<name>/**`（一個 aggregate、`provider.go` 匯出 `RPC`、`arch_test.go`、`0001` migration、`acceptance/`〔繁體中文 feature＋`Register`，`--events` 多一個 `@worker` 的事件 scenario，見 docs/acceptance.md〕）並在 `go.work`、`buf.gen.yaml`、`apps/{rpc,migrate}/go.mod`、`apps/rpc/{wire.go,app.go,acceptance_test.go}`、`apps/migrate/main.go` 各加一筆（插在 `new-bc:*` 錨點註解上方，不要刪或複製錨點）；
`--events` 另產生 event、outbox、同 BC 的 consumer、inbox、`0002_events`／`0003_inbox` migration，並加 `apps/worker/{go.mod,wire.go,consumers.go,poison.go}`。名稱過 `scripts/bcs.jq`（`^[a-z][a-z0-9]*$`）、最長 30 字元、不是 Go keyword／`kernel`／`platform`／`main`、不是 Go 內建（predeclared）識別字（例如 `string`、`len`）、不是 Go module path 不接受的名稱（例如 `v2`、`aux`），產生器查得出會跟產出的 Go 程式或 SQL 撞名（例如 `config`、`order`）、或 Go 工具鏈／protoc-gen-go 另有處理（例如 `internal`、`reset`）的名稱也不收；任何一條不過或 BC 已存在都在寫任何檔之前拒絕，錯誤訊息會說原因。
接著自動跑 `task gen` → `scripts/sync-fixpoint.sh`（tidy 到沒有 diff）→ `task wire`；之後手動：`task gen-ts`、把樣板改成真正的領域、commit tidy 的結果。`task new-bc-check` 在工作樹複本（`git ls-files -co --exclude-standard`，含未 `git add` 的新檔）產生兩種樣本並 lint／build／test，再跑它們產生的 acceptance（apps/rpc 的 `TestAcceptance`：Postgres container＋真 rpc＋事件 BC 的 worker 子程序，需要 Docker／Podman）；CI 的 gen-freshness 也跑它（先 `scripts/ci-prepull-images.sh`），**但不跑各 BC 的 postgres repository 測試**。
`--events` 的 BC 需要 Postgres：`apps/worker` 在 `postgres.url` 為空時拒絕啟動（`apps/worker/main.go:63-65`）。
有跨 BC 的 consumer、List、stats projection 等樣板沒有的東西，照 `docs/workflow.md` 加。

## Conventions（本 repo 特有）

- goimports local-prefix：`github.com/blackhorseya/x-monorepo`
- 所有 binary / test binary / coverage 輸出到 `./bin/`
- Receiver：domain `x`、usecase `uc`、infra `i`、handler `h`；interface 參數 `c context.Context`，
  實作內 `ctx := contextx.FromContext(c)`
- PR title 遵循 Conventional Commits
- **Review contracts**（`docs/workflow.md#review-contracts`，PR template 有 checkbox）：proto 變更的驗證回報要明列 Go / OpenAPI / Wire / **TS** 的結果（`task check-gen-fresh` 不含 TS，用 `task check-gen-fresh-all`）；宣稱 migration 線上可用要用完整交易驗鎖；認證 generation／取消測試 reload 後同時驗 cookie 與 server session；公開 mutation 設計要有寫入量與清理上界的資源表
- **RED commit 要失敗在「目標」**：行為變更先提交失敗的測試，但「指令 exit 非零」不等於缺陷重現——typo、缺依賴、
  fixture 建立失敗、上游 use case 先拒絕都會讓新測試變紅。
  - behavioral fix（修 regression、改行為）：RED 必須失敗在**目標 assertion**（預期的 assertion 訊息）。
    setup / fixture 失敗、上游先拒絕、compile failure 都不算這個行為的 RED。
  - 新增 API / 型別的 feature：可以接受 compile-fail 型 RED，但要標明失敗類型（它只證明缺 API），
    並另有 assertion 型測試在 GREEN 驗證行為、能拒絕錯誤的實作。不為了湊 assertion 對新 API 造無意義的測試。
  - **RED evidence**（PR 描述或回報）：immutable SHA（完整 40 字元）、完整指令、target test、失敗類型
    （`compile` / `runtime assertion` / `setup`）、預期的 assertion 訊息、實際失敗位置（`file:line` 與輸出）、
    fixture 已成功的證據（失敗訊息在 seed 之後，或同 fixture 的另一個測試通過）、對應的 GREEN SHA。
  - 純文件、註解、無可測行為的預設值變更，以及沒有可測邏輯的 CI 修正，免 RED。已凍結的 RED 歷史不重寫。
  - `scripts/red-stage.sh -m '<預期訊息 regex>'` 讀 `go test` 輸出，分類成 `assertion` / `setup` / `compile` / `panic` / `pass`
    （只有 `assertion` exit 0）。它只是候選分類：訊息有印出不代表那是對的 assertion，語意由 reviewer 判。
    例（在固定 RED SHA 的 named worktree 裡跑，不要切換自己綁定 worktree 的 HEAD）：`cd <RED SHA 的 named worktree> && go test -run '^TestX$' ./pkgs/platform/... 2>&1 | scripts/red-stage.sh -m 'want 1 call'`
