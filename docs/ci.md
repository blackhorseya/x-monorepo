# CI 與 gates

<sub>← [README](../README.md)</sub>

## Gates（harness）

單一事實來源是 `Taskfile.yml`，Claude Code hooks、lefthook、CI 都只是呼叫它：

| Gate | 何時 | 跑什麼 | 時間 |
|---|---|---|---|
| `task gate-fast FILE=…` | Claude Code `PostToolUse`（Edit/Write）、`pre-commit` | gofmt + vet + golangci-lint + archtest（含 import 規則；module 根有 `arch_test.go` 時）於被改檔案所屬 module | 秒 |
| `task gate-local` | Claude Code `Stop`、`pre-push` | gen freshness + buf lint + affected modules 的 `go test -race`（含 archtest） | ~1 min |
| `.github/workflows/ci.yml` | PR、push 到 main | gen-freshness（含 TS；先跑 `scripts/gen-tools-test.sh`：`gen`／`gen-openapi`／`wire`／`check-gen-fresh(-all)` 在 `./bin` 少任一工具時必須在刪寫任何檔之前失敗並提示 `task tools`，不含 git、對整棵 fixture 做雜湊；fixture 的父路徑含空白，以及 `"`、`'`、`$`、反引號時，各入口的工具也必須找得到，#504、#507），再 `task check-gen-fresh-all`，最後 `task new-bc-check`（在工作樹複本產生 `cisample` 與 `cisample2events --events` 兩個 BC，gen／tidy／wire 後 lint、build、test，再跑 `scripts/cover-gate.sh`（兩個範例的 domain package 都必須 100% 覆蓋，profile 經 `COVER_PROFILE_DIR` 寫進複本的暫存目錄，不寫 repo 的 `bin/`），再確認三個 binary 沒有 link godog，最後在複本的 `apps/rpc` 跑 `TestAcceptance`（兩個範例 BC 產生的 acceptance：Postgres container、真 rpc、`cisample2events` 的 worker 子程序；這個 job 在它前面先跑 `scripts/ci-prepull-images.sh`，與 test job 同一支）；各 BC 的 postgres repository 測試（`go test` in `pkgs/<bc>`）不跑；`tools/newbc/` 有變也會觸發 gen-freshness，#518）、lint、work-sync、test（matrix：大的 module 各一個 job，其餘 affected module 共用一個 job，#547）、coverage、build（`task build` 之後跑 `scripts/task-config-test.sh`：每個讀設定檔的真 `task` 入口，`CONFIG` 必須贏過父環境的 `APP_CONFIG`，路徑含空白也一樣，#414）、helm（`task helm-check`，含 worker 以 lag 擴縮的 ScaledObject：`ci/redis-values.yaml` 的 render 與 CRDs-catalog 的 `keda.sh` schema，不驗 KEDA operator 是否接受它；pull request 上另跑 `deployments/helm/check-chart-bump.sh`：chart 的 templates/values 有變，`Chart.yaml` 的 version 必須比 base 高，#423）、helm-kind（`task helm-kind-core`：kind 真裝 + smoke + upgrade + smoke），一個 job、一個 cluster，略過時留一個 skipped check。helm-kind 的觸發條件：product Go、web、helm、image 檔。其餘 job：release-snapshot、actions-resolve、scripts-test（`scripts/test.sh`：ci-changes、affected、releasable 對拋棄式 git repo 的測試，加 cache 寫入規則、release image 清單與 MODULES 推導的檢查——這些規則寫錯會靜默跳過 job 或漏掉東西，所以釘住）。PR 上每個 job 只在它的輸入有變時跑（`scripts/ci-changes.sh`：只改 `*_test.go` → gen-freshness、lint、work-sync、coverage 與 test matrix，整合 job 都不跑（非 `_test.go` 的測試 helper 算產品碼）；產品 Go（含 `go.mod`／`go.sum`／`go.work`、`.golangci.yml`、`configs/`）→ 再加 build、helm-kind；proto → 另加 web；`web/` → gen-freshness、web、helm-kind；`deployments/helm/` → helm、helm-kind；`.github/` → actions-resolve。較窄的觸發：release-snapshot 只看 `.goreleaser.yaml`、`deployments/docker/Dockerfile*`、`.dockerignore`、`release.yml`、`go.mod`／`go.sum`／`go.work`。判斷不出來就跑：沒被這些規則明確排除的路徑維持原行為；ci.yml / `Taskfile.yml` / `scripts/` → 全部；`.goreleaser.yaml`、`go.work`（`scripts/test.sh` 讀取它們）另外觸發 scripts-test；docs / Grafana / compose → 幾乎沒有）。push 到 main 時，`classify` 步驟（見 `scripts/ci-changes.sh` 下一條）能證明這次不會發版才照這些規則跑，其他情況每個 job 都跑（main 是 release 的 gate） | 依改動 |

