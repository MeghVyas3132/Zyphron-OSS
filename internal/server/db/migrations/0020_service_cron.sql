-- A service's cron jobs (run by the agent in its stable version).
alter table services add column cron jsonb not null default '[]';
