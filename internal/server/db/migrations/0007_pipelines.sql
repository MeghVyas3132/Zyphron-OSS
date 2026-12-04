-- Pipeline runs (spec §7.5): checkout, test, build, release.
alter table services add column require_tests boolean not null default false;

create table runs (
    id          text primary key,
    project     text not null,
    service     text not null,
    trigger     text not null,            -- push, pr, manual
    ref         text not null default '',
    sha         text not null default '',
    branch      text not null default '',
    pr          int not null default 0,
    repo        text not null default '',
    -- queued, running, passed, failed, cancelled, interrupted
    status      text not null default 'queued',
    created_at  timestamptz not null default now(),
    finished_at timestamptz
);
create index runs_project on runs (project, created_at desc);
create index runs_active on runs (status) where status in ('queued', 'running');

create table steps (
    run_id      text not null references runs (id) on delete cascade,
    name        text not null,
    position    int not null,
    -- queued, running, passed, failed, skipped, cancelled, interrupted
    status      text not null default 'queued',
    started_at  timestamptz,
    finished_at timestamptz,
    primary key (run_id, name)
);

create table run_logs (
    seq    bigserial primary key,
    run_id text not null references runs (id) on delete cascade,
    step   text not null,
    chunk  bytea not null,
    at     timestamptz not null default now()
);
create index run_logs_run on run_logs (run_id, seq);
