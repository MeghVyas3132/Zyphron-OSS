-- How many copies a service may grow to under load (0: it does not), how many
-- the load asks for now, and since when.
alter table services add column max_replicas integer not null default 0 check (max_replicas between 0 and 20),
    add column scaled integer not null default 0, add column scaled_at timestamptz;
