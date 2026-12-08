-- Containers Zyphron did not create and never restarts (design §7.17).
create table adopted (
    id              bigserial primary key,
    project_id      bigint not null references projects (id) on delete cascade,
    name            text not null unique,
    container_id    text not null default '',
    compose_project text not null default '',
    compose_service text not null default '',
    memory_mb       int not null default 0 check (memory_mb >= 0),
    cpus            double precision not null default 0 check (cpus >= 0),
    restart         text not null default '',
    -- What it ran when first seen after adoption: drift is measured against it.
    spec            jsonb,
    adopted_at      timestamptz not null default now()
);