- `scripts/affected.sh`：由 `go.work` 算出被改動的 module，並展開反向依賴（改 kernel → 全部；改某個 BC → 該 BC + 依賴它的 apps）。`--matrix`（可接 `--all` 或 `--files`）把同一份結果分成 test job 的組：檔頭的 `STANDALONE`（apps/rpc、apps/worker、pkgs/platform）每個 module 一個 job，其餘 affected module 全部放進名為 `(shared)` 的一個 job；輸出是一個 JSON 陣列 `[{"name":…,"modules":[…]}]`，沒有 affected 的 module 時是 `[]`。共用組是「affected 減去 STANDALONE」，沒有另一份 module 清單要和 go.work 對照：`STANDALONE` 裡寫了不存在的名稱只是不會命中，go.work 新增而沒列進 `STANDALONE` 的 module（例如用 `newbc` 加的 BC）預設落在共用組，一定會被測到。`apps/rpc` 必須留在 `STANDALONE`：`plan.sh` 指定 `test-apps/rpc` 為 race 組 build cache 的存檔 job。
- `scripts/test-modules.sh`：test job 的執行者，讀 `MODULES_JSON`（`toJSON(matrix.group.modules)`），對每個 module 跑 `go test -race ./...`，每個都跑到最後；紅的 module 在它自己的輸出後立刻印紅色名稱與 exit code（並寫 `::error::` annotation），最後彙總每個 module 的狀態，任一 module 失敗就以 1 結束。驗證在拆成一行一個之前、由 jq 對 JSON 本身做：輸入必須恰好是一個 JSON 值（`["a"] ["a"]` 這種兩個值拒絕），每個元素必須是字串、等於 go.work 列出的 module（名單由 `scripts/modules.jq` 導出），空陣列、重複元素、含換行的元素、不在名單裡的值一律拒絕（非零結束，訊息帶 JSON 引號後的原值，此時還沒有跑任何 `go test`）。job 名稱是 `test (<module>, …)`。pgtest 在 CI 找不到容器 runtime 時 fail 而非 skip 的保證不變：它靠 `CI` 有設、`TEST_DATABASE_URL` 沒設，這支腳本兩者都不碰。
- `scripts/ci-changes.sh`：由改動的路徑算出 ci.yml 每個 job 的 `run_<job>` 旗標（`affected` job 的 outputs，其餘 job 都 `if:` 它）；本機 `scripts/ci-changes.sh` 看這支 branch 會跑哪些，`CI_ALL=1`（全部 true）是 `classify` 步驟要求全跑時（dispatch，以及不能證明不會發版的 main push）的行為；對照表由 `scripts/test.sh`（`task scripts-test`）釘住代表性的規則（每條規則留一個只改單一路徑的案例），`ci.yml` 的每個旗標都宣告為 `affected` 的 output 且只被一個 job 的 `if:` 讀取。helm-kind 是獨立的 job（不用動態 matrix），略過時留下 skipped 的 check。維護規則：`scripts/test.sh` 的案例讀取 `scripts/`、`ci.yml`、`Taskfile.yml`、`.github/actions` 以外的檔案時（目前是 `.goreleaser.yaml`、`go.work`），要同步把該路徑列進 `ci-changes.sh` 的 `scripts_src`，否則只改那個檔案的 PR 不會跑 scripts-test
- `ci.yml` 的 `classify` 步驟（`affected` job 裡、`detect` 之前，#566）：輸出 `all`（`1`＝每個 job 都跑，`0`＝依 diff 跑）與 `base`（diff 的起點）。事件是 `pull_request` 時輸出 `all=0`、`base=origin/main`，與沒有這一步時相同。事件是 push 且 ref 是 `refs/heads/main` 時，下面三件事全部成立才輸出 `all=0`、`base=<tag>`：`git describe --tags --abbrev=0 --match 'v*' HEAD` 以退出碼 0 結束；它的輸出符合 `^v[0-9]+\.[0-9]+\.[0-9]+$`；`scripts/releasable.sh <tag> HEAD` 以退出碼 0 結束且沒有輸出（release.yml 的 `prepare` 對同一個 tag 用同一支腳本、同一個判準：沒有輸出代表那個 tag 之後沒有進出貨的檔案改動）。其他情況，包括 `workflow_dispatch`、沒有 tag、tag 格式不符、`releasable.sh` 非 0 或有輸出，都輸出 `all=1`，`base` 維持 `origin/main`。`detect` 與 `jobs` 兩個步驟把 `all` 不是 `0` 的情形（含 `classify` 沒有輸出 `all`）當成 `CI_ALL=1`，沒有 `base` 時用 `origin/main`；`scripts/affected.sh` 的 `BASE_REF` 與 `scripts/ci-changes.sh` 的 base 參數（`jobs` 步驟呼叫兩次）都用同一個 `base`。base 取 release tag、不取這次 push 之前的 main：`ci.yml` 對同一個 ref 開了 `cancel-in-progress`，連續兩個 push 時第一個 run 會被取消，以 tag 為 base 的 diff 仍然包含第一個 push 的變更（`release.yml` 的 `prepare` 也以最後一個 tag 為 base，理由相同）。判斷用到的外部指令（`git describe`、`scripts/releasable.sh`）都以子程序執行，步驟本身只用 shell 內建、`[ ]`／`[[ ]]` 與變數賦值，不載入任何檔案；其中任何一個以非 0 結束、或輸出不符，結果都是 `all=1`。寫入 `$GITHUB_OUTPUT` 失敗時兩個 output 都不存在，`detect` 與 `jobs` 依上一句當成 `all=1`、`base=origin/main`。
- `scripts/merge-ready.sh <pr>`（`task merge-ready -- <pr>`）：**merge 前必跑**。`pull_request` run 驗的是 `refs/pull/N/merge`——PR head 合進「run 開始當下的 main」；main 之後前進，這顆綠燈就不再是 main + 這個 PR 的結果（#187 改了一個 constructor 的簽章、#188 新測試還用舊簽章：各自綠、git 無衝突、合起來編譯失敗）。腳本取該 head 最新的 ci.yml run、找出它的 merge commit，比對 merge commit 的 base parent 與 main 現在的 HEAD、head parent 與 PR head；並確認 run 已完成、check 齊全且無 pending / fail / cancel。輸出 main / merge / base / head 四個 SHA 與 check 數。exit 0 可合、1 check 未完成或失敗、2 stale（不可合；先 rebase 或更新 branch 取得新 head 與新 merge ref，等新 CI 跑完再重跑 merge-ready。**不要用 `gh run rerun`**：rerun 沿用原本的 merge commit，等於重跑同一棵 stale tree，綠燈仍是舊 main 的結果。head 一變就要重審）、3 用法錯
- #547 的量測（test matrix 合併前後；量法：test job 的 `started_at`／`completed_at`，來自 `gh api repos/<repo>/actions/runs/<id>/jobs`，略過 skipped 的 job；compute＝各 test job 時間加總，test wall＝最早的 test job 開始到最晚的 test job 結束，run wall＝第一個 job 開始到最後一個 job 結束，都不含排隊時間；每個 run 的 run_attempt 都是 1）：

  | | run id | head | test job 數 | test compute | 4 個小模組 → 共用組 | test wall | run wall |
  |---|---|---|---|---|---|---|---|
  | 前 1（pull_request） | 42737558827 | f5df0558 | 8 | 447 s | 150 s | 153 s | 197 s |
  | 前 2（pull_request） | 42599693349 | 682af63a | 8 | 449 s | 134 s | 160 s | 230 s |
  | 前 3（pull_request） | 42601358918 | 1476c0ee | 8 | 440 s | 136 s | 150 s | 196 s |
  | 後 1（workflow_dispatch） | 42748388249 | df915f56 | 5 | 372 s | 52 s | 160 s | 377 s |
  | 後 2（workflow_dispatch） | 42749112869 | df915f56 | 5 | 388 s | 60 s | 165 s | 233 s |
  | 後 3（workflow_dispatch） | 42749591993 | df915f56 | 5 | 353 s | 46 s | 165 s | 248 s |

  平均（前 → 後）：test compute 445 s → 371 s（−74 s）；4 個小模組 140 s → 53 s（−87 s）；test wall 154 s → 163 s（+9 s）；run wall 208 s → 286 s。compute 下降，wall 沒有改善：test wall 由最慢的獨立 job（pkgs/platform，後三次 160–165 s）決定，共用組（46–60 s）不在關鍵路徑上；後三次 run 中 test job 最晚完成的是 `pkgs/platform`。這六筆資料的事件與 head 不同（見下句），run wall 的差異無法歸因，也沒有量它的成因。前三次是不同 head 的 pull_request run、後三次是同一個 head 的 workflow_dispatch run，兩邊 test matrix 的程式相同，只差分組；事件不同。基準沒有用 42602404873：它的 run_attempt 是 2。
