-- Release events reported by agents. Ids are unique per event, so a retried
-- delivery is ignored.
create table events (
    id       text primary key,
    service  text not null,
    release  text not null,
    kind     text not null,
    message  text not null,
    numbers  jsonb,
    at       timestamptz not null,
    received timestamptz not null default now()
);
create index events_service_at on events (service, at);
