-- Marks the issue comment the server synthesized from a completed run's final
-- output, so routing and replays treat it as that run's report: it reaches the
-- squad leader and its quoted mentions start nothing.
ALTER TABLE comment ADD COLUMN IF NOT EXISTS is_run_fallback boolean NOT NULL DEFAULT false;
