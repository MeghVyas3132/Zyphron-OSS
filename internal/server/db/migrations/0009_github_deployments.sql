-- The GitHub Deployment each pipeline release is, so its status follows the
-- release's outcome (spec §7.5).
create table github_deployments (
    release       text primary key,
    repo          text not null,
    installation  bigint not null,
    deployment_id bigint not null,
    created_at    timestamptz not null default now()
);
