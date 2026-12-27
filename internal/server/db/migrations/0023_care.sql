-- Which one an event is about, when a service can have several of a kind (a
-- cron job, a disk): each opens and resolves on its own.
alter table events add column subject text not null default '';
create index events_at on events (at);
-- The agent reports a copy that stops answering but does not restart it.
alter table services add column no_heal boolean not null default false;
