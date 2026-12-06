# BSB Mirror

通用、開源、零預設第三方上游的 BilibiliSponsorBlock 相容鏡像與獨立節點方案（示範站：`bsb.nkbe.top`）。

> **中立設計原則**：本倉庫**不內建任何第三方服務位址**，也不會在未設定的情況下自動連線任何外部站點。所有上游伺服器位址均須由部署者透過環境變數、安裝互動輸入或設定檔自行指定；若留空，VPS 端將以**純本地離線模式**獨立運行。任何人皆可直接 Fork 本倉庫並填入自己的網域與上游位址來架設鏡像。

---

## 架構與三種部署方式

本倉庫同時包含兩套可獨立運行、亦可串接組合的元件：

1. **邊緣快取代理層（`functions/`，適用 Tencent EdgeOne Makers）**
   - 面向訪客提供短時邊緣快取（`s-maxage=60`、`stale-if-error=86400`）與多上游自動故障切換。
   - **未設定環境變數時不會連線任何上游**（`/api/*` 回傳 `503 upstream_not_configured`）。
2. **獨立持久 VPS 鏡像層（`vps/`，適用任意 Linux / Debian 12 VPS 或精簡容器）**
   - 零第三方依賴（僅使用 Node.js 22+ 內建 `node:sqlite` + `node:http`），可獨立提供完整 API 服務與本地 SQLite 寫入／投票。
   - 支援三種用法：
     - **純獨立 VPS 節點（無任何上游）**：留空 `UPSTREAM_PRIMARY`，透過 `bsb-mirrorctl import` 匯入公開 CSV/`.zip` 資料庫，或直接作為全新社群節點獨立讀寫。
     - **上游同步 + 斷線生存 VPS 節點**：填入你自行指定的 `UPSTREAM_PRIMARY`，平時背景限速同步全庫 65,536 個前綴（強 ETag `304` 增量更新）；上游斷線時自動切入生存模式繼續服務。
     - **EdgeOne + VPS 雙層高可用**：在 EdgeOne 設定 `BSB_VPS_ORIGIN` 指向你的 VPS，搭配可選的 `BSB_PRIMARY_ORIGIN` / `BSB_FALLBACK_ORIGIN`，達成邊緣加速 + 抗主站斷線。

```text
  Client / Extension
         │
         ▼
  [可選] EdgeOne Edge Proxy (例如 bsb.nkbe.top / functions/_proxy.js)
   ├─ 邊緣快取 (s-maxage=60, stale-if-error=86400)
   └─ 多上游故障切換（全數由部署者環境變數自行填入）
        ├──▶ [可選] BSB_PRIMARY_ORIGIN (由部署者自行填寫)
        ├──▶ [可選] BSB_VPS_ORIGIN     (獨立 VPS: vps/server.mjs + SQLite)
        │             ├─ 本地 SQLite 65,536 前綴 gzip 快照
        │             ├─ 支援離線 CSV/ZIP 灌庫與本地寫入/投票
        │             └─ 上游未設定或斷線時自動以本地模式獨立運行
        └──▶ [可選] BSB_FALLBACK_ORIGIN (由部署者自行填寫)
```

---

## 核心特性

### EdgeOne 邊緣代理（`functions/_proxy.js`）
- **多上游故障切換**：支援 `primary-first`（預設）與 `vps-first` 模式；在 `vps-first` 模式下讀取優先走 VPS，寫入預設仍優先送往 `BSB_PRIMARY_ORIGIN`（可由 `BSB_WRITE_PRIMARY_FIRST` 控制）。也可使用 `BSB_UPSTREAMS` 逗號分隔清單自訂任意數量的上游節點。
- **快取契約控制**：
  - 唯讀查詢（`/api/skipSegments*`、`/api/lockCategories*`、`/api/videoLabels*`、`/api/portVideo*`、`/api/segmentInfo`、`/api/searchSegments`、`/api/contentLabels*`、`/api/overview`、`/api/communityStats`、`/api/leaderboard`）：設定 `s-maxage=60`（404 為 `30`）、`stale-while-revalidate=120, stale-if-error=86400`。
  - `/api/update`、寫入介面，以及帶有 `X-SKIP-CACHE: 1` 的請求：強制 `Cache-Control: no-store`。
  - 完整保留 `304 Not Modified`、`ETag` 與 CORS 標頭。
- **SSL 驗證相容**：僅對 `/`、`/mirror`、`/api/*` 掛載函式，不攔截 `/.well-known/` 憑證驗證路徑。

### 獨立持久 VPS 鏡像（`vps/`）
- **零外部套件膨脹**：純 Node.js 22+ 內建模組實作，**無需 Docker、PostgreSQL、Redis 或 `npm install`**。
- **低配容器友善**：
  - 同時相容 `systemd` 與無 init 系統的精簡容器（自動啟用 `supervisor.sh` 看門狗與 5 MiB 日誌輪替）。
  - 預設限制 `NODE_OPTIONS=--max-old-space-size=160`、SQLite `cache_size=-8000`（約 8 MiB）、`mmap_size=0`、`WAL` 自動截斷檢查點，並內建 `MIN_FREE_DISK_MB=512` 磁碟空間保護。