- `scripts/cover-gate.sh`：所有 `*/domain/*` package 必須 100% 覆蓋；`pkgs/` 底下沒有 BC（template 現況）時沒有 domain 可查，印一行說明就通過，有 BC 卻找不到任何 `*/domain/*` package 仍是失敗；coverage profile 預設寫 `bin/cover-*.out`，`COVER_PROFILE_DIR` 可改目錄（`new-bc-check` 用它指到暫存目錄；空字串視為未設）
- Go cache（`.github/actions/setup`，#450）：兩種 cache，**本 repo 只讓 default branch 上的 `push` 與 `workflow_dispatch` 寫**（這是 `plan.sh` 的選擇，不是 GitHub 的限制；`.github/actions/setup/plan.sh` 是唯一的判斷處，每個 cache step 只讀它的輸出，且每個會 save 的 step 都有一個 `if:` 剛好相反的 `actions/cache/restore` 雙胞胎；`scripts/test.sh` 只釘住「`pull_request`、`pull_request_target`、`workflow_run`、`schedule`、`issue_comment` 這些觸發不可寫」；#461）。GitHub 的規則（[Dependency caching](https://docs.github.com/en/actions/reference/workflows-and-actions/dependency-caching)）：能在 default branch 的 cache scope 建立或覆寫項目的觸發是 `push`、`workflow_dispatch`、`repository_dispatch`、`delete`、`registry_package`、`page_build`、`schedule`；其他解析到 default branch 的觸發（`workflow_run`、`pull_request_target`、`issue_comment`……）預設唯讀，明寫可寫的 `cache-mode` 才例外。`pull_request` run 寫的項目在 `refs/pull/N/merge`，只有該 PR 的 re-run 還原得到，佔的配額可能把 main 要用的項目擠出去。以前每個 job／matrix 項目各存一份 mod＋build cache，一個 PR 一 miss 就存整組：2026-11-04 兩支 PR 讓 repo cache 到 14.8GB（上限 10GB），main 的 23 份被擠光，之後每個 job 冷編譯（870–926 次 compile、75–116 秒），冷的 module 下載也撞上 proxy 的 HTTP/2 `INTERNAL_ERROR`。現在：
  - **存檔的共同條件**（下面說「會存」「要有 `Cache saved`」都以此為前提）：會寫的 step 都是 `actions/cache`（`setup`、`pnpm-cache` 兩個 composite action，以及 ci.yml 的 lint、helm job），存檔在它的 post step；restore-only 那一半沒有 post step。一個項目要同時滿足以下幾點才會存：`plan.sh` 給 `write=true`（build cache 另要 `save_build=true`）；有那個 step 的 job 跑到了它（job 沒被略過，step 的 `if:` 也成立，例如 `go-cache`、`tools`）；post step 開始時 job 沒有失敗或取消（`actions/cache` 的 `post-if: success()`，看的是當下，不是 job 最後的結論：run 48932871570 的 gen-freshness 結論是 cancelled，post step 仍有跑；ci.yml 的 `cancel-in-progress` 對 main 也生效）；還原時不是 exact hit；上傳成功（同一個 key 被別的 job／run 先佔走、或上傳出錯時，action 只記訊息，job 不會紅）。job 的 step 清單上 `Post Run ./.github/actions/setup` 是 success 不代表裡面有存（run 51728622995 第一次的 helm job 失敗，這一步是 success，log 沒有任何存檔訊息），要看 log。
  - **module cache**：全 repo 一份 `gomod-<os>-<go.sum hash>`，只放 `$GOMODCACHE/cache/download`（zip，約 0.26GB；module 在第一次用到時才解開，apps/rpc 約 2 秒，比多還原 400MB 的展開樹便宜）。module 版本不可變，同一份 go.sum 永遠有效，go.sum 變了才換一份，`restore-keys` 退回還存在的最近一份。非 exact hit 時（main 上 go.sum 第一次變動、或 dependabot 類 PR 補差額）才跑 `go-mod-download.sh`：整個 workspace 的 `go mod download`，最多 3 次、2／4 秒退避，只重試下載，最後一次的退出碼原樣傳出，log 只寫固定訊息與 exit code，不轉印 proxy 的文字（不用 `gh run rerun` 蓋掉失敗）。
  - **build cache**（GOCACHE）：依「怎麼編譯」分 5 組，`gobuild-<os>-<group>-<ISO 週>`，每組只有一個指定的存檔 scope，其餘同組唯讀：`race`＝test matrix 的各個 job（獨立 module 的 `test-<module>` 與共用組的 `test-(shared)`；存檔：`test-apps/rpc`，compile 集合最大）；`check`＝lint、gen-freshness、work-sync、coverage、scripts-test、affected（存檔：lint）；`bin`＝build、helm（存檔：build）；`kind`＝helm-kind（CGO=0 linux -trimpath；存檔：helm-kind）；`cross`＝release-snapshot（存檔：它自己；release.yml 的 build job 也用這個 scope：由 `workflow_run` 觸發時只讀；它另有 `workflow_dispatch`，在 main 上手動觸發且 build job 有跑時，`plan.sh` 同樣給 `write=true`、`save_build=true`）。對照表在 `plan.sh`，沒列的 scope 只有 module cache、沒有 build cache（不會悄悄長出新項目）。key 不含 go.sum（依賴變了仍吃得到大部分舊 object），`restore-keys` 只退回同組還在的項目（不一定是上一週：2026-12-25 的清單沒有 W51，W50 的五份在 12-24 還被讀到）。
  - **取捨（新鮮度）**：key 是週，當週第一次符合共同條件的存檔之後就是 exact hit，那份還在就整週不再存，GOCACHE 逐日變舊。實測（run 41938380769 的 `exp-stale` 實驗，apps/rpc、`-race`、`go test -run '^$'` 數 `compile` 次數；先用 K 個 commit 之前的原始碼填 cache，再在 HEAD 量）：K＝0 → 0 次／3–4 秒；K＝25（約 1–2 天）→ 164 次／23 秒；K＝75（約 3.5 天）→ 270 次／29 秒；K＝150（約一週）→ 292 次／31 秒；沒有 cache → 926 次／86–111 秒。所以週末的 cache 仍省下約 68% 的編譯次數、約 65% 的時間，比起剛存好的多付約 28 秒。改成日 key 能把週末的 28 秒壓到約 20 秒內，但每個 main push 日要上傳整組（約 1.3GB），而且舊世代要靠 LRU 或主動刪除退場（沒有 `actions: write` 的刪除 job 時，最多會有 7 個世代並存，超過配額），所以維持週；`plan.sh` 的 `week` 是唯一的旋鈕。
  - **容量**（上限 10GB）：歷史量測（#597 之前，當時還有 Playwright cache）：冷啟動的 main-like dispatch run（41938380769，逐個 post-step 加總）共存 8 份、2,129MB：module 405、race 306、check 183、bin 146、kind 137、cross 556、tools 102、Playwright 293（舊設計同樣的 run 是 28 份、8,460MB，run 41931769522；只計 key 為 `go2-` 的項目，同一個 run 另存的 `Linux-tools-` 與 golangci-lint 不在內）；再加 pnpm 約 74MB、golangci-lint 約 10MB，穩態一個世代約 2.2GB。Playwright cache 已隨 console-e2e 移除（#597），**現行的容量要扣掉那 293MB，這個 run 沒有在移除後重量**：以下是推算值（不是新的實測），用上面的數字：穩態一個世代 ＝ 2,129＋74＋10−293 ≈ 1.9GB；換週當下 5 組 build cache（race、check、bin、kind、cross，合計約 1.33GB）新舊並存（module、tools 不換週）＝ 2×1.33＋0.41＋0.10＋0.09（pnpm＋golangci-lint）≈ 3.3GB（原式 3.5GB 少掉 Playwright 的 0.29），離 10GB 還有 6GB 以上，可容納 其他小 cache（見下；kubeconform schema 那份在本機 `du -sh` 是 2.4MB，沒有算進上面的數字，換了 key 又符合共同條件時多一份）。超過上限時 GitHub 依最後存取時間由舊到新淘汰。同組新世代那份還在、key 對得上時，舊世代不會被還原，最後存取時間就停住（新的那份被逐出時，`restore-keys` 仍可能退回舊的）。當週世代要有 job 跑到 restore 才會被讀：main push 可能略過某些組的 job（run 51716464289 略過了 test 和 release-snapshot），PR 跑到的 job 也會讀。「2×build＋module＋非 Go＋PR 寫入 ＜ 10GB」是現役項目放得下的條件，不保證它們不被逐出：一陣子沒有 job 讀的現役項目，可能比剛換掉的舊項目先被淘汰。GitHub 另有「7 天沒被存取就移除」的規則，但 2026-12-25 查到 4 個項目最後存取在 2026-12-12、仍在清單上，不要當成到期就消失。這個式子的左邊依上面推算約 3.3GB＋PR 寫入，不是現況用量：2026-12-25 05:23（UTC）以 `gh cache list --limit 100 --json key,sizeInBytes` 查到 22 項、4.74GB，其中約 1.44GB 是 gomod、pnpm、tools、golangci-lint 換掉但還在的舊項目，式子沒有算。現況看 `gh api repos/<repo>/actions/cache/usage`，某一份還在不在看該 job 的 restore log 與 `gh cache list`。
  - **race 組只有一個存檔 leg**（以下的 leg 指 #547 之前每個 module 一個 job 時的 matrix 項目，現在 pkgs/kernel、tools/stripvalidate 等小 module 合在 `test-(shared)` 一個 job，仍只讀）：test matrix 各 leg 的 compile 集合 95% 以上重疊（冷啟動 870–926 次，pkgs/kernel 135、tools/stripvalidate 174 除外），存檔者是 `test-apps/rpc`（926 次）。其他 leg 在「只有 rpc 的 cache」下還要編譯的 package（同一個實驗，K＝0，每個 leg 從 rpc 的 cache 快照開始）：migrate 3／3、worker 7／7、identity 24／9、kernel 2／1、platform 37／14、stripvalidate 2／2（冷啟動各約 66–112 秒）。差額是各 leg 自己的 package，不需要像 module cache 那樣由專用 step 補滿 union。
  - **matrix job**：一個 matrix 的各 leg 若沒有各自的 `cache-scope`，就共用 `github.job`，彼此搶同一個 key（#452 當時某個 job 的三個 leg：一個存成功、兩個 `Unable to reserve`，之後都沒命中自己的 key；該 job 已在 #561 移除）。`plan.sh` 因此把每個 scope 對到一組、並且每組恰好一個存檔 scope；test matrix 的 scope 是 `test-<name>`，`name` 是獨立 module 的路徑或共用組的 `(shared)`（存檔者 `test-apps/rpc`，共用組只讀；事件 × ref 的寫入規則不變：只有 default branch 的 push／workflow_dispatch 會寫，其中只有 `test-apps/rpc` 存 race 組的 build cache，PR 與其他事件都不寫），其餘 matrix job 的各 leg 共用同一個、非存檔的 scope，只讀。
  - **PR（含 fork、dependabot）**：本 repo 的 PR run 只走 restore-only step、不存（`plan.sh` 給 `write=false`），用的是 default branch 上的項目；這是 repo 的選擇，GitHub 允許 PR run 寫進自己的 `refs/pull/N/merge` scope（見上面 Go cache 一條的出處）。go.sum 有變時 module cache 退回還存在的最近一份、只補差額；build cache 不含 go.sum，照吃。fork 的唯讀 token 不會有寫入警告（沒有存檔步驟）。
  - **其他 cache 的清單與處置**：tools（`Linux-tools-…`）與 pnpm store（`.github/actions/pnpm-cache`，取代 `actions/setup-node` 的 `cache: pnpm`——它的 post step 在任何 trigger 都會存，PR 改到 lockfile 時會在 `refs/pull/N/merge` 寫約 78MB）都拆成 read-write／restore-only，由同一個 `plan.sh` 判斷；golangci-lint 的 cache（`~/.cache/golangci-lint`，#614）不再交給 `golangci-lint-action`：該 action 的 key 只認根目錄 `go.mod`（go.work 結構沒有，退化成 `golangci-lint.cache-<OS>-<7 天區間>-nogomod`，每週輪替、週內不隨依賴變），而且任何非 `pull_request` 的事件都會存（dependabot 分支上的 `workflow_dispatch` 寫進了 `refs/heads/dependabot/…`，與本條矛盾）；lint job 改用 `skip-cache: true` 只裝 binary，cache 由 ci.yml 內一對 `actions/cache`／`actions/cache/restore` 管，key＝`golangci-lint-<OS>-<`golangci-lint --version`>-<`**/go.sum`、`.golangci.yml` 的 hash>`（`restore-keys` 退回同版本裡還存在的最近一份），寫入判斷用 `.github/actions/setup` 輸出的 `write`（即 `plan.sh`，沒有第二份條件）；`web` 設 `go-cache: "false"`（`task` 每次都跑 `go work edit` 求 `MODULES`，仍要 `go` 在 PATH 上，但它不編譯也不下載）。kubeconform 的 schema cache（`~/.cache/kubeconform`，見下一條）是 ci.yml helm job 內的一對 `actions/cache`／`actions/cache/restore`，同樣只看 `write`。PR 上不再有任何會寫的 cache。
  - **kubeconform schema**（ci.yml 的 helm job）：存 `task helm-check` 下載成功的 schema（檔名是 URL 的 sha256），現在是 12 個檔、2.4MB（本機從空目錄跑四個 ci/ profile）。`helm-check` 只在環境變數 `KUBECONFORM_CACHE` 非空時用 cache（目錄要先存在），本機預設不設。key＝`kubeconform-<OS>-<hash>`，hash 來自 `Taskfile.yml` 與 chart 目錄（不含 `Chart.yaml`），`restore-keys` 是 `kubeconform-<OS>-`；只有 default branch 的 `push`／`workflow_dispatch` 的 helm job 會寫，其他只讀。要的 schema 全在 cache 裡、而且用到的 CRD group 都列在 `SCHEMA_LOCATION` 時，`helm-check` 不抓 schema（實測範圍是現在四個 ci/ profile 的資源：本機把 proxy 指向沒人聽的 port，仍通過）。第一個 `-schema-location` 依 CRD group 選來源（`Taskfile.yml` 的 `SCHEMA_LOCATION`）：404 不進 cache，新的 CRD group 沒加進清單時檢查照樣能過，但每次都要連網。
  - **kubeconform schema 的限制**：以下情況仍要連網，抓不到就是 `failed downloading schema`：還沒有任何一份 cache（第一次）；cache 被 GitHub 逐出；key 變了，而舊的那份沒有新資源種類的 schema；用到沒列進 `SCHEMA_LOCATION` 的 CRD group（schema 就算在 cache 裡，還是會先向第一個來源問到 404）。分辨：看 restore 那個 step 的 log 有沒有還原到 key，以及錯誤訊息裡的 URL 是哪個資源。schema 內容不會自動更新：kubeconform 不會讓 cache 裡的檔過期，換 key 後還原得到舊的那份、又符合共同條件時，新的一份會帶著舊檔，上游分支改了同一個 URL 的內容也不會重抓；要重抓得先刪掉既有項目（`gh cache list --key kubeconform-` 列出，再逐一 `gh cache delete <id>`）。CI 與本機（預設不快取）結果不同時，這是可能原因之一。
  - **`classify` 略過存檔 job 的影響**（#566）：存 build cache 的是 job，job 被略過就沒有存檔步驟。五個存檔 job 是 `test-apps/rpc`（race 組）、`lint`（check）、`build`（bin）、`helm-kind`（kind）、`release-snapshot`（cross）；`classify` 判定不會發版的 main push 上，這些 job 若被 `scripts/ci-changes.sh` 略過，該組當週的 build cache 不會在這次存，要等下一次符合共同條件的存檔才建立，期間讀它的 job 靠 `restore-keys` 退回同組還在的項目（有的話）。gomod 與 tools 不綁單一 job：用到它的 job（gomod：用 `setup` 且 `go-cache` 沒關的；tools：`tools: "true"` 的 gen-freshness、helm）任何一個符合共同條件都可以存（`setup` 的 `gomod-rw`、`tools-rw`；一個存了，之後才還原的 job 就是 exact hit，例如 run 51504437220 的 gomod 只有 `affected` 存）。pnpm store（`web`）、golangci-lint（`lint`）、kubeconform schema（`helm`）在 ci.yml 各只有一個 job 會存，和 build cache 一樣：該 job 被略過的 main push 不會存。
  - **合併後驗收**：main push run 上，符合共同條件的項目要有 `Cache saved with key: …`：gomod（整個 run 有 job 存到即可，不是每個 job 都有）、5 個 `gobuild-…`（各看它的存檔 job；`classify` 輸出 `all=1` 時五個都會排到，`all=0` 不一定，見上一條）、有跑 helm job 時的 `kubeconform-…`。沒有看到時用該 job 的 log 分辨：`Cache hit occurred on the primary key …, not saving cache.` 是 exact hit（run 51715162868 是 `all=1`，整個 run 沒有任何 `Cache saved`）；job 在 post step 之前失敗就不會有存檔訊息（run 51728622995 第一次 `helm-check` 下載 schema 失敗，沒有存，重跑成功才存）；取消在 post step 之前到時，依 `post-if` 也不存；其他看 post step 的訊息。PR run 要零個 `Cache saved`、`gh cache list --ref refs/pull/<N>/merge` 沒有 `gomod-`／`gobuild-` 項目、`gh api repos/<repo>/actions/cache/usage` 的總量低於 10GB（含換掉但還在的舊項目，可能高於上面的推算值）。舊的 `go-Linux-*` 項目不再被取用，靠 GitHub 逐出退場，沒有主動刪除。
