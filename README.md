# BSB Mirror (`bsb.nkbe.top`)

雙層高可用鏡像架構，專為 [BilibiliSponsorBlock / ReBSB](https://github.com/BilibiliSponsorBlock/server) 設計：
1. **邊緣加速與故障切換層（Tencent EdgeOne Makers，`functions/_proxy.js`）**：面向中國大陸用戶提供低延遲邊緣快取（`s-maxage=60` / `stale-if-error=86400`），支援 `primary -> vps -> fallback` 多上游自動故障切換。
2. **獨立持久 VPS 鏡像層（`vps/`）**：零第三方依賴（純 Node.js 22+ 內建 `node:sqlite` + `node:http`），將全庫 65,536 個雜湊前綴快照與本地生存模式寫入持久化至 SQLite，即使主站完全斷線仍可正常提供查詢、提交與投票服務。

## 為什麼需要獨立 VPS 層？

純無伺服器（EdgeOne Makers）邊緣代理只有 60 秒節點快取、沒有持久化資料庫；且經實測 `bsb.prts.cc` 與 `bsb.mugendaimewtype.com` 指向同一個後端容器實例，無法在主站伺服器宕機時獨立存活。掛載獨立 VPS 鏡像節點後，主站完全不可用時：
- `GET /api/skipSegments/*`、`videoLabels`、`lockCategories`、`portVideo`、`overview` 等全數從本地 SQLite 毫秒級響應。
- `POST /api/skipSegments` 與 `voteOnSponsorTime` 自動切換至本地生存模式（`SURVIVAL_WRITES=true`），寫入立即可見。

## VPS 資源佔用（針對 2 GiB RAM / 最小化 Debian 12 容器優化）

- **常駐記憶體**：~35–70 MiB RSS（限制 `NODE_OPTIONS=--max-old-space-size=160`、SQLite `cache_size=-8000`）。
- **硬碟空間**：可攜式 Node.js 22（若系統已有 Node >= 22.5 則不額外下載）+ 壓縮後的 SQLite 全庫快照約 **150–400 MiB**；內建 `MIN_FREE_DISK_MB=512` 磁碟保護與 `5 MiB` 自動日誌輪替。
- **零系統套件膨脹**：不需安裝 PostgreSQL、Redis、Docker 或任何 `npm` 套件，同時相容 `systemd` 與無 init 系統的精簡容器。

## 一鍵搭建 VPS 鏡像（Debian 12 / Linux x64 & arm64）

```bash
curl -fsSL https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main/vps/install.sh | bash
```

支援透過環境變數自訂安裝參數：

```bash
PORT=9876 SYNC_RATE_PER_SEC=6 SURVIVAL_WRITES=true \
  curl -fsSL https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main/vps/install.sh | bash
```

### 日常管理命令（`bsb-mirrorctl`）

```bash
bsb-mirrorctl status                 # 查看運行狀態、RSS 記憶體、DB 大小與 /mirror 即時統計
bsb-mirrorctl logs                   # 即時追蹤服務日誌
bsb-mirrorctl restart                # 重啟服務
bsb-mirrorctl sync                   # 立即執行一次全量/增量同步
bsb-mirrorctl import /path/db.zip    # 從官方或社群匯出的 database.zip / CSV 目錄離線灌庫
```

### HTTPS 反向代理範例（Caddy）

```caddyfile
vps-bsb.nkbe.top {
    reverse_proxy 127.0.0.1:9876
}
```

## EdgeOne Makers 部署與環境變數

1. Fork 或推送本倉庫至 GitHub，並在 Tencent EdgeOne Makers 建立專案：
   - Framework Preset：`Other` / `None`
   - Output Directory：`public`
   - Build / Install Command：留空
2. 綁定自訂網域 `bsb.nkbe.top`（Cloudflare DNS 建議設為 `DNS only` 灰雲）。
3. 建議環境變數：
   - `BSB_PRIMARY_ORIGIN`（預設 `https://bsb.prts.cc`）
   - `BSB_VPS_ORIGIN`（填入獨立 VPS HTTPS 位址，例如 `https://vps-bsb.nkbe.top`）
   - `BSB_FALLBACK_ORIGIN`（預設 `https://bsb.mugendaimewtype.com`）
   - `BSB_MIRROR_MODE`：`primary-first`（預設，主站正常時走主站，主站 5xx/逾時自動切換 VPS）或 `vps-first`（讀取優先走 VPS，寫入預設仍優先主站）
   - `BSB_UPSTREAM_TIMEOUT_MS`：上游請求逾時毫秒數（多上游可快取讀取預設 `3000`，其餘 `5000`）

## 本地測試

```bash
node --test vps/test.mjs
```
