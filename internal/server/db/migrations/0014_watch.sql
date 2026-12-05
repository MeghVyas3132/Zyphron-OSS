-- The outside-in watcher's last heartbeat (zyphron watch): one row.
create table watch_heartbeats (
    id          integer primary key default 1 check (id = 1),
    body        jsonb not null,
    received_at timestamptz not null default now()
);