- **可選的背景增量同步（`vps/sync.mjs`）**：
  - 僅在部署者明確設定 `UPSTREAM_PRIMARY` 時啟用；以限速（預設 `6 req/s`、`concurrency=2`）與斷點續傳游標輪詢 `0000`–`ffff` 前綴，並自動剝離弱 ETag 前綴 `W/` 以觸發 `304 Not Modified`。
- **完整 API 與本地生存寫入（`vps/server.mjs`）**：
  - 相容 `/api/skipSegments`（`?videoID=` 與 `/:prefix` 4–32 位前綴、`cid`、`categories`、`actionTypes`）、`/api/videoLabels`、`/api/lockCategories`、`/api/portVideo`、`/api/overview`、`/api/communityStats`、`/api/leaderboard`、`/api/ready`、`/api/capabilities`、`/api/status`、`/mirror`。
  - 無上游或上游斷線時，`POST /api/skipSegments` 與 `voteOnSponsorTime`（`SURVIVAL_WRITES=true`）會直接寫入本地 SQLite 並於查詢立即合併生效（總票數 `<= -2` 自動隱藏）。
- **離線 CSV / `.zip` 灌庫（`vps/import-csv.mjs`）**：串流分片匯入 `sponsorTimes.csv` 與 `lockCategories.csv`，低記憶體佔用。

---

## 資源佔用預估（Debian 12 / 2 GiB RAM 基準）

| 項目 | 預估佔用 | 備註 |
| --- | --- | --- |
| 常駐記憶體（RSS） | ~35–70 MiB | `--max-old-space-size=160` + SQLite 8 MiB 快取限制 |
| 執行環境（Node.js） | 0 或 ~95 MiB | 系統已有 Node >= 22.5 時沿用；否則自動下載 `.tar.gz` 到 `/opt/bsb-mirror/runtime` |
| SQLite 資料庫 | ~150–400 MiB | 65,536 前綴快照以 gzip (level 4) 壓縮儲存，空陣列不存 BLOB |
| 服務日誌 | <= 10 MiB | 單檔超過 5 MiB 自動輪替為 `.old` |

---

## 一鍵搭建獨立 VPS 鏡像（Debian 12 / Linux `x64` & `arm64`）

### 1. 執行安裝腳本

安裝腳本會互動詢問你要對接的上游網址；**直接按 Enter 留空即以純本地離線模式安裝**（不會連線任何外部站點）：

```bash
curl -fsSL https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main/vps/install.sh | bash
```

也可以在執行前透過環境變數直接指定（適合自動化部署）：

```bash
# 範例 A：純本地離線模式（不對接任何上游）
NON_INTERACTIVE=1 PORT=9876 \
  curl -fsSL https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main/vps/install.sh | bash

# 範例 B：對接你自己指定的上游伺服器
UPSTREAM_PRIMARY="https://your-upstream.example.com" PORT=9876 \
  curl -fsSL https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main/vps/install.sh | bash
```

<details>
<summary>安裝與執行期環境變數說明（/opt/bsb-mirror/config.env）</summary>

| 變數 | 預設值 | 說明 |
| --- | --- | --- |
| `INSTALL_DIR` | `/opt/bsb-mirror` | 安裝目錄 |
| `HOST` | `0.0.0.0` | 監聽位址 |
| `PORT` | `9876` | HTTP 監聽埠 |
| `UPSTREAM_PRIMARY` | `""`（空） | 部署者自行指定的上游位址；留空則純本地運行 |
| `NON_INTERACTIVE` | `0` | 設為 `1` 時跳過互動詢問，直接採用環境變數 |
| `UPSTREAM_TIMEOUT_MS` | `5000` | VPS 請求上游逾時（毫秒） |
| `SERVE_STRATEGY` | `local-first` | `local-first`（優先本地 SQLite + 背景 SWR）或 `upstream-first` |
| `CACHE_TTL_SEC` | `300` | 前綴快照背景刷新間隔（秒） |
| `KV_TTL_SEC` | `300` | `/api/overview` 等統計快取刷新間隔（秒） |
| `SURVIVAL_WRITES` | `true` | 無上游或上游離線時是否允許本地提交與投票 |
| `SYNC_ENABLED` | 依 `UPSTREAM_PRIMARY` 自動決定 | 有填上游時預設 `true`，留空則為 `false` |
| `SYNC_RATE_PER_SEC` | `6` | 背景同步每秒請求數上限 |
| `SYNC_CONCURRENCY` | `2` | 背景同步併發數 |
| `SYNC_INTERVAL_HOURS` | `12` | 每輪全庫增量同步間隔（小時） |
| `SYNC_SUPPLEMENTARY` | `true` | 是否同步 `videoLabels`、`lockCategories`、`portVideo` |
| `MIN_FREE_DISK_MB` | `512` | 可用磁碟低於此值（MiB）時自動暫停同步 |
| `NODE_VERSION` | `22.14.0` | 無系統 Node 22+ 時下載的可攜式 Node 版本 |
| `NODE_MIRROR` | `https://nodejs.org/dist` | Node.js `.tar.gz` 下載鏡像源 |

