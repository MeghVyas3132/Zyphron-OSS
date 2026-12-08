-- The commit a push replaced: a late webhook for that commit is stale.
alter table runs add column before_sha text not null default '';
