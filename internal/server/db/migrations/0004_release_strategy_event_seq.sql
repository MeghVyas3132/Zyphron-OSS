-- A deploy may pick its own strategy; events get a cursor for followers.
alter table releases add column strategy text not null default '';
alter table events add column seq bigserial;
create unique index events_seq on events (seq);
