-- Projects, services and their releases (phase 1a). Names are DNS labels: they
-- become hostnames and container names.
create table projects (
    id         bigserial primary key,
    name       text not null unique check (name ~ '^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$'),
    created_at timestamptz not null default now()
);

create sequence action_revisions;

create table services (
    id              bigserial primary key,
    project_id      bigint not null references projects (id) on delete cascade,
    name            text not null check (name ~ '^[a-z0-9]([a-z0-9-]{0,22}[a-z0-9])?$'),
    port            int not null default 0 check (port between 0 and 65535),
    replicas        int not null default 1 check (replicas between 1 and 20),
    strategy        text not null default '',
    policy          jsonb,
    env             jsonb not null default '{}',
    memory_mb       int not null default 0 check (memory_mb >= 0),
    cpus            double precision not null default 0 check (cpus >= 0),
    health_path     text not null default '',
    release_command jsonb,
    action          text not null default '',
    action_revision bigint not null default 0,
    created_at      timestamptz not null default now(),
    unique (project_id, name)
);

create table routes (
    service_id bigint not null references services (id) on delete cascade,
    host       text not null unique,
    primary key (service_id, host)
);

create table releases (
    id          text primary key,
    service_id  bigint not null references services (id) on delete cascade,
    image       text not null,
    status      text not null check (status in ('releasing', 'promoted', 'rolled_back', 'failed', 'superseded')),
    created_at  timestamptz not null default now(),
    finished_at timestamptz,
    summary     jsonb
);
-- At most one release in progress per service.
create unique index releases_one_in_progress on releases (service_id) where status = 'releasing';
create index releases_service_finished on releases (service_id, finished_at desc);
