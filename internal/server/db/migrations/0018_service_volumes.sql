-- A service's volumes and command (services moved in from Compose keep theirs).
alter table services add column volumes jsonb not null default '[]';
alter table services add column command jsonb;
