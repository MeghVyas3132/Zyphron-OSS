-- contract: none needed (the check only widens: every token kind the previous
-- server writes still passes it).
-- The outside-in watcher (zyphron watch) has its own token kind: heartbeats
-- and targets, nothing else.
alter table tokens drop constraint tokens_kind_check;
alter table tokens add constraint tokens_kind_check check (kind in ('owner', 'agent', 'watch'));
