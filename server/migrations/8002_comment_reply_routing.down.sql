ALTER TABLE comment
    DROP COLUMN IF EXISTS reply_source,
    DROP COLUMN IF EXISTS only_agent_ids;