- hook 失敗時 exit 2，stderr 會回到 agent 讓它自己修；`stop_hook_active` 防止無限循環
- dependabot 只掃單一 module 目錄、不懂 go.work：Go bump 會讓其他 module 漂移，`dependabot-sync.yml` 在它的分支跑 `scripts/sync-fixpoint.sh`（重複 `task tidy`，直到某一輪不再改 go.work／go.mod／go.sum，最多 5 輪；#475 的 bump 第 1 輪給 12 個 go.mod 加了 go-internal、第 2 輪又從 11 個拿掉，只跑一輪會 commit 非不動點的樹）補 commit 再觸發 CI，否則 `work-sync` 會擋。不收斂或任一輪的指令失敗就讓 job 失敗，commit 步驟在它之後所以不會跑；一棵需要 k 個變動輪的樹要 k+1 輪才證明收斂。`task tidy`（每個 module `go mod tidy` 後 `go work sync`）修的是 `check-work-sync`（`go work sync` 後 go.work／go.mod 不得有 diff，不看 go.sum）判斷範圍的超集：不動點的最後一輪 `go work sync` 沒改任何東西，所以 `check-work-sync` 是綠的。sync commit 推上去後，分支上有了不是 dependabot 寫的 commit，`@dependabot rebase` 會被拒絕（#521 實測：「This PR has been edited by someone other than Dependabot」）；要讓分支跟上 main，留言 `@dependabot recreate`（[官方說明](https://docs.github.com/en/code-security/reference/supply-chain-security/dependabot-pull-request-comment-commands)）：它從 main 重建分支，會覆蓋**所有非 Dependabot 的編輯**（sync commit，也包含任何人工修正），操作前先保存其他修改；`synchronize` 事件會讓 workflow 重新跑 sync，重跑後仍有差異才補 sync commit（main 已修好漂移就不會有 commit）。`.github/dependabot.yml` 三組每週各一支 PR：gomod（所有 module 一組）、github-actions、npm（`web/` pnpm workspace 一組；`scripts/releasable.sh` 排除 `web/`，merge 不會切版）

