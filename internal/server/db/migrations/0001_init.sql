create table plan_revisions (
    revision   bigserial primary key,
    body       jsonb not null,
    created_at timestamptz not null default now()
);

create table tokens (
    id         bigserial primary key,
    kind       text not null check (kind in ('owner', 'agent')),
    hash       bytea not null unique,
    created_at timestamptz not null default now(),
    revoked_at timestamptz
);

create table agent_status (
    id          int primary key default 1 check (id = 1),
    revision    bigint not null,
    body        jsonb not null,
    reported_at timestamptz not null default now()
);

create table audit_log (
    id     bigserial primary key,
    at     timestamptz not null default now(),
    actor  text not null,
    action text not null,
    detail jsonb
);
