# Release

<sub>← [README](../README.md)</sub>

## Release（goreleaser + release-drafter）

**main 上 CI 綠了之後，有會影響成品的變更才發一版**（完整條件在 `release.yml` 檔頭的「When it releases」），沒有人手動打 tag（`.github/workflows/release.yml`，`workflow_run` 掛在 ci 後面；
`workflow_dispatch` 手動重跑要選 main，重跑的是目前的 main HEAD）。`workflow_run` 沒有 `paths-ignore`，所以 prepare 先自己 gate：拿該 commit 和
**上一個 tag** 做 diff（不是 parent commit——ci 對 main 是 cancel-in-progress，連續兩次 merge 只會觸發一次 release），
沒有任何檔案會進到 archive / image 就整條跳過（排除清單在 `scripts/releasable.sh`：docs、CI / hook / lint / `Taskfile.yml`、
`scripts/`、Helm chart、kind / compose 開發環境、tests 與 test-only 套件、`web/`（沒有 image 或 archive 帶它）；
step summary 會列出原因；archive 裡的 README 會停在上一版，可接受）。
`task release-gate` 在本機跑同一個腳本，merge 前就知道會不會發版，會的話再跑 `scripts/next-version.sh` 從 commit title 算 drafter 會給的版號（`!` → major、`feat` → minor、其餘 patch；main 上每個 commit 都是 squash 進來的 PR title，所以和 drafter 一致；例外是 `BREAKING CHANGE` footer 與 `test!:`，腳本算 major，drafter 只看 title 且先排除 `test`）。
**只發布 main 歷史上的 commit**（main 上這份 `release.yml`；條件與依據寫在它的檔頭）：`prepare` 有兩道檢查，都在跑任何 tree 裡的 script 之前，紅在哪一步就是哪一道。第一步要求這次 run 的 ref 是 `refs/heads/main`，手動觸發選了其他 branch 或 tag 會在這裡紅；checkout 後要求要發布的 commit 是 `origin/main` 的祖先。**這不是強制保證**：run 用的是它那個 ref 上的 workflow 檔（[GitHub docs：Workflows](https://docs.github.com/en/actions/concepts/workflows-and-actions/workflows)），所以在沒有這兩道檢查的 ref（加上檢查之前的 branch、現有的 `v*` tag）手動觸發，或檔案被有寫入權限的人改過，都不受限。

每個 PR 上另有一則 sticky comment 說同一件事（`.github/workflows/release-gate.yml` → `scripts/release-gate-pr.sh`：「merge 會發 vX.Y.Z（minor — feat: …）」或「不發版」、這個 PR 哪些檔會進 artifact、main 上從上一個 tag 起已經累積了什麼；版號用 PR title 當 squash commit 的 subject 算，retitle 會重算；純建議，不擋 PR，fork PR 不貼；release.yml 開的 chart PR 是 bot PR、`pull_request` 的 workflow 不會自己跑，所以它的 chart job 以 `workflow_dispatch -f pr=N` 補貼同一則；同一 PR 的 run 共用 concurrency group，只有 `pull_request` run 會取消進行中的 run，dispatch 排在後面，否則 approve 後啟動的 `pull_request` run 會被 dispatch 取消、PR 頁面顯示 `comment` 失敗）。`workflow_dispatch` 不過這個 diff gate（上面兩道 main 檢查照跑）：

| job | 做什麼 |
|---|---|
| prepare | gate 過了才跑 release-drafter：依 merge 進來的 PR title 分類（`when.conventional`，不用 label）產 draft release `vX.Y.Z`；版號：`!` → major、`feat` → minor、其餘 patch，`test:` 不進 notes |
| （labeler.yml） | 不在 release 鏈上：`pull_request` 跑 release-drafter 的 autolabeler，依 title 的 type 貼 `feature` / `fix` / `refactor` / `test` / `documentation` / `ci` / `breaking`，依路徑貼 `proto` / `web` / `helm` / `platform`。Dependabot 觸發的 run 與 fork 的 PR 略過（job 層 `if:` skip，兩者拿到的 `GITHUB_TOKEN` 是唯讀）；判斷的是觸發 run 的 actor（`github.actor`），不是 PR 作者，有人在同 repo 的 Dependabot PR 上 push 或改 title 時，job 仍會執行（不被 skip）。純顯示，版號不看它 |
| build | 在該 commit 本地打 tag（不 push，goreleaser 需要）→ `goreleaser release`：archives 掛上那份 draft（`use_existing_draft` + `keep-existing`，notes 保留）、三個 multi-arch image 推 `ghcr.io/blackhorseya/x-monorepo/{rpc,worker,migrate}:X.Y.Z`（非 prerelease 另打 `latest`）。三個 image 都附 SBOM（SPDX）+ SLSA provenance attestation，並由 cosign keyless 以 digest 簽名（job 有 `id-token: write`，certificate 的 identity 是這個 workflow）；`checksums.txt` 也簽（cosign v3 的 Sigstore bundle `checksums.txt.sigstore.json` 掛上 release，簽章 + certificate + Rekor entry 一個檔）；cosign 釘在 v3.1.4（`cosign-installer` 的 `cosign-release`，build / verify / release-snapshot 三處要相同）——v3.0.6 遇到 Rekor 回 409「equivalent entry already exists」整個簽章就失敗（v0.36.0 第一次嘗試，#195：client 重送了 Rekor 已寫入的 POST），v3.1.4 的 sigstore-go v1.3.0 會改取那筆既有 entry（Rekor v1；v2 的 409 上游仍未處理，見 #215 與下面的 Rekor v2 canary）；`checksums.txt` 的簽章由 `.goreleaser.yaml` 的 `signs` 直接呼叫 `cosign sign-blob --bundle=… --yes`，v2 的 409 沒有保護，由下面的 Rekor v2 canary 預警；goreleaser 之後、attest 與發布之前，build job 的一步先檢查 `bin/dist/checksums.txt.sigstore.json` 存在、非空，再用 `cosign verify-blob`（identity 取 `https://github.com/$GITHUB_WORKFLOW_REF`，與簽章當下的 certificate 同值）驗過，失敗就讓 build 紅、publish 不跑（goreleaser v2 對缺檔只警告、不查大小，cosign 回 0 也可能沒寫 bundle；這一步取代被刪的 wrapper 的空 bundle 檢查並多驗簽章）；archive 與 `checksums.txt` 另由 `actions/attest-build-provenance` 寫一份 GitHub artifact attestation（SLSA provenance，存在 repo 的 Attestations，`gh attestation verify` 驗——cosign 蓋 image 與 checksums，這份補每個 archive 是哪一次 run 做的） |
| publish | `gh release edit --draft=false --target <sha>`：GitHub 建 tag、標 latest。image 已經在 registry，release 一出現就能拉 |

```bash
task release-check      # 驗 .goreleaser.yaml
task release-snapshot   # 本機 dry run：每個 app × linux/darwin × amd64/arm64 → bin/dist，不做 image、不簽名、不 publish
```

**簽章 dry-run（不發版就跑真實 keyless 簽章，#262）**：`release-snapshot` 跳過 `sign`，真實的 Fulcio / Rekor 路徑原本要到下一次正式 release 才第一次跑到。
`.github/workflows/sign-dry-run.yml` 補這一段：goreleaser `--snapshot --skip=docker,publish`（**不** skip `sign`），`checksums.txt` 經 `.goreleaser.yaml` 的 `signs` 用 job 的 OIDC token 真的簽出 `checksums.txt.sigstore.json`，同一個 job 接著 `cosign verify-blob --bundle` 驗，簽或驗失敗 job 就紅。
不推 image、不建 tag / release / draft，權限只有 `contents: read` + `id-token: write`，位於 `.github/` 底下，所以不進 `scripts/releasable.sh`、不影響 `next-version.sh`。
用法：GitHub → Actions → sign-dry-run → Run workflow（`gh workflow run sign-dry-run.yml --ref main`；dispatch 要求這個 workflow 檔在 main 上）；改到 `.goreleaser.yaml`、`.github/workflows/release.yml`（pin 住 cosign 版本）、`scripts/best-effort.sh`（pin 步驟 source 它）或這個 workflow 的同 repo PR 也會自動跑（fork 與 Dependabot 的 PR 拿不到 id-token，直接略過）。
驗證的 identity 是**這個 workflow 自己**（`https://github.com/$GITHUB_WORKFLOW_REF`，issuer `https://token.actions.githubusercontent.com`），不是下面 Verify 區塊的 `release.yml@refs/heads/main`；cosign 版本讀 `release.yml` 的 `cosign-release`，不多一處要對齊的釘版。
不對真實 Rekor 製造衝突；每跑一次會在公開的 Rekor 留下一筆 entry。

**驗證**（release notes 的 Verify 區塊也有同一組指令；package 是 public，不用 login）：

```bash
ID='https://github.com/blackhorseya/x-monorepo/.github/workflows/release.yml@refs/heads/main'
ISS=https://token.actions.githubusercontent.com
cosign verify --certificate-identity "$ID" --certificate-oidc-issuer "$ISS" ghcr.io/blackhorseya/x-monorepo/rpc:X.Y.Z
cosign verify-blob --certificate-identity "$ID" --certificate-oidc-issuer "$ISS" --bundle checksums.txt.sigstore.json checksums.txt
gh attestation verify x-monorepo_X.Y.Z_linux_amd64.tar.gz --repo blackhorseya/x-monorepo   # archive 的 SLSA provenance（任何 artifact 檔都行，含 checksums.txt）
docker buildx imagetools inspect ghcr.io/blackhorseya/x-monorepo/rpc:X.Y.Z --format '{{ json .SBOM }}'   # 或 .Provenance
```

`deployments/docker/Dockerfile` 只 COPY 預先 cross-compile 好的 binary 到 `distroless/static:nonroot`（有 CA certs、無 shell；
healthcheck 從外面打 `/api/readyz`）。兩個 binary 都吃 SIGTERM 做 graceful shutdown（rpc：readyz 先 503 → drain，見 README 的 server 一節；worker：in-flight handler 跑完才停，見 README 的 Events 一節），
部署的 grace period 要大於 `http.shutdown_delay + http.shutdown_timeout`（rpc）/ 18s（worker：8s drain + 10s router close）——Helm chart 把這兩個數字算死（下一節）。Binary 用 `-X` 把版本寫進 `pkgs/platform/buildinfo`，OTel resource 的 `service.version` 就是它；六個 binary 都吃 `--version`，rpc 的 `server listening` 與 worker 的 `worker started` log 帶 `version` / `commit`，rpc 另有 `GET /api/version`
（`go build` 直接跑的是 `dev`）。CI 的 `release-snapshot` job 跑 `task release-check release-snapshot`；PR 上只有 `scripts/ci-changes.sh` 給 `run_release_snapshot=true` 時才跑（改到 `.goreleaser.yaml`、`deployments/docker/Dockerfile*`、`.dockerignore`、`release.yml`、`go.mod`／`go.sum`／`go.work`／`go.work.sum`，或 `ci.yml`、`.github/actions/`、`Taskfile.yml`、`scripts/`；main 的 push 與手動 dispatch 另依 [ci.md](ci.md) 的 `classify` 步驟），跑到時，這個 job 走得到的 release 設定錯誤在 merge 前就會紅（`task release-snapshot` 不做 image、不簽名、不 publish；job 也用同一個 cosign-installer 裝 cosign 跑 `scripts/cosign-smoke.sh`：拿 `.goreleaser.yaml` 的 `signs` args 配臨時 key 簽一次、驗一次，再用確定性的 RSA key 對同一個 artifact 簽第二次，重現 Rekor 的 equivalent-entry 409，要求仍簽得出、bundle 驗得過（簽章 + log inclusion）——PR 的 CI 在合併前不會執行到它對 release.yml 的改動（`workflow_run` 用的是 default branch 上的檔案，依據見該檔檔頭），v0.26.0 前兩次就是 action tag 不存在、cosign v3 flag 變了這種 PR CI 看不到的錯；`actions-resolve` job 另用 `scripts/actions-resolve.sh` 確認 `.github` 裡每個 `uses:` 的 ref 真的存在），`release-snapshot` 還跑 `scripts/rekor-v2-canary.sh`（#215）：用同一個 cosign 對全新的 `TUF_ROOT` 做 `cosign initialize`，讀它預設的 signing config（`signing_config*.json`），`rekorTlogUrls` 只要有任何一筆 `majorApiVersion` 不是 1 就紅（看欄位不看 URL；v2 與未知版本都算），訊息指回 #215 與處理選項（在 sign-blob 與每個 `cosign sign` 呼叫加上 409 的處理、cosign 釘在預設仍是 v1 的版本、或明確指定 v1 的 signing config）。TUF 或 config 讀不到（`cosign initialize` 重試 3 次）、或讀到的不是「一份 JSON、`rekorTlogUrls` 為非空的物件陣列」（空檔、空白檔、`{}`；`cosign initialize` 抓不到 signing config 只會 warning，jq 對零輸入也回 0）一律 fail-closed——跳過會在最看不見的時候變綠，且旁邊的 smoke 打不到 Rekor 時本來就紅；訊息會註明是網路或 sigstore 故障、不是 v2 的發現。正例就是這一步對真實預設 config 變綠。`release.yml` 單獨改動（例如升 `cosign-release`）也會跑 `release-snapshot`（`scripts/ci-changes.sh` 的 release 區）。sigstore 切預設走 TUF root，repo 沒有 commit，所以另有 `.github/workflows/rekor-canary.yml` 每週一 03:17 UTC（與手動 dispatch）跑同一支，cosign 版本取自 `release.yml` 的 `cosign-release`（不多一處要對齊的釘版）；排程失敗時會開（或在既有的那張下留言）標題為 `rekor-canary: …` 的 issue，repo 的 watcher 收得到通知，最後編輯 cron 那行的人也會收到 GitHub 的失敗信；排程 workflow 在 repo 60 天沒活動後會被 GitHub 停用（發版算活動）。canary 紅了不要 rerun release：先處理 #215。release 的 build job 也共用它的 Go cache（`cache-scope: release-snapshot`），cross-compile 不用冷啟。
發布之後 release.yml 的 `verify` job 跑 `scripts/release-verify.sh vX.Y.Z`（`task release-verify -- vX.Y.Z` 本機同一支）：把 release notes 的 Verify 區塊真的跑一遍——下載 archives 對 checksums.txt、`cosign verify-blob --bundle`、`gh attestation verify`、三個 image 的 `cosign verify`——簽名或 attestation 壞了 release run 就紅，不用等人手動驗。
用 `GITHUB_TOKEN` publish 的 release 不會觸發其他 workflow 的 `push: tags` / `release` event（GitHub 防遞迴），要接部署就像
release.yml 那樣用 `gh workflow run` 明確 dispatch。第一次 push 到 ghcr 的 package 是 private，三個 package（rpc / worker / migrate）都已在 GitHub → Packages 改成 public；chart 引用的 tag 必須是 CI 當下已經存在的版本（chart 的 `appVersion`）（新 app 的 image 第一次 push 後要再改一次：Package settings → Danger Zone → Change visibility）。