## best-effort.sh（#462）

**`best_effort`**（`scripts/best-effort.sh`，`. scripts/best-effort.sh` 後使用；kind 腳本是 `. "$(dirname "$0")/../../../scripts/best-effort.sh"`）：`best_effort <指令…>` 跑指令，失敗時往 stderr 印 `best-effort command failed (exit N): <指令>` 並回 0——失敗從靜默變成可見。**只給三類**：診斷（失敗報告時多印的 `kubectl get pods`）、清理（只限**回收**：wait 已被 kill 的 pid、刪 tmp 檔；後面另有地方判定結果）、wait-gone（`kubectl wait --for=delete`：對象已不在就是想要的狀態）。要讀輸出或看狀態的呼叫（poll、查找、取值）一律 `rc=0; cmd || rc=$?` 加明確分支（印出哪個呼叫失敗、怎麼處理），不准用 `best_effort`。**還原不是 best effort**：腳本承諾離開時恢復的狀態（helm values、replicas、secret、scale）一律用 `restore_step <指令…>`（失敗印 `restore failed (exit N): …`、記下第一個失敗碼、繼續跑後面的還原）加 EXIT trap 裡的 `restore_exit "$rc"`：進來時 rc 為 0 而還原失敗就以還原的失敗碼離開；進來時 rc 已非零就保留原 rc 並印 `restore also failed`。使用者：`outage.sh`、`negative.sh`。

