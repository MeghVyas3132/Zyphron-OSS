-- One-off containers the agent runs for the server (pipeline test steps).
create table jobs (
    id          text primary key,
    spec        jsonb not null,
    -- queued -> running -> passed | failed | cancelled; cancelling while the
    -- agent has not yet stopped a running job.
    state       text not null default 'queued',
    exit_code   int,
    error       text not null default '',
    created_at  timestamptz not null default now(),
    claimed_at  timestamptz,
    seen_at     timestamptz, -- last word from the agent running it
    finished_at timestamptz
);
create index jobs_queued on jobs (created_at) where state = 'queued';

create table job_logs (
    seq    bigserial primary key,
    job_id text not null references jobs (id) on delete cascade,
    data   bytea not null,
    at     timestamptz not null default now()
);
create index job_logs_job on job_logs (job_id, seq);
