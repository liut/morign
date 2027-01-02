-- 轮次请求快照：异步 worker 领取时据此重跑 prepareChatRequest。
ALTER TABLE convo_chat_turn ADD COLUMN IF NOT EXISTS request jsonb NOT NULL DEFAULT '{}';