## CI 時間：骨架瘦身前後（#518）

量法：只算 `ci.yml` 在 **push to main** 的 run；下表 9 個 run 的 job 都是 success、沒有 skipped，job 集合前後可以直接比。資料來自 `gh api repos/blackhorseya/x-monorepo/actions/runs/<id>/jobs`，wall 是第一個 job 開始到最後一個 job 結束（不含 run 一開始的排隊），compute 是所有 job 執行時間加總；每組三個不同的 run id。

| 組 | run | commit | jobs | wall | compute |
|---|---|---|---|---|---|
| A 瘦身前 | 42457236735 | 87ebfba1（#517） | 38 | 381s | 3838s |
| | 42525701445 | 87c6ed08 | 38 | 760s | 3750s |
| | 42527485365 | 33acb263（#519） | 38 | 422s | 3799s |
| B 瘦身中、#536 前 | 42547115102 | 5a0d66b6 | 30 | 267s | 2123s |
| | 42554562740 | df0fed12 | 30 | 261s | 2100s |
| | 42555687037 | 2117260b（#531） | 31 | 227s | 2253s |
| C #536 後（最近 3 次） | 42605034612 | e1d52c09（#537） | 27 | 195s | 1768s |
| | 42612161238 | b8fb72b7（#540） | 27 | 213s | 1846s |
| | 42736883635 | 6b152584（#541） | 27 | 224s | 1866s |

