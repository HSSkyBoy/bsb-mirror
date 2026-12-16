# SponsorBlock 相容 API 鏡像與獨立節點（Go + EdgeOne）

開源、零預設第三方上游的 B 站影片分段跳過 API 鏡像與獨立節點方案，包含 **Go 零依賴靜態獨立 VPS 持久層** 與 **Tencent EdgeOne 邊緣代理**（示範站：`bsb.nkbe.top`）。

本倉庫不內建任何第三方上游位址，未設定時不會主動連線外部站點。所有上游均由部署者透過環境變數或設定檔自行指定；留空時，VPS 端會直接以純本地模式運行。

---

## 搭配瀏覽器擴充功能

架設完成後，推薦搭配開源擴充功能 **[BiliFlashDrop（我將如閃電般空降）](https://chromewebstore.google.com/detail/biliflashdrop/bpheenkkpfbnibpaigfbpgpdgegicnlk)**（Chrome Web Store）使用：

* **自訂伺服器優先**：採用 GPL-3.0 開源、無廣告追蹤，預設不綁定任何第三方後端；安裝後在擴充功能「選項」中授權網域權限並填入你的自建節點位址即可連線。
* **完整分段與隱私機制**：支援自動跳過或靜音置入廣告、片頭片尾、求三連提醒，以及一鍵空降高能片段、進度條分段標記、UP 主白名單、本地關鍵字規則與片段提交／投票，查詢預設啟用 k-anonymity 保護觀看隱私。

---

## 元件與架構

倉庫拆成兩部分，可以單獨跑，也可以串在一起用：

1. **獨立 VPS 鏡像（Go 靜態二進位，零 CGO）**
   採用 Go 標準庫與純 Go SQLite 驅動（`modernc.org/sqlite`），編譯為單一靜態執行檔（Linux `amd64` / `arm64` 約 11–12 MiB），無需 Node.js、無需 gcc / CGO、可直接無痛接手舊版 `bsb-mirror.sqlite`。
   * **SQLite 讀寫分離與嚴格記憶體控制**：單一串行寫連線（`_txlock=immediate` + 寫入鎖定，徹底消除併發 `SQLITE_BUSY`）搭配 `query_only(ON)` 唯讀連線池；總頁快取嚴格控管在 `SQLITE_CACHE_SIZE_KB` 預算內，不會因連線數倍增撐爆小記憶體主機。
   * **預設 `SERVE_STRATEGY=local-first`**：優先本地 SQLite 秒回 + 背景 SWR（強 ETag `304`），不進行週期性 65,536 前綴全庫掃描；主站連不上時自動進入離線生存模式並支援本地寫入／投票。
2. **EdgeOne 邊緣代理（`functions/`）**
   部署在 Tencent EdgeOne Makers，負責邊緣快取（Cache API 顯式寫入，預設 20 分鐘、`stale-if-error=86400`）與多上游故障切換。未填任何上游環境變數時，`/api/*` 會直接回傳 `503 upstream_not_configured`。

```text
Client / BiliFlashDrop
        │
        ▼
[可選] EdgeOne Proxy (functions/_proxy.js)
  ├─ 邊緣快取 + 多上游故障切換
  ├──▶ [可選] BSB_PRIMARY_ORIGIN
  ├──▶ [可選] BSB_VPS_ORIGIN (bsb-mirror Go + SQLite)
  │             ├─ 讀寫連線池分離 + 按需 SWR / 單檔 Dump 同步
  │             ├─ 原生 archive/zip + CSV 串流離線灌庫／本地寫入與投票
  │             └─ 上游未設定或斷線時自動切回本地模式
  └──▶ [可選] BSB_FALLBACK_ORIGIN
```

---

## 部署 VPS 節點（Linux `x64` / `arm64`）

安裝腳本是純 POSIX `sh`，Debian / Ubuntu（dash）、Alpine（busybox ash）與 bash 都能直接執行：

* **執行檔**：從 GitHub Releases 下載對應架構的預編譯靜態執行檔並以 `checksums.txt` 驗證 SHA-256（可用 `GITHUB_MIRROR` 指定加速鏡像，或以 `BSB_BINARY` 傳入本地自編二進位）。
* **服務管理**：依序偵測 `systemd` → `OpenRC`（`/etc/init.d/bsb-mirror` 交由 `supervise-daemon` 自動拉起）→ 無 init 的容器改用內建看門狗腳本，三種環境統一用 `bsb-mirrorctl` 管理。
* **記憶體分級**：依系統 `MemTotal`／cgroup 上限自動設定 `GOMEMLIMIT`：小於 256 MiB 為 `64MiB`、256–511 MiB 為 `96MiB`、512–1024 MiB 為 `192MiB`、更大為 `384MiB`（systemd 同步設定 `MemoryMax`）。
* **日誌**：預設 `LOG_LEVEL=error`，只保留錯誤；OpenRC／看門狗單檔超過 5 MiB 自動輪替，systemd 交給 journald 並限流。

### 1. 一鍵安裝

互動安裝（問到上游網址時直接按 Enter 留空，就會以純本地離線模式安裝）：

```bash
curl -fsSL https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main/vps/install.sh | sh
```

Alpine 精簡系統可直接使用內建 `wget`；國內節點可搭配 `GITHUB_MIRROR`：

```bash
# 純本地離線模式
curl -fsSL https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main/vps/install.sh \
  | NON_INTERACTIVE=1 PORT=9867 sh

# 對接自行指定的上游（搭配 GitHub 下載加速）
curl -fsSL https://ghfast.top/https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main/vps/install.sh \
  | GITHUB_MIRROR="https://ghfast.top" UPSTREAM_PRIMARY="https://your-upstream.example.com" PORT=9867 sh
```

### 2. 管理指令（`bsb-mirrorctl`）

```bash
bsb-mirrorctl status                   # Init 類型、版本、運行狀態、RSS 記憶體、DB 大小與 /mirror 統計
bsb-mirrorctl logs                     # 即時查看日誌（systemd 走 journalctl，其餘為 logs/bsb-mirror.log）
bsb-mirrorctl start | stop | restart   # 啟停服務
bsb-mirrorctl sync --dump-url <url>    # 手動執行單檔 dump 同步，或明確指定 --start/--end / --full-crawl
bsb-mirrorctl import /path/db.zip      # 串流匯入 database.zip 或含 sponsorTimes.csv 的目錄
bsb-mirrorctl version                  # 查看執行檔版本與 commit
bsb-mirrorctl update                   # 下載新版執行檔與腳本並無痛升級（保留 config.env 與 data）
bsb-mirrorctl uninstall                # 移除服務（保留 /opt/bsb-mirror/data）
```

### 3. 從舊版 Node.js 部署（`v0.1.0`）無痛升級

* SQLite 資料表結構與 `meta` 鍵完全相容，既有的 `/opt/bsb-mirror/data/bsb-mirror.sqlite` 直接沿用。
* 既有 `config.env`（包含 `UPSTREAM_PRIMARY`、`PORT`、`SERVE_STRATEGY` 等）會完整保留，直接執行 `bsb-mirrorctl update` 或重跑安裝腳本即可切換為 Go 執行檔。
* 升級完成後，若曾透過安裝腳本下載可攜版 Node.js，可手動執行 `rm -rf /opt/bsb-mirror/runtime` 釋放約 95 MiB 磁碟空間。

### 4. Docker / Docker Compose 部署

映像發布於 `ghcr.io/hsskyboy/bsb-mirror`（支援 `linux/amd64`、`linux/arm64`）：

```bash
cp compose.yaml.example compose.yaml
cp compose.env.example .env
mkdir -p data import
docker compose up -d

# 離線灌庫
docker compose run --rm bsb-mirror import /import/database.zip
```

> 掛載時請掛整個 `/data` 目錄而非單獨掛 `.sqlite` 檔案，確保 WAL 模式下的 `-wal` / `-shm` 檔案不會留在容器臨時層。

自行建置映像：

```bash
docker build -t bsb-mirror .
# 國內環境可指定 Go 模組代理：
docker build \
  --build-arg GOPROXY=https://goproxy.cn,direct \
  --build-arg GOSUMDB=sum.golang.google.cn \
  -t bsb-mirror .
```

### 5. 反向代理（HTTPS）

**Caddy：**

```caddyfile
your-vps-domain.example.com {
    reverse_proxy 127.0.0.1:9867
}
```

**Nginx：**

```nginx
server {
    listen 443 ssl;
    listen [::]:443 ssl;
    # Nginx >= 1.25.1 可取消下一行註解啟用 HTTP/2
    # http2 on;
    server_name your-vps-domain.example.com;

    ssl_certificate     /path/to/fullchain.pem;
    ssl_certificate_key /path/to/privkey.pem;

    location / {
        proxy_pass http://127.0.0.1:9867;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout 15s;
    }
}
```

<details>
<summary>VPS 環境變數一覽（<code>/opt/bsb-mirror/config.env</code>）</summary>

| 變數 | 預設值 | 說明 |
| --- | --- | --- |
| `INSTALL_DIR` | `/opt/bsb-mirror` | 安裝目錄 |
| `HOST` | `::` | 監聽位址；`::` 同時接受 IPv6 與 IPv4，主機停用 IPv6 時自動退回純 IPv4 `0.0.0.0` |
| `PORT` | `9867` | HTTP 監聽埠 |
| `LOG_LEVEL` | `error`（安裝腳本）／`info`（直接執行） | `error`、`warn`、`info`、`debug` 或 `silent` |
| `GOMEMLIMIT` | 依記憶體自動設定 | Go GC 軟性記憶體上限（如 `96MiB`、`192MiB`） |
| `UPSTREAM_PRIMARY` | `""` | 上游位址；留空則純本地運行 |
| `NON_INTERACTIVE` | `0` | 設為 `1` 跳過互動詢問，直接讀環境變數 |
| `UPSTREAM_TIMEOUT_MS` | `5000` | 請求上游逾時（毫秒） |
| `SERVE_STRATEGY` | `local-first` | `local-first`（優先本地 SQLite + 背景 SWR）或 `upstream-first` |
| `CACHE_TTL_SEC` | `300` | 前綴快照背景刷新間隔（秒） |
| `KV_TTL_SEC` | `300` | `/api/overview` 等統計快取刷新間隔（秒） |
| `KV_MAX_ENTRIES` | `5000` | 帶查詢參數的統計快取**每個路徑**最多保留筆數（最小值 `100`）；固定路徑不受影響 |
| `KV_MAX_ENTRIES_CONTENT_LABELS` | `50000` | `/api/contentLabels?videoID=...` 的每路徑上限 |
| `SURVIVAL_WRITES` | `true` | 無上游或上游離線時是否允許本地提交與投票 |
| `SYNC_MODE` | `on-demand`（有 `SYNC_DUMP_URL` 時為 `dump`） | `on-demand`、`dump`、`once` 或 `off` |
| `SYNC_DUMP_URL` | `""` | 單檔 `database.zip` 下載位址；搭配 `SYNC_MODE=dump` 條件更新 |
| `SYNC_ENABLED` | `true` | `dump` / `once` 背景同步開關 |
| `SYNC_RATE_PER_SEC` | `2` | `once` / 手動前綴同步每秒請求數上限 |
| `SYNC_CONCURRENCY` | `1` | `once` / 手動前綴同步併發數（1–8） |
| `SYNC_INTERVAL_HOURS` | `24` | `dump` 模式每輪條件檢查間隔（小時） |
| `SYNC_SUPPLEMENTARY` | `false` | `once` / 手動同步是否包含 `videoLabels`、`lockCategories`、`portVideo` |
| `MIN_FREE_DISK_MB` | `512` | 可用磁碟低於此值（MiB）時暫停同步 |
| `SQLITE_CACHE_SIZE_KB` | `8000` | 寫連線與讀連線池共享的 SQLite 頁快取總預算（KiB） |
| `SQLITE_READ_CONNS` | `4` | 唯讀連線池上限（1–8）；多條讀連線平分剩餘頁快取預算 |
| `SQLITE_SYNCHRONOUS` | `NORMAL` | `NORMAL`、`FULL`、`EXTRA` 或 `OFF` |
| `SQLITE_WAL_AUTOCHECKPOINT` | `500` | 每累積多少頁自動將 `-wal` 合併回主庫 |
| `SQLITE_BUSY_TIMEOUT_MS` | `5000` | 等鎖逾時（毫秒） |
| `GITHUB_MIRROR` | `""` | GitHub Releases 與安裝腳本加速前綴（如 `https://ghfast.top`） |

</details>

---

## 部署 EdgeOne 邊緣代理

1. Fork 本倉庫，在 **Tencent EdgeOne Makers** 建立專案：
   * **Framework Preset**：`Other` / `None`
   * **Output Directory**：`public`
   * **Build / Install Command**：留空
2. 在 **Domain Management** 綁定網域（若 DNS 託管在 Cloudflare，建議切為 `DNS only` 灰雲）。
3. 到 **Settings -> Environment Variables** 至少填入一個上游位址，否則 `/api/*` 會回傳 `503 upstream_not_configured`。所有上游位址只在後台設定，不會進 Git 紀錄。

函式只掛載在 `/`、`/mirror` 與 `/api/*`，不會攔截 `/.well-known/` 憑證驗證路徑。

<details>
<summary>EdgeOne 環境變數一覽</summary>

| 環境變數 | 預設值 | 說明 |
| --- | --- | --- |
| `BSB_PRIMARY_ORIGIN` | `""` | 主要上游位址（如 `https://your-upstream.example.com`） |
| `BSB_VPS_ORIGIN` | `""` | 獨立 VPS 的 HTTPS 位址（如 `https://your-vps-domain.example.com`） |
| `BSB_FALLBACK_ORIGIN` | `""` | 末位備用上游位址（選填） |
| `BSB_UPSTREAMS` | `""` | 逗號分隔的 URL 清單；有填時會直接依序當成上游鏈 |
| `BSB_MIRROR_MODE` | `primary-first` | `primary-first` 或 `vps-first`（讀取優先走 VPS） |
| `BSB_WRITE_PRIMARY_FIRST` | `true` | `vps-first` 模式下，寫入請求是否仍優先送往 `BSB_PRIMARY_ORIGIN` |
| `BSB_ROOT_REDIRECT` | `""` | `/` 跳轉目標（留空且無 `BSB_PRIMARY_ORIGIN` 時回傳 JSON 狀態） |
| `BSB_UPSTREAM_TIMEOUT_MS` | `3000` / `5000` | 單次上游逾時（毫秒）；多上游可快取讀取預設 `3000` |
| `BSB_EDGE_CACHE_TTL_SEC` | `1200` | 唯讀端點邊緣快取秒數（預設 20 分鐘）；設 `0` 停用 Cache API 快取 |

</details>

---

## API、寫入與快取行為

* **相容端點**：`/api/skipSegments`（`?videoID=` 與 `/:prefix` 4–32 位前綴、`cid`、`categories`、`actionTypes`）、`/api/videoLabels`、`/api/lockCategories`、`/api/portVideo`、`/api/overview`、`/api/communityStats`、`/api/leaderboard`、`/api/contentLabels`、`/api/ready`、`/api/capabilities`、`/api/status`（含 `/api/status/uptime` 純文字數值回應，直接相容 PiliPlus 等客戶端狀態檢測）、`/mirror`。
* **提交與投票**：上游在線時，寫入請求（`POST /api/skipSegments`、`voteOnSponsorTime`）預設優先轉發給主伺服器；若未設上游或上游斷線（且 `SURVIVAL_WRITES=true`），會改存進本地 SQLite 並立刻在查詢結果合併生效（總票數 `<= -2` 自動隱藏）。本地寫入僅保留在當前節點，不會回推給上游。
* **EdgeOne 快取規則**：
  * 唯讀端點：函式以 Cache API 顯式寫入，預設 `s-maxage=1200`（20 分鐘，404 為 `300`）、`stale-while-revalidate=300, stale-if-error=86400`；命中/未命中以 `X-BSB-Cache: hit|miss` 標示，保留 `304 Not Modified`、`ETag` 與 CORS 標頭。
  * `/api/update`、寫入端點及帶有 `X-SKIP-CACHE: 1` 的請求：強制 `Cache-Control: no-store`。

---

## 資源佔用

| 項目 | 預估佔用 | 備註 |
| --- | --- | --- |
| 常駐記憶體（RSS） | ~10–25 MiB | 依記憶體自動設定 `GOMEMLIMIT`；SQLite 總頁快取嚴格封頂 8 MiB |
| 外部執行環境 | 0 MiB | 單一靜態執行檔（約 11–12 MiB），無需 Node.js 或 libc 相依 |
| SQLite 資料庫 | ~150–400 MiB | 65,536 前綴以 gzip (level 4) 壓縮儲存，空陣列不存 BLOB |
| 服務日誌 | <= 10 MiB | 單檔超過 5 MiB 自動輪替為 `.old` |

---

## 目錄結構與測試

```text
bsb-mirror/
├── cmd/bsb-mirror/            # Go CLI：serve / sync / import / version
├── internal/
│   ├── api/                   # HTTP 服務、斷路器、SWR、離線寫入與 /status
│   ├── importer/              # 原生 ZIP / CSV 16 分片串流匯入
│   ├── store/                 # 讀寫連線池分離的 SQLite 持久層（純 Go 驅動）
│   └── syncer/                # 條件 dump 同步、前綴同步、限速與磁碟保護
├── functions/                 # EdgeOne Edge Functions（JS）
│   ├── _proxy.js              # 轉發、快取策略、CORS 與上游鏈解析
│   ├── _proxy.test.mjs        # EdgeOne 單元測試
│   ├── index.js               # `/`
│   ├── mirror.js              # `/mirror`
│   └── api/[[default]].js     # `/api/*`
├── vps/
│   └── install.sh             # Linux 一鍵安裝／升級腳本（POSIX sh）
├── Dockerfile                 # 多階段靜態建置（CGO_ENABLED=0 -> Alpine）
├── compose.yaml.example
├── compose.env.example
├── edgeone.json               # EdgeOne Makers 設定
├── go.mod
└── go.sum
```

執行全部測試：

```bash
# Go 後端測試（含 race detector）
go test -race -count=1 ./...

# EdgeOne 邊緣代理測試
node --test functions/_proxy.test.mjs
```
