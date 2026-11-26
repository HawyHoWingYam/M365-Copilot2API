# Spec Delta

## Purpose

讓使用者能在 Copilot 的同一條對話中追蹤工具操作及後續追問。連線中斷時保留原對話綁定，明確區分已確認的工具結果與未知結果，避免猜測切串或重複執行外部寫入。

## ADDED Requirements

### Requirement: One Copilot conversation per client chat
The gateway SHALL use one upstream conversation for all turns of the same identifiable, non-temporary client chat. This includes tool selection, repair of a tool decision, tool results, final answers and follow-up questions for streaming and non-streaming clients.

#### Scenario: 查單、更新、驗證後繼續追問
- **WHEN** 客戶端在同一聊天要求查單、更新及驗證，依序回傳工具結果，收到回答後再追問「剛才改了哪個欄位？」
- **THEN** 這些上游請求只使用一個 Copilot 對話 ID，該聊天在 Recent 只新增一筆；追問能根據更新結果回答。

#### Scenario: 規劃輸出需要修正
- **WHEN** 工具規劃輸出需要修正，或規劃完成後須在同一輪產生文字回答
- **THEN** 修正和正式回答都沿用同一對話，不另建或刪除規劃用對話。

### Requirement: Preserve the bound conversation when continuation fails
The gateway MUST retain the original account, conversation ID and session ID after a timeout, rate limit, cancellation or unrecognized upstream error. It MUST NOT infer permanent conversation invalidation from an ambiguous failure or automatically replace the bound conversation. For retryable failures, it SHALL tell the client that the original binding is retained so the client can retry the same turn.

#### Scenario: 暫時錯誤後客戶端重試
- **WHEN** 已綁定對話遇到逾時或限流，客戶端之後重送同一聊天請求
- **THEN** 網關使用原帳號及原 conversation/session IDs；不自動改帳號或建立替代對話。

#### Scenario: 上游回覆無法分類
- **WHEN** 綁定對話收到沒有已驗證語意的上游錯誤
- **THEN** 網關保留原綁定並回傳清楚的可重試 continuation error；不將一般 404、401、403、timeout 或無更新事件當作對話已永久失效。

#### Scenario: 客戶端取消請求
- **WHEN** 客戶端取消一個綁定對話請求
- **THEN** 網關不建立替代對話，並保留原綁定供之後的客戶端重試。

### Requirement: Start a distinct conversation only on an explicit client choice
The gateway SHALL treat a new tenant-scoped `X-M365-Session-Id` as an explicit new persistent chat. It MUST NOT silently move a failed chat to a new conversation; temporary one-shot requests MUST remain non-persistent and MUST NOT alter another chat's binding or cache.

#### Scenario: 客戶端明確開始新聊天
- **WHEN** 同一租戶以不同的 `X-M365-Session-Id` 傳送相同提示或歷史
- **THEN** 網關建立獨立對話，不借用另一個明確聊天的 conversation、session、快取或待處理工具狀態。

#### Scenario: 一次性臨時聊天
- **WHEN** 請求標記為 `copilot_temp_session`
- **THEN** 該請求不讀寫一般聊天綁定或對話快取，也不改變後續持久聊天所用的 conversation/session IDs。

### Requirement: Do not replay a tool call with an unknown outcome
The gateway MUST NOT automatically issue the same external write again for a retry of the same identifiable chat when a previously delivered tool call has no matching result. A tool selection alone MUST NOT be reported as success. The gateway SHALL perform read-only verification only when that behavior is explicitly known to be safe; otherwise it SHALL report that the operation outcome is unconfirmed.

#### Scenario: 更新呼叫已交付但沒有工具結果
- **WHEN** 同一個可識別聊天重試，而先前已交付的更新工具呼叫仍沒有配對結果
- **THEN** 網關不再次發出該更新；若沒有已知安全的唯讀查核方式，回報「更新結果未確認」，不宣稱成功。

#### Scenario: 已收到工具結果
- **WHEN** 同一個可識別聊天重試時，訊息歷史包含先前工具呼叫及其結果
- **THEN** 網關沿用原對話，根據已配對結果繼續規劃或回答，不重發已完成的同一呼叫。

#### Scenario: 配對結果後回答失敗，客戶端省略舊工具歷史再重試
- **WHEN** 網關已收到與 pending 呼叫相符的工具結果並持久化，但接續回答失敗；客戶端以同一明確聊天 ID 重試時只傳新問題，省略先前工具呼叫與結果
- **THEN** 網關仍以已持久化的已完成結果作為規劃證據，不再次交付相同外部寫入，且不把該操作報告為未執行或重複成功。