| 組 | jobs | wall 中位數 | compute 平均（中位數） |
|---|---|---|---|
| A | 38 | 422s | 3796s（3799s） |
| B | 30–31 | 261s | 2159s（2123s） |
| C | 27 | 213s | 1827s（1846s） |

歸因分開看：
- **A → B（切片 1–4，骨架瘦身；B 的三個 run 依序含切片 1–2、1–3、1–4）**：job 38 → 30（切片 4 之後 31，多了 `test (tools/newbc)`）；compute 平均 3796s → 2159s（約 −43%）；wall 中位數 422s → 261s。
- **B → C（#536 之後的三次 main push，也含 #537、#540、#541 的 commit）**：job 31 → 27。#536 移除 `helm-kind-keda`、`console-e2e (3)`，並把 `k6-auth (1/3)`～`(3/3)` 換成單一 `k6-auth`（k6 在 #561 整個移除，這裡的 job 數是當時的數字）（2117260b 與 8fa64093 的 job 名單比對）；C 的三個 run job 數相同，都是 27。compute 平均 2159s → 1827s（約 −15%）；wall 中位數 261s → 213s。
- 全程 compute 平均 3796s → 1827s（約 −52%）。

怎麼讀這些數字：
- 每組只有 3 個 run，wall 受 runner 排隊影響；A 的 760s 明顯偏高，推測原因未查證，所以 wall 只取中位數。
- compute 取平均是沿用基準的量法；各組平均與中位數的差距：A 3796／3799、B 2159／2123、C 1827／1846。
- #536 自己的 main run（42596004529，8fa64093）不在 C：它是 #536 之後的第一次，27 jobs、354s、2170s，`gen-freshness` 324s（C 三次是 110／140／170s），原因未查證；取「最近 3 次」時已被後來的 run 擠出。
- 這份只比較 job 數與 job 秒數，不證明哪個 job 的變動來自哪一個 commit；C 的三次 run 除 #536 的移除外，還含 #537（移除 cosign 腳本）、#540（e2e spec）、#541（chart bump），沒有逐 job 拆開。
- 刻意不放進來的 run：c4dd88ad（#529）的 run 42548765356 是 attempt 2（attempt 1 的 `console-e2e (3)` failure，原因未查）；它的 jobs 全標 attempt 2，但最早的 job 開始時間（02:03:12Z）早於 attempt 2 的 `run_started_at`（02:11:36Z），算出的 wall 660s 混了兩次 attempt，所以往前改取 5a0d66b6。

