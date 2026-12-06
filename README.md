# BSB Mirror (`bsb.nkbe.top`)

專為 [BilibiliSponsorBlock / ReBSB](https://github.com/BilibiliSponsorBlock/server) 設計的**雙層高可用鏡像架構**，由「Tencent EdgeOne Makers 邊緣加速層」與「獨立持久 VPS SQLite 鏡像層」組成，確保即使 ReBSB 主站完全離線，客戶端（例如 BiliFlashDrop）仍可正常查詢、提交與投票。

---

## 架構概覽

```text
  Client / BiliFlashDrop
            │
            ▼
  EdgeOne Edge Proxy (bsb.nkbe.top / functions/_proxy.js)
   ├─ 邊緣短時快取 (s-maxage=60, stale-if-error=86400)
   └─ 多上游自動故障切換 (5xx / 逾時自動切下一節點)
        ├──▶ [1] Primary Origin (https://bsb.prts.cc)
        ├──▶ [2] Independent VPS Mirror (BSB_VPS_ORIGIN -> vps/server.mjs + SQLite)
        │          ├─ 本地全庫 65,536 前綴 gzip 快照
        │          ├─ 主站存活時背景增量同步 (強 ETag 304)
        │          └─ 主站斷線自動進入「生存模式」：本地照常讀寫與投票
        └──▶ [3] Fallback Origin (https://bsb.mugendaimewtype.com)
```

### 為什麼不能只靠 EdgeOne 反代？

1. **無伺服器代理沒有持久化資料庫**：EdgeOne 邊緣快取預設僅保存 60 秒（`stale-while-revalidate=120`），主站斷線後短時間內未命中的影片請求就會開始回傳 `502`。
2. **既有的公開備用域名實為同一後端**：經實測 `bsb.prts.cc` 與 `bsb.mugendaimewtype.com` 的 `/api/status` 回傳同一個後端容器 `hostname`，主站容器掛掉時兩者會同時不可用。
3. **掛載獨立 VPS 層後的效果**：一旦設定 `BSB_VPS_ORIGIN`，主站發生 5xx 或逾時（預設 `3000ms`）時，EdgeOne 會自動切換到你的 VPS 節點；VPS 內建斷路器自動切換為**生存模式（Survival Mode）**，從本地 SQLite 繼續提供所有查詢，並允許本地提交與投票立即生效。

---

## 核心特性

### 1. EdgeOne 邊緣加速層（`functions/_proxy.js`）
- **多上游故障切換**：支援 `primary-first`（預設）與 `vps-first` 模式；在 `vps-first` 模式下讀取優先走 VPS，寫入預設仍優先送往主站（可由 `BSB_WRITE_PRIMARY_FIRST` 控制）。
- **嚴格區分快取契約**：
  - 唯讀查詢（`/api/skipSegments*`、`/api/lockCategories*`、`/api/videoLabels*`、`/api/portVideo*`、`/api/segmentInfo`、`/api/searchSegments`、`/api/contentLabels*`、`/api/overview`、`/api/communityStats`、`/api/leaderboard`）：設定 `s-maxage=60`（404 為 `30`）、`stale-while-revalidate=120, stale-if-error=86400`。
  - `/api/update`、寫入介面，以及帶有 `X-SKIP-CACHE: 1` 的請求：強制 `Cache-Control: no-store`。
  - 完整保留 `304 Not Modified` 與 `ETag` 回應及 CORS 標頭。
- **SSL 驗證相容**：僅對 `/`、`/mirror`、`/api/*` 掛載函式，不攔截 `/.well-known/` 憑證驗證路徑。

### 2. 獨立持久 VPS 鏡像層（`vps/`）
- **零第三方依賴**：僅使用 Node.js 22+ 內建 `node:sqlite`、`node:http`、`node:zlib`、`node:crypto`，**無需 Docker、PostgreSQL、Redis 或 `npm install`**。
- **針對低配精簡容器調校**：
  - 支援有 `systemd` 的標準 VPS，也支援無 init 系統的精簡容器（例如 `Init System: Unknown` 的 Debian 12 容器，自動啟用 `supervisor.sh` 看門狗與 5 MiB 日誌輪替）。
  - 預設限制 `NODE_OPTIONS=--max-old-space-size=160`、SQLite `cache_size=-8000`（約 8 MiB）、`mmap_size=0`、`WAL` 自動截斷檢查點，並內建 `MIN_FREE_DISK_MB=512` 剩餘磁碟保護。
- **全庫溫和同步與強 ETag `304`**：
  - `vps/sync.mjs` 以限速（預設 `6 req/s`、`concurrency=2`）與斷點續傳游標輪詢 `0000`–`ffff` 共 65,536 個前綴與統計端點。
  - 發出 `If-None-Match` 前自動剝離 `bsb-server` 回傳的弱 ETag 前綴 `W/`，使上游正確回傳 `304 Not Modified`。
- **完整 API 與生存模式寫入**：
  - 完整實作 `/api/skipSegments`（支援 `?videoID=` 與 `/:prefix` 4–32 位前綴、`cid`、`categories`、`actionTypes`）、`/api/videoLabels`、`/api/lockCategories`、`/api/portVideo`、`/api/overview`、`/api/communityStats`、`/api/leaderboard`、`/api/ready`、`/api/capabilities`、`/api/status`、`/mirror`。
  - 主站離線時（或 `SURVIVAL_WRITES=true`），`POST /api/skipSegments` 與 `voteOnSponsorTime` 會寫入本地 SQLite `local_segments` / `local_votes` 並立即於查詢合併呈現（總票數 `<= -2` 自動隱藏），`viewedVideoSponsorTime` 回傳 `200 OK`。
- **離線 CSV / `.zip` 灌庫**：透過 `vps/import-csv.mjs` 以串流分片方式直接匯入 `sponsorTimes.csv` 與 `lockCategories.csv`，不吃爆記憶體。

---

## 資源佔用預估（Debian 12 / 2 GiB RAM 基準）

| 項目 | 預估佔用 | 備註 |
| --- | --- | --- |
| 常駐記憶體（RSS） | ~35–70 MiB | 透過 `--max-old-space-size=160` 與 SQLite 8 MiB 快取限制 |
| 執行環境（Node.js） | 0 或 ~95 MiB | 系統已有 Node >= 22.5 時不額外下載；否則自動下載 `.tar.gz` 到 `/opt/bsb-mirror/runtime` |
| SQLite 資料庫 | ~150–400 MiB | 65,536 前綴快照以 gzip (level 4) 壓縮儲存，空陣列不存 BLOB |
| 服務日誌 | <= 10 MiB | 單檔超過 5 MiB 自動輪替為 `.old` |

---

## 一鍵搭建 VPS 鏡像（Debian 12 / Linux `x64` & `arm64`）

### 1. 執行安裝腳本

```bash
curl -fsSL https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main/vps/install.sh | bash
```

可依需求在安裝時透過環境變數覆寫預設參數：

```bash
PORT=9876 \
SYNC_RATE_PER_SEC=6 \
SYNC_CONCURRENCY=2 \
SURVIVAL_WRITES=true \
  curl -fsSL https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main/vps/install.sh | bash
```

<details>
<summary>安裝與執行期環境變數說明（/opt/bsb-mirror/config.env）</summary>

| 變數 | 預設值 | 說明 |
| --- | --- | --- |
| `INSTALL_DIR` | `/opt/bsb-mirror` | 安裝目錄 |
| `HOST` | `0.0.0.0` | 監聽位址 |
| `PORT` | `9876` | HTTP 監聽埠 |
| `UPSTREAM_PRIMARY` | `https://bsb.prts.cc` | 主站上游位址 |
| `UPSTREAM_TIMEOUT_MS` | `5000` | VPS 請求上游逾時（毫秒） |
| `SERVE_STRATEGY` | `local-first` | `local-first`（優先本地 SQLite + 背景 SWR）或 `upstream-first` |
| `CACHE_TTL_SEC` | `300` | 前綴快照背景刷新間隔（秒） |
| `KV_TTL_SEC` | `300` | `/api/overview` 等統計快取刷新間隔（秒） |
| `SURVIVAL_WRITES` | `true` | 主站離線時是否允許本地提交與投票 |
| `SYNC_ENABLED` | `true` | 是否啟用背景全庫同步 |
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
bsb-mirrorctl sync                     # 手動執行一輪同步（可加 --endpoint skipSegments --start 0000 --end 00ff）
bsb-mirrorctl import /path/db.zip      # 從 database.zip 或含 sponsorTimes.csv 的目錄離線灌庫
bsb-mirrorctl uninstall                # 停止並移除服務（保留 /opt/bsb-mirror/data 資料）
```

### 3. 套用 HTTPS 反向代理

EdgeOne 回源建議使用 HTTPS，以下任選一種放在 VPS 的 `9876` 埠前：

**Caddy（推薦，自動申請憑證）：**

```caddyfile
vps-bsb.nkbe.top {
    reverse_proxy 127.0.0.1:9876
}
```

**Nginx：**

```nginx
server {
    listen 443 ssl http2;
    server_name vps-bsb.nkbe.top;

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

## EdgeOne Makers 部署與設定

1. 將本倉庫推送到 GitHub，並在 **Tencent EdgeOne Makers** 建立專案：
   - **Framework Preset**：`Other` / `None`
   - **Output Directory**：`public`
   - **Build / Install Command**：留空
2. 在 EdgeOne **Domain Management** 綁定自訂網域 `bsb.nkbe.top`（Cloudflare DNS 建議設為 `DNS only` 灰雲）。
3. 在專案 **Environment Variables** 設定以下變數：

| 環境變數 | 預設值 | 說明 |
| --- | --- | --- |
| `BSB_PRIMARY_ORIGIN` | `https://bsb.prts.cc` | 主站位址 |
| `BSB_VPS_ORIGIN` | `""` | **填入你的獨立 VPS HTTPS 位址**（例如 `https://vps-bsb.nkbe.top`） |
| `BSB_FALLBACK_ORIGIN` | `https://bsb.mugendaimewtype.com` | 末位備用上游 |
| `BSB_MIRROR_MODE` | `primary-first` | `primary-first`（主站正常走主站，異常自動切 VPS）或 `vps-first`（讀取優先 VPS） |
| `BSB_WRITE_PRIMARY_FIRST` | `true` | 在 `vps-first` 模式下，POST 等寫入請求是否仍優先嘗試主站 |
| `BSB_UPSTREAMS` | `""` | 若設定逗號分隔 URL 清單，將直接依序作為上游鏈使用 |
| `BSB_UPSTREAM_TIMEOUT_MS` | `3000` / `5000` | 單次上游請求逾時（毫秒）；多上游可快取讀取預設 `3000` |

---

## 常用端點與本地測試

### 鏡像狀態與健康檢查端點
- `GET /mirror`：EdgeOne 檢視當前路由模式與上游清單；VPS 端回傳運行時間、同步進度、本地分段數、RSS 記憶體與 SQLite 大小。
- `GET /api/ready`：VPS 端只要本地 SQLite 健康即回傳 `200 OK`（不隨主站斷線變為不健康）。
- `GET /api/capabilities`：回傳 `role: "mirror"`、當前 `survivalMode` 與 `writePolicy`。
- `GET /api/status`：回傳完整健康與同步統計資訊。

### 執行自動化測試

專案使用 Node.js 內建 `node:test` 驗證（涵蓋 EdgeOne 故障切換、快取契約、VPS 線上快取、主站斷線生存模式讀寫投票、強 ETag `304` 同步與離線 CSV 灌庫）：

```bash
node --test vps/test.mjs
```