</details>

### 2. 日常管理命令（`bsb-mirrorctl`）

```bash
bsb-mirrorctl status                   # 查看運行狀態、RSS 記憶體、DB 大小與 /mirror 即時統計
bsb-mirrorctl logs                     # 即時追蹤日誌
bsb-mirrorctl start | stop | restart   # 啟停服務（自動適配 systemd 或容器看門狗）
bsb-mirrorctl sync                     # 手動執行一輪同步（需先設定 UPSTREAM_PRIMARY）
bsb-mirrorctl import /path/db.zip      # 從 database.zip 或含 sponsorTimes.csv 的目錄離線灌庫
bsb-mirrorctl uninstall                # 停止並移除服務（保留 /opt/bsb-mirror/data 資料）
```

### 3. 套用 HTTPS 反向代理

**Caddy（推薦，自動申請憑證）：**

```caddyfile
your-vps-domain.example.com {
    reverse_proxy 127.0.0.1:9876
}
```

**Nginx：**

```nginx
server {
    listen 443 ssl http2;
    server_name your-vps-domain.example.com;

    location / {
        proxy_pass http://127.0.0.1:9876;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout 15s;
    }
}
```

---

## EdgeOne Makers 部署與設定（Fork 自建指南）

1. Fork 本倉庫到你的 GitHub 帳號，並在 **Tencent EdgeOne Makers** 建立專案：
   - **Framework Preset**：`Other` / `None`
   - **Output Directory**：`public`
   - **Build / Install Command**：留空
2. 在 EdgeOne **Domain Management** 綁定你自己的自訂網域（例如 `bsb.nkbe.top` 或 `mirror.example.com`，若使用 Cloudflare DNS 建議設為 `DNS only` 灰雲）。
3. **務必在專案 Environment Variables 填入至少一個上游位址**，否則 `/api/*` 會回傳 `503 upstream_not_configured`：

| 環境變數 | 預設值 | 說明 |
| --- | --- | --- |
| `BSB_PRIMARY_ORIGIN` | `""`（空） | 主要上游位址（由你自行填寫，例如 `https://your-upstream.example.com`） |
| `BSB_VPS_ORIGIN` | `""`（空） | 你的獨立 VPS HTTPS 位址（例如 `https://your-vps-domain.example.com`） |
| `BSB_FALLBACK_ORIGIN` | `""`（空） | 末位備用上游位址（選填） |
| `BSB_UPSTREAMS` | `""`（空） | 若設定逗號分隔 URL 清單，將直接依序作為上游鏈使用 |
| `BSB_MIRROR_MODE` | `primary-first` | `primary-first` 或 `vps-first`（讀取優先 VPS） |
| `BSB_WRITE_PRIMARY_FIRST` | `true` | 在 `vps-first` 模式下，寫入請求是否仍優先嘗試 `BSB_PRIMARY_ORIGIN` |
| `BSB_ROOT_REDIRECT` | `""`（空） | 根路徑 `/` 跳轉目標（選填；未填且無 `BSB_PRIMARY_ORIGIN` 時回傳 JSON 狀態） |
| `BSB_UPSTREAM_TIMEOUT_MS` | `3000` / `5000` | 單次上游請求逾時（毫秒）；多上游可快取讀取預設 `3000` |

> **上線前提醒**：因為程式碼不內建預設上游，所有上游網址一律在 **EdgeOne Makers 後台 -> Settings -> Environment Variables** 填寫（不會進到任何 Git 歷史）。若未設定任何上游即部署，`/api/*` 會回傳 `503 upstream_not_configured`。

---

## 倉庫檔案結構一覽

```text
bsb-mirror/
├── edgeone.json                  # EdgeOne Makers 專案設定（Node 22、無建置步驟、靜態輸出 public）
├── public/.gitkeep               # EdgeOne 靜態輸出佔位目錄
├── functions/                    # EdgeOne Edge Functions（邊緣快取 + 多上游故障切換）
│   ├── _proxy.js                 # 核心請求轉發、快取策略、CORS 與上游鏈解析
│   ├── index.js                  # 根路徑 `/` 處理
│   ├── mirror.js                 # `/mirror` 狀態端點
│   └── api/[[default]].js        # `/api/*` 路由轉發（不攔截 /.well-known/）
└── vps/                          # 獨立 VPS 鏡像與離線 SQLite 引擎（零第三方依賴）
    ├── db.mjs                    # SQLite (node:sqlite) + gzip 壓縮快照、本地分段與投票儲存
    ├── sync.mjs                  # 可斷點續傳全庫同步器（強 ETag 304、限速、磁碟保護）
    ├── import-csv.mjs            # 串流分片離線匯入 sponsorTimes.csv / lockCategories.csv / .zip
    ├── server.mjs                # HTTP 服務、斷路器、SWR 快取與離線生存模式寫入
    ├── install.sh                # Debian 12 / Linux 一鍵安裝腳本（相容 systemd 與無 init 容器）
    └── test.mjs                  # node:test 單元與整合測試
```

## 執行自動化測試

```bash
node --test vps/test.mjs
```
