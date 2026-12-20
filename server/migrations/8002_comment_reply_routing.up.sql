-- Routing inputs stored with a comment, so creation, edits, completion replay
-- and cancelled-batch retriggers all recompute recipients from the same row.
--
-- reply_source: 'thread_input' marks a reply typed into a thread's own reply
-- box (not aimed at one comment); a member's plain reply in an agent-started
-- thread then wakes the issue's assignee instead of the root author.
-- only_agent_ids: the only agents the comment may start (a resend to the one
-- agent that missed it). NULL means no limit.
--
-- Nullable with no default, so this is a metadata-only change. Bound lock
-- acquisition like 550_comment_suppressed_agents so a busy comment table fails
-- fast and the migration retries instead of queueing an ACCESS EXCLUSIVE lock.
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '10s';

ALTER TABLE comment
    ADD COLUMN IF NOT EXISTS reply_source TEXT NULL,
    ADD COLUMN IF NOT EXISTS only_agent_ids UUID[] NULL;
