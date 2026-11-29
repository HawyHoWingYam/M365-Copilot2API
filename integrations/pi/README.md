# Pi 整合套件：主代理編排 + `m365-worker` 子代理 + 專案生圖工具

本目錄提供開箱即用的 `pi`（`@earendil-works/pi-coding-agent` + `pi-subagents`）整合設定，讓你在**同一個終端機 Session** 中，由主力編程模型（例如 GPT 6.2 Astra / Sol 等）讀寫本地專案、調用本地工具／Skills／MCP，同時按需委派：

1. **`m365-worker` 子代理**（[`agents/m365-worker.md`](agents/m365-worker.md)）：經由 `M365-Copilot2API` 執行 Microsoft 365 Work IQ 企業資料檢索、雲端 `.xlsx`/`.pptx` 產出與 Outlook 草稿建立。
2. **`m365_generate_image` 擴充工具**（[`extensions/m365-image.ts`](extensions/m365-image.ts)）：直接呼叫 `M365-Copilot2API` 的 `/v1/images/generations` 並將產生的 PNG/JPEG/WebP 寫入目前專案目錄，僅回傳精簡 JSON metadata（絕不將數 MB base64 塞進對話上下文）。

---

## 安裝步驟（非破壞性，不影響現有 Magpie 同步與其他擴充）

### Windows (PowerShell)

```powershell
$piAgent = Join-Path $HOME ".pi\agent"
New-Item -ItemType Directory -Force -Path (Join-Path $piAgent "agents"), (Join-Path $piAgent "extensions") | Out-Null

Copy-Item -Force "integrations\pi\agents\m365-worker.md" (Join-Path $piAgent "agents\m365-worker.md")
Copy-Item -Force "integrations\pi\extensions\m365-image.ts" (Join-Path $piAgent "extensions\m365-image.ts")
```

### macOS / Linux (Bash)

```bash
mkdir -p ~/.pi/agent/agents ~/.pi/agent/extensions
cp integrations/pi/agents/m365-worker.md ~/.pi/agent/agents/m365-worker.md
cp integrations/pi/extensions/m365-image.ts ~/.pi/agent/extensions/m365-image.ts
```

完成複製後，在正在執行的 `pi` 終端中輸入 `/reload`（或重開 `pi`）即可立即載入。

> **與 Magpie 共存說明**：`magpie-subagents-sync.ts` 只會更新或清理檔案內含有 `<!-- Managed by Magpie: do not edit; change this agent in Magpie. -->` 標記的子代理定義。`m365-worker.md` 未含該標記，因此可與 Magpie 安全共存且不會被覆寫或刪除。

---

## 憑證與 Gateway 連線解析順序

`m365-image.ts` 採用無明文外洩的本地設定自動探索：

1. 環境變數：`M365_GATEWAY_URL`（預設 `http://127.0.0.1:4141/v1`）與 `M365_GATEWAY_API_KEY`
2. Magpie 設定檔：`~/.config/magpie/providers.json` 中 `id === "copilot-365"`（或網址含 `:4141`）的 `chat` / `responses` 與 `key`
3. 預設值：`http://127.0.0.1:4141/v1`（若直連不可達且本地有 Magpie 擴充，則自動回退至 `http://127.0.0.1:3425/v1`）

---

## 切換 `m365-worker` 模型（保護每週 `6.2 Sol` 配額）

`m365-worker.md` 預設使用 `magpie/copilot-365/auto`，兼顧 Work IQ 速度與雲端 Code Interpreter 穩定度，不會消耗每週有限的 `gpt-6.2-sol` 配額。

如需依任務深度切換模型，建議透過 `~/.pi/agent/settings.json` 覆寫（升級 `.md` 時不會被蓋掉），或直接修改 `m365-worker.md` 的 `model` 欄位：

```json
{
  "subagents": {
    "agentOverrides": {
      "m365-worker": {
        "model": "magpie/copilot-365/think-deeper"
      }
    }
  }
}
```

常用模型選擇：

| 模型 ID | 適用情境 |
| --- | --- |
| `magpie/copilot-365/auto`（預設） | 日常 Outlook/Teams/SharePoint 檢索、Planner/Lists、雲端 `.xlsx`/`.pptx` 產出 |
| `magpie/copilot-365/think-deeper` | 跨文件分析、複雜 Power BI DAX 推理、多來源彙整 |
| `magpie/copilot-365/gpt-6.2-sol` | 高複雜度企業分析（請留意每週配額） |

---

## 實測驗證的 M365 能力邊界與安全護欄

| 分級 | 服務 / 能力 | 說明 |
| --- | --- | --- |
| **綠燈（直接支援）** | Outlook 郵件與草稿、Teams 對話／頻道、Calendar 與會議逐字稿、SharePoint / OneDrive 讀寫、雲端 Python 產生 `.xlsx`/`.pptx` 存 OneDrive、Planner / To Do、Microsoft Lists、Power BI (DAX)、People / Org Explorer、Forms、Viva Engage | 由 `m365-worker` 直接透過 Work IQ StreamHub 執行 |
| **黃燈（部分支援）** | OneNote（僅索引搜尋／有限讀取，不可建改頁）、Power Automate（僅相關討論檢索與 Flow 運算式／Schema 設計，無控制面） | 回覆中須主動標明限制 |
| **紅燈（不支援控制面）** | Power Automate 控制面、OneNote 建改頁、Bookings、Viva Insights、Loop、Whiteboard、Visio、Sway、Power Apps、Copilot Studio | `m365-worker` 會明確拒絕偽裝並交回主代理處理 |

**預設寫入護欄**：`m365-worker` 撰寫郵件預設一律只建立 **Outlook 草稿（Draft）**；未經使用者明確確認，絕不自動寄出郵件、不在共用 Teams 頻道發文，也不異動正式環境 Planner／Lists／OneDrive 資料。

---

## 使用範例

在 `pi` 專案終端中直接對主模型下達自然語言指令即可：

- **查郵件並寫草稿**：`請委派 m365-worker 查一下這週關於月底結帳差異的 Outlook 與 Teams 討論，並在 Outlook 幫我起草一封回覆草稿（先不要寄出）。`
- **雲端產出簡報或 Excel**：`請讓 m365-worker 根據最新的銷售報表在 OneDrive 產生一份兩頁的摘要 Excel，並把連結帶回來。`
- **直接生圖存進專案**：`請用 m365_generate_image 幫我畫一張深色主題的系統架構示意圖，存到 docs/architecture.png。`
