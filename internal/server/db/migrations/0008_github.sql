-- GitHub (spec §7.5): the repository and deploy branch a service is built
-- from, and the deliveries already acted on.
alter table services add column repo text, add column deploy_branch text;
create index services_repo on services (lower(repo)) where repo is not null;

create table github_deliveries (
    id          text primary key,
    received_at timestamptz not null default now()
);
create index github_deliveries_received on github_deliveries (received_at);
