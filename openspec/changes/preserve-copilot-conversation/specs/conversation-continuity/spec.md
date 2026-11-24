# Spec Delta

## Purpose

讓使用者能在 Copilot 的同一條對話中追蹤一次聊天的工具操作與後續追問。連線中斷時，仍能辨認哪些步驟已完成、哪些結果未知，避免把恢復對話誤當成重新執行任務。

## ADDED Requirements

### Requirement: One Copilot conversation per client chat
The gateway SHALL use one upstream conversation for all turns of the same identifiable, non-temporary client chat while that conversation remains usable. This includes tool selection, repair of a tool decision, tool results, final answers and follow-up questions, for both streaming and non-streaming clients.

#### Scenario: 查單、更新、驗證後繼續追問
- **WHEN** 客戶端在同一聊天要求查單、更新、驗證，依序回傳工具結果，收到回答後再問「剛才改了哪個欄位？」
- **THEN** 這些上游請求只使用一個 Copilot 對話 ID，該聊天在 Recent 只新增一筆；追問能根據該筆更新的結果回答。

#### Scenario: 規劃輸出需要修正
- **WHEN** 工具規劃輸出需要修正，或規劃完成後須在同一輪產生文字回答
- **THEN** 修正和正式回答都沿用該串，不另建再刪除一次性對話。

#### Scenario: 類似請求不代表同一聊天
- **WHEN** 同一帳號的兩個已識別為不同的聊天使用相同模型與提示，或不同租戶送出相同聊天識別值
- **THEN** 兩者使用不同的對話，不互相帶入訊息或工具結果。

### Requirement: Resume the original conversation before replacement
The gateway SHALL attempt recovery on the original binding after a transient interruption. A single timeout or rate limit MUST NOT by itself invalidate that binding. Only when the original is no longer resumable SHALL the gateway create a replacement, identify the switch to the client, and use that replacement for subsequent turns.

#### Scenario: 暫時斷線後原串可用
- **WHEN** 網路逾時後，同一帳號與對話仍可接續
- **THEN** 恢復請求回到原串；不開替代串，也不要求使用者重新提供原始任務。

#### Scenario: 確定原串失效
- **WHEN** 原串已被刪除或已確認不可恢復，且有可用且獲授權的接續途徑
- **THEN** 同一任務只建立一個替代串，客戶端收到換串通知；替代串取得原始目標、已知結果與待確認事項，後續追問也使用替代串。

### Requirement: Recover progress without replaying external writes
The gateway MUST NOT reissue a confirmed or outcome-unknown external write merely because a conversation was resumed or replaced. A tool selection alone MUST NOT be reported as proof of success. When a write has an unknown outcome, the gateway SHALL seek read-only verification if available; if it cannot verify, it SHALL report the uncertainty rather than guess or retry the write.

#### Scenario: 更新已確認但驗證前換串
- **WHEN** 客戶端已回傳更新成功，原串在後續查核前失效
- **THEN** 替代串從查核接手，不再發出已完成的更新。

#### Scenario: 更新已發出但沒有收到結果
- **WHEN** 客戶端已收到更新指令，但連線中斷，無法確定更新是否生效
- **THEN** 恢復後不重送更新；若有唯讀查核可用則先查核，否則或查核仍無定論時回報「更新結果未確認」，不宣稱成功。