## 本機 hook 證據：外部工具的 hooks ≠ lefthook（#300）

`git commit` / `git push` 成功，不代表 `lefthook.yml` 的 `gate-fast` / `gate-local` 跑過：git 只執行 active `core.hooksPath` 底下**同名**的 hook。有些 worktree 工具會把 `core.hooksPath` 指向外部工具設定的 hooks 目錄；那個目錄沒有呼叫 lefthook 的 `pre-commit` / `pre-push` 時，`task tools:hooks` 裝的 lefthook 不會被觸發。

### 1. 先驗證 hook 有沒有真的掛上

```bash
git config --show-origin --get core.hooksPath   # 空 = 預設 .git/hooks；有值 = 看來源檔與路徑
ls -l "$(git rev-parse --git-path hooks)"       # 預設路徑
ls -l "$(git config --get core.hooksPath)"      # 有設 hooksPath 時看這個
```

要看到 `pre-commit` / `pre-push` 且內容呼叫 lefthook（`grep -l lefthook <hook>`），才能說 lefthook 掛上。找不到就視為**沒掛上**。外部工具的 hooks 與 Claude Code 的 `.claude/settings.json` hooks（`PostToolUse` / `Stop`）也各自獨立，不能互相當證據。

### 2. 沒掛上時：在 exact head 手動跑門檻

在要回報的 commit（`git rev-parse HEAD`）上跑 `task gate-local`（commit 前的檔案檢查用 `task gate-fast FILE=…`），回報要留命令、exit code 與輸出摘要。措辭固定：

| 情況 | 可以寫 | 不可以寫 |
|---|---|---|
| lefthook 掛上，hook 跑過（有 hook 輸出） | lefthook 通過 | — |
| 沒掛上，手動跑 gate 且 exit 0 | **手動 gate 通過，hook 未執行**（附 head SHA、命令、exit code） | lefthook 通過、hooks 通過 |
| 沒掛上，沒跑 gate | 本機 gate 未執行 | 任何「通過」 |

範例：

```text
head: 0b95a126…（git rev-parse HEAD）
core.hooksPath: <外部工具的 hooks 目錄>（file:…/.git/config）；hooks 目錄無 pre-commit / pre-push
$ task gate-local → exit 0（check-gen-fresh 乾淨、buf lint 乾淨、affected modules go test -race ok）
結論：手動 gate 通過，hook 未執行
```

### 3. 每個 head 各自驗證

merge commit、rebase 後或任何新 head 都要在**該 head** 重驗，不沿用 parent 的結果。回報裡的 SHA 要與最後 push 的 head 一致。

### 4. 已由 exact-head CI 證明的不必重跑

CI 在 `refs/pull/N/merge` 上跑（見 `task merge-ready`），綠燈對得上目前 head 時，下列門檻不必本機重複：gen-freshness（含 TS）、`task lint`、work-sync、`go test -race`（test matrix）、coverage、build、helm、helm-kind、release-snapshot、web。哪些 job 實際執行取決於改動路徑（`scripts/ci-changes.sh`）；被跳過的 job 不是證據。本機手動 gate 的價值在於「push 前就知道」，**不取代** CI；CI 也無法證明本機 hook 曾經執行。

### 5. 不要繞過 hook

不用 `-c core.hooksPath=/dev/null`、`--no-verify` 跳過 hook，除非 lead 明確授權；授權時要在回報裡寫明被跳過的 commit 與理由。也不要為了讓 lefthook 跑起來去改全域 `core.hooksPath` 或外部工具設定的 hooks 目錄（會影響其他 worktree，也可能拿掉該工具的保護）；缺 hook 就走第 2 點手動跑。

### Claude-Session trailer

repo 沒有要求這個 trailer。
